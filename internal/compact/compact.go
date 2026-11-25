// Package compact implements the threshold-target compaction policy.
//
// It is deliberately a thin, mostly pure layer:
//
//	ShouldTrigger  §1.3  when compaction may even be considered
//	Plan           §2.1  §2.3  where to cut, using real per-message tokens
//	SummaryRequest §3.1 §3.5 §5.2 §5.3  how the summary call is built (prefix-stable)
//	Accepts        §3.4  whether the summary is small enough
//	Commit         §3.8  how the result is written (entry + tip in one step)
//
// Everything that touches storage lives in Commit, and everything that renders a payload
// lives in package asm — this package never assembles messages itself.
package compact

import (
	"encoding/json"
	"fmt"
	"strings"

	"bareloop/internal/asm"
	"bareloop/internal/ir"
	"bareloop/internal/llm"
)

// Summary payload shapes (§3.1).
const (
	// ModePrefixStable sends the last payload actually sent, byte-identical, plus one
	// instruction message. Default, and the only shape with KV cache affinity.
	ModePrefixStable = "prefix-stable"
	// ModeTranscript sends [system: instruction][user: flat transcript]; the fallback for
	// servers that cannot accept the prefix-stable shape.
	ModeTranscript = "transcript"
)

// How far a summary request reaches (§3.1). These are two answers to different questions, and only one
// of them has field evidence behind it: with the narrower rule the summaries came out of the summariser
// without the surviving tail in front of them, and the agent's behaviour over a long session got
// measurably worse to watch — a summary written while blindfolded to the part of the conversation that
// is still standing writes down what the dropped part was, not where the work is.
const (
	// ScopePath asks about the whole path this round is looking at — the payload as it stands, plus the
	// instruction — which also makes the request the exact prefix of what the conversation is sending.
	ScopePath = "path"
	// ScopeRegion stops the request at the cut: the summariser sees only what the round replaces, and
	// the surviving tail is read later, at the round that replaces it.
	ScopeRegion = "region"
)

// DefaultMarker is written into the summary entry's content when the entry is created —
// never inside the assembler, which must stay WYSIWYG (§3.6).
const DefaultMarker = "[Conversation summary — earlier messages were compacted]"

// Params are the user-facing compaction parameters (§7).
type Params struct {
	// Auto is the master switch (T1); InLoop enables T2 (between agentic turns). **Both default to
	// ON**: a nil pointer means the key was omitted, and only an explicit false turns it off.
	//
	// T1 was off by default while the compactor was young (spec §1.1 as first written). It is on by
	// default since 2026-11-16, because the field evidence runs the other way: a session without it
	// does not degrade gracefully, it dies at the window, while the summary path has become the
	// boring part. The type is not decoration — a plain bool cannot separate "omitted" from "false",
	// and a default of on needs both answers so that false stays spellable. Consequence worth knowing:
	// every data/<id>/config.json an older build wrote carries an explicit auto (true or false), so
	// this flips nobody that already answered; it reaches a config that never mentioned the key.
	Auto   *bool `json:"auto,omitempty"`
	InLoop *bool `json:"inLoop,omitempty"`
	// Mode is the policy for future cut decisions; compaction entries are mode-agnostic (§2.6).
	Mode string `json:"mode"`
	// SummaryMode selects the summary request shape (§3.1).
	SummaryMode string `json:"summaryMode"`
	// SummaryScope selects how far that shape reaches (§3.1): "path" (the default) hands the summariser
	// the whole path this round is looking at, "region" stops at the cut. It is a knob about what gets
	// read and nothing else — the boundary still decides what a compaction replaces (§7.1), and the
	// overlap it lets appear between the summary and the verbatim tail is the point, not a leak.
	SummaryScope string `json:"summaryScope,omitempty"`
	// ThresholdPct is the trigger point: real context usage above it asks for a compaction.
	ThresholdPct int `json:"threshold"`
	// SummaryCapPct is the summary's one number, answering both of its questions: the
	// acceptance limit for the finished summary, and max_tokens of the call that writes it.
	// They were two config keys (keepTarget 50 / summaryMax 70) until one proved enough: a
	// request may not be graded against a limit other than the one it was sized with, and on a
	// reasoning model the answer's share is whatever the thinking leaves — so the default (70)
	// sizes the call for the thinking too.
	SummaryCapPct int `json:"summaryCap"`
	// MaxWireBytes is the body ceiling's vote on where the cut lands, in bytes, and it is a bound on the
	// cut's depth rather than a second budget: whatever the plan leaves in the tail must weigh no more
	// than this, so it can only ever push the boundary outward (keep less) and never pull it back. It
	// exists because the two rulers disagree about images — one entry is a few hundred tokens and several
	// megabytes — so a path of screenshots can sit comfortably inside a 20%-of-window token budget while
	// weighing more than the endpoint's body limit, and a plan made by tokens alone then replaces two
	// entries and still sends 117 MiB. Zero means no ceiling is known: pure token planning, exactly the
	// behaviour before bytes were in the picture.
	//
	// why it is a candidate filter and not a rewrite of the token cap: it is a different unit, and the
	// floors have to stay able to overrule it. A tail the floors demand that the wall cannot hold is a
	// real refusal — the turn ships and is refused — and folding bytes into allowed would trade the floor
	// away instead of reporting the conflict. The exception is the round the wall actually refused
	// (WireBudgetBytes below): there the byte rule is not a second opinion on a token plan, it is the
	// subject of the question, and a cap that only vetoes left every later turn parked just under the
	// wall, compacting again on the next image.
	MaxWireBytes int `json:"-"`
	// WireBudgetBytes grades the kept tail in BYTES instead of tokens: when it is set, the search below
	// asks "does the tail weigh at most this" rather than "does the tail cost at most keepBudget% of the
	// window". It is the 413 rescue's unit — the failure arrived in bytes, so 20% of an 81,920-token
	// window is not an answer to it: that budget happily keeps twenty-three screenshots (twelve thousand
	// tokens, 135 MiB) the endpoint has just refused, and the round then buys back a few megabytes per
	// summary while the turn keeps growing. The caller sizes it from the path itself (the bytes it
	// weighs now, times keepBudget%) so the same percentage means the same thing in either currency:
	// keep a fifth of what you have. Zero leaves the token planner untouched.
	//
	// what does NOT change with it: the phases, the preference for the shallowest legal user boundary,
	// and the floors — MinKeptMessages raises this cap outward exactly as it raises the token one, while
	// MinSummarizeTokens stays in tokens because whether a summary call is worth making is a question
	// about the summary, not about the wall.
	WireBudgetBytes int `json:"-"`

	// KeepBudgetPct is the cap on the kept tail as a share of n_ctx. It stands apart from
	// summaryCap on purpose: how short the summariser must write and how much raw history the
	// session keeps are two questions, and while the tail was the trigger minus the summary
	// cap, moving one moved the other. 0 is a real answer (a compaction then keeps head + summary and
	// nothing else, unless minKeptMessages floors the tail), which is why this is a pointer:
	// absent means the default, an explicit 0 means the answer nobody should have to spell out.
	KeepBudgetPct *int `json:"keepBudget,omitempty"`
	// MinKeptUserTurns is a floor on boundary cuts (phase 1) and MinKeptMessages is a floor on the
	// kept tail itself, raising the cap when the two contradict each other (§2.1). Both mean "no floor"
	// at 0 and clamp negatives to 0 (see Normalise); the fresh-session default of 4 turns belongs to
	// the defaults, not to the field.
	MinKeptUserTurns int `json:"minKeptUserTurns"`
	MinKeptMessages  int `json:"minKeptMessages"`
	// MinSummarizeTokens: below this, a summary call is not worth it.
	MinSummarizeTokens int `json:"minSummarizeTokens"`
	// MaxAttempts counts total tries for the summary call (1 = single call, <=0 = forever).
	MaxAttempts int `json:"maxAttempts"`
	// Temperature of the summary call.
	Temperature float64 `json:"temperature"`
	// Marker prefixes every summary entry's content.
	Marker string `json:"marker"`
	// Instruction overrides the default summary instruction; SplitInstruction overrides the
	// "cut inside a turn" variant.
	Instruction      string `json:"instruction"`
	SplitInstruction string `json:"splitInstruction"`
}

// defaultKeepBudgetPct is the kept tail's share of the window when the config says nothing —
// the number the tied design used to compute as 70 − 50, kept so an untuned config behaves
// exactly as it did before the two halves were set apart.
const defaultKeepBudgetPct = 20

func intp(v int) *int { return &v }

// DefaultParams returns the documented defaults (§7). The two switches stay nil, which is what
// "on unless explicitly disabled" means in this struct: the default lives in the pointer, so
// Normalise(), a fresh Params{} and a config that never mentioned either key all agree.
func DefaultParams() Params {
	return Params{
		Mode:               "threshold-target",
		SummaryMode:        ModePrefixStable,
		SummaryScope:       ScopePath,
		ThresholdPct:       70,
		SummaryCapPct:      70,
		KeepBudgetPct:      intp(defaultKeepBudgetPct),
		MinKeptUserTurns:   4,
		MinKeptMessages:    0,
		MinSummarizeTokens: 2000,
		MaxAttempts:        3,
		Temperature:        0.2,
		Marker:             DefaultMarker,
	}
}

// UseAuto is the effective value of Auto: on unless explicitly disabled (T1, §1.1). On since
// 2026-11-16 — before that a nil pointer meant off, which is why every caller reads this function
// instead of the field and the flip is one edit rather than an audit.
func (p Params) UseAuto() bool { return p.Auto == nil || *p.Auto }

// UseInLoop is the effective value of InLoop: on unless explicitly disabled (T2, §1.1).
func (p Params) UseInLoop() bool { return p.InLoop == nil || *p.InLoop }

// ReadsWholePath is the effective scope. It is a method rather than a field read because the zero value
// has to answer: a Params nobody normalised — a config that never mentioned the key, a fixture built
// field by field — asks about the whole path, which is the default. Only an explicit "region" narrows
// it back to the cut.
func (p Params) ReadsWholePath() bool { return p.SummaryScope != ScopeRegion }

// Normalise fills in blanks and clamps nonsense, by one rule with two halves. A field whose 0 would
// be destructive (threshold, summaryCap, minSummarizeTokens) or is not a real answer
// (maxAttempts) falls back to its default at 0 and below. A field whose 0 IS the answer — the two
// floors minKeptUserTurns and minKeptMessages, and the keepBudget percentage — keeps 0 as its
// meaning ("no floor", "keep nothing but the summary") and clamps only negatives to
// it, because promoting a negative to the shipped default would enforce an answer nobody asked for.
// The one documented exception is maxAttempts, where a negative means "retry forever" and survives.
func (p Params) Normalise() Params {
	d := DefaultParams()
	if p.ThresholdPct <= 0 {
		p.ThresholdPct = d.ThresholdPct
	}
	if p.SummaryCapPct <= 0 {
		p.SummaryCapPct = d.SummaryCapPct
	}
	// keepBudget follows the floor rule, not the percentage rule: 0 is an answer (keep nothing
	// but the summary), so only "no answer at all" — absent, or a negative — falls back, and it
	// falls back to the default difference the tied design used to compute.
	kb := *d.KeepBudgetPct
	if p.KeepBudgetPct != nil {
		kb = *p.KeepBudgetPct
		if kb < 0 {
			kb = 0
		}
	}
	p.KeepBudgetPct = &kb
	if p.MinKeptUserTurns < 0 {
		p.MinKeptUserTurns = 0
	}
	if p.MinKeptMessages < 0 {
		p.MinKeptMessages = 0
	}
	if p.MinSummarizeTokens <= 0 {
		p.MinSummarizeTokens = d.MinSummarizeTokens
	}
	if p.MaxAttempts == 0 {
		p.MaxAttempts = d.MaxAttempts
	}
	if p.Temperature < 0 {
		p.Temperature = d.Temperature
	}
	if strings.TrimSpace(p.Marker) == "" {
		p.Marker = d.Marker
	}
	switch p.SummaryMode {
	case ModeTranscript:
		// legal value, kept as written
	default:
		// "iterative" and "map-reduce" lived here once: the serial chain that read them is gone,
		// replaced by replay (the compactor now re-runs the normal compaction until the path fits
		// again), so an old config asking for them gets the default and nothing else.
		p.SummaryMode = ModePrefixStable
	}
	// The narrow rule is only ever on purpose, so it is the only value kept; an absent one, and one
	// nobody recognises, get the path.
	if p.SummaryScope != ScopeRegion {
		p.SummaryScope = ScopePath
	}
	if p.Mode == "" {
		p.Mode = "threshold-target"
	}
	return p
}

// Budget is the cap on the kept suffix: keepBudget% × n_ctx (§2.1). The number is the user's
// own and no one else's — the summary's cap and the tail's budget are two settings answering
// two questions, and the tail stopped shrinking every time someone tightened the summariser.
//
// 0 is a legal value, not a broken one: it asks for every recorded message to be replaced by the
// summary, and only the brake parameters hold that back (§2.1).
func (p Params) Budget(nctx int) int {
	if nctx <= 0 {
		return 0
	}
	pct := defaultKeepBudgetPct
	if p.KeepBudgetPct != nil {
		pct = *p.KeepBudgetPct
	}
	if pct <= 0 {
		// why clamp to 0 instead of passing the number through: Select compares the kept suffix
		// against the budget, so a negative budget would reject even an empty tail and turn "compact
		// everything" — a legal configuration (§2.1) — back into "never compact".
		return 0
	}
	return nctx * pct / 100
}

// KeepPct is the kept-tail percentage on its own, for a caller that applies it to something other than
// n_ctx: the 413 rescue applies it to the bytes the path weighs, because that is the quantity that just
// failed (Params.WireBudgetBytes). Same nil-means-default and same clamp-to-0 as Budget, so "keep 0%" is
// the same legal answer in both currencies.
func (p Params) KeepPct() int {
	pct := defaultKeepBudgetPct
	if p.KeepBudgetPct != nil {
		pct = *p.KeepBudgetPct
	}
	if pct < 0 {
		return 0
	}
	return pct
}

// SummaryCap is the summary's number: summaryCap% × n_ctx. It is both the acceptance limit
// for the finished summary (§3.4) and max_tokens of the call that writes it (§3.5) — one
// number, because a request should not be graded against a limit other than the one it was
// sized with. It scales with the model; a fixed value would brutally truncate long
// conversations.
func (p Params) SummaryCap(nctx int) int {
	if nctx <= 0 {
		return 0
	}
	return nctx * p.SummaryCapPct / 100
}

// TriggerLevel is contextUsed above which compaction is considered: threshold% × n_ctx.
func (p Params) TriggerLevel(nctx int) int {
	if nctx <= 0 {
		return 0
	}
	return nctx * p.ThresholdPct / 100
}

// ShouldTrigger implements §1.3. contextUsed must be the REAL value; when it is not
// available the caller must not even check (no guessing).
func (p Params) ShouldTrigger(nctx, contextUsed int, available bool) bool {
	return p.UseAuto() && nctx > 0 && available && contextUsed > p.TriggerLevel(nctx)
}

// Trigger identifies which of the three triggers asked for a compaction (spec §1.1).
type Trigger string

const (
	// TriggerEndOfTurn is T1: after a turn ends normally — the calmest place to cut, because between
	// turns the assistant message never has dangling tool calls. On by default; compact.auto=false
	// turns automatic compaction off, which is both automatic triggers.
	TriggerEndOfTurn Trigger = "end_of_turn"
	// TriggerInLoop is T2: before sending, inside the loop. Also on by default (compact.inLoop=false
	// turns this one off, and it has never overridden an auto of false).
	TriggerInLoop Trigger = "in_loop"
	// TriggerManual is T3: the user pressed the button. It bypasses the trigger condition and
	// the need for real usage, never the safety floors, and never the geometry of the cut (§1.1, §2.3).
	TriggerManual Trigger = "manual"
)

// Reason explains a decision, for the log line / inspector (§3.9: never fail silently).
type Reason string

const (
	ReasonOK            Reason = ""
	ReasonAutoOff       Reason = "auto compaction is off"
	ReasonNCTXUnknown   Reason = "n_ctx unknown: no basis for a budget, no compaction"
	ReasonNoUsage       Reason = "real context usage unavailable: not guessing"
	ReasonBelowTrigger  Reason = "context usage below threshold"
	ReasonTooSmall      Reason = "summarize region below minSummarizeTokens: lower it, or there is nothing worth summarising yet"
	ReasonNoBoundary    Reason = "no legal boundary keeps enough context"
	ReasonInLoopOff     Reason = "in-loop compaction is off"
	ReasonAlreadyActive Reason = "a compaction is already running"
	ReasonNotStreaming  Reason = "generation in flight: compaction never runs mid-stream"
	// ReasonUnanswered is the path ending on a tool call with no result — a wait the daemon is holding, or
	// a call a run is in the middle of (park.go answeringLocked). A boundary written there would put the
	// summary in front of an answer the model is still owed, and the kept tail could not contain a call that
	// has nothing after it to keep.
	ReasonUnanswered Reason = "a tool call is unanswered: the path has no place to cut"
)

// Plan describes where to cut (§2.3).
type Plan struct {
	// Cut is the index into the planning path where the kept region starts.
	Cut int
	// BoundaryID is the id of the first kept entry. nil means the boundary field is ABSENT:
	// deliberate empty kept (compact everything). It must never be confused with "id present
	// but not on the path", which is a broken boundary (§2.5).
	BoundaryID *string
	// Split marks a cut that is not a user-message span boundary: the summary covers part of a turn, or
	// the whole path (Empty). A phase-2 cut that still lands on a user message is NOT a split (§2.3).
	Split bool
	// Empty marks compact-everything (kept is empty).
	Empty bool
	// SummarizeTokens / KeptTokens are derived sizes used for the safety floors.
	SummarizeTokens int
	KeptTokens      int
	// KeptUserTurns counts user messages in the kept region.
	KeptUserTurns int
	// Budget is the value the cut had to fit — tokens, unless the round was planned in bytes, in which
	// case it still reports the token cap and WireBudget carries the one that bound the cut.
	Budget int
	// WireBudget is the byte cap the cut had to fit, 0 when the token cap decided it.
	WireBudget int `json:"wireBudget,omitempty"`
	// KeptWire is what the kept tail weighs, reported in every mode: it is the number a byte refusal was
	// about, and the one column that shows whether a cut actually bought headroom.
	KeptWire int `json:"keptWire,omitempty"`
	// Replaced is the number of entries the summary replaces.
	Replaced int
	// Reason is empty when the plan is usable.
	Reason Reason
}

// Select runs the two-phase, boundary-first selection of §2.3.
//
// path is the EFFECTIVE path for planning (§3.2): the same entries the assembler would
// send, i.e. [old summary(user), kept…] with the system head excluded (it is never
// summarised and never part of the search). sizes holds real per-message tokens.
//
// The kept tail is max(budget, the newest MinKeptMessages): budget is how much the user wants to
// leave room for and MinKeptMessages is how little they will accept, so when the two contradict
// each other the tail is made of the floor (§2.1).
//
// Select is pure geometry: it does not know or care which trigger asked for the cut, so an
// automatic and a manual compaction of the same path land on the same boundary (§1.1).
func Select(path []*ir.Entry, sizes *asm.Sizes, nctx int, p Params) (*Plan, bool) {
	if nctx <= 0 {
		return &Plan{Reason: ReasonNCTXUnknown}, false
	}
	budget := p.Budget(nctx) // the cap as the user set it: what the plan reports as Budget
	suffix, _ := sizes.Suffix()
	n := len(path)
	if n == 0 {
		return &Plan{Reason: ReasonTooSmall}, false
	}
	total := suffix[0]
	// why this is checked before the search and not as one more floor inside it: this is the one refusal
	// where minSummarizeTokens is certainly the blocker — the whole path is smaller than the minimum
	// worth summarising, so no cut of any kind can pass it — and reporting "no legal boundary" instead
	// sends the reader looking for a tool span when the number to change is the floor itself (§2.3).
	if total < p.MinSummarizeTokens {
		return &Plan{Reason: ReasonTooSmall}, false
	}

	// budget caps the kept tail while MinKeptMessages floors it, and the two can contradict each other:
	// keepBudget 0 caps the tail at nothing while the floor says "keep N raw messages". The floor wins, and only
	// outward — allowed is raised to the cost of the deepest legal cut that still leaves N entries, never lowered,
	// because a floor can only ever demand more
	// (§2.1). Every entry is at
	// least one token, so suffix[] is strictly decreasing and the search below lands exactly on that
	// cut: no shallower tail fits the raised cap and no deeper one survives the floor.
	//
	// why the plan still reports the unrevised budget: "KeptTokens > Budget" is the whole story of this
	// paragraph, and it has to stay visible in the log and the inspector instead of being smoothed out.
	allowed := budget
	if p.MinKeptMessages > 0 && p.MinKeptMessages < n {
		// why not raised when MinKeptMessages >= n: keeping all of it means summarising nothing, and the
		// floors below refuse that rather than committing a compaction that replaced zero messages.
		if j := floorCut(path, p.MinKeptMessages); j >= 0 && suffix[j] > allowed {
			allowed = suffix[j]
		}
	}

	floors := func(j int) bool {
		if total-suffix[j] < p.MinSummarizeTokens {
			return false // the region is not worth a summary call
		}
		if p.MinKeptMessages > 0 && len(path)-j < p.MinKeptMessages {
			return false // the floor: made reachable by the raised cap above, never negotiable here
		}
		return true
	}

	// The byte bound, when there is one, is a floor on how deep the cut may be — and because both
	// searches below take the first candidate that passes, it is enough to know the shallowest position
	// whose kept tail is light enough and refuse anything before it. j == n is the end of the walk and
	// weighs nothing, so the bound always has a legal answer and cannot on its own produce "no boundary":
	// when a cut deep enough is refused it is a floor doing it, which is the refusal the reader can act on.
	//
	// The wire prefixes are walked once, for both byte rules: WirePrefixes is indexed by position like the
	// path, so a tail is the difference of two prefix sums, and the table is clamped to its own length
	// because the planning path may be shorter than the payload it was sized from — past the end of the
	// table a tail weighs nothing, which is also where the walk below stops by itself (a difference of 0
	// never exceeds a bound), so no index here can run off the slice.
	pre := sizes.WirePrefixes()
	keep := n
	if len(pre)-1 < keep {
		keep = len(pre) - 1
	}
	tailWire := func(j int) int {
		if j >= keep {
			return 0
		}
		return pre[keep] - pre[j]
	}

	minWire := 0
	if p.MaxWireBytes > 0 {
		for minWire < n && tailWire(minWire) > p.MaxWireBytes {
			minWire++
		}
	}

	// The cap swap: on a round a measured wall asked for, the kept tail is graded in bytes. Everything
	// else about the search is untouched — same phases, same shallowest-legal preference, same floors.
	byteCap := p.WireBudgetBytes > 0
	allowedWire := p.WireBudgetBytes
	if byteCap && p.MinKeptMessages > 0 && p.MinKeptMessages < n {
		if j := floorCut(path, p.MinKeptMessages); j >= 0 && tailWire(j) > allowedWire {
			allowedWire = tailWire(j) // the floor raises this cap outward too, never inward
		}
	}
	overCap := func(j int) bool {
		if byteCap {
			return tailWire(j) > allowedWire
		}
		return suffix[j] > allowed
	}
	wireBudget := 0
	if byteCap {
		wireBudget = allowedWire
	}
	userTurnsOK := func(j int) bool {
		if p.MinKeptUserTurns <= 0 {
			return true
		}
		count := 0
		for _, e := range path[j:] {
			if roleOf(e) == "user" {
				count++
			}
		}
		return count >= p.MinKeptUserTurns
	}

	// phase 1 — cut on a user-message span boundary (preferred: the summary covers whole turns)
	for j := 0; j < n; j++ {
		if roleOf(path[j]) != "user" {
			continue
		}
		if overCap(j) {
			continue
		}
		if j < minWire {
			continue // the wall cannot hold a tail this heavy
		}
		if !floors(j) || !userTurnsOK(j) {
			continue
		}
		id := path[j].ID
		return &Plan{
			Cut: j, BoundaryID: &id,
			SummarizeTokens: total - suffix[j], KeptTokens: suffix[j],
			KeptUserTurns: countUsers(path[j:]),
			Budget:        budget, WireBudget: wireBudget, KeptWire: tailWire(j), Replaced: j,
		}, true
	}

	// phase 2 — the boundary may also sit anywhere else that is legal: before an assistant message inside
	// a user-message span (that is what makes a cut a split one), on a user message phase 1's
	// minKeptUserTurns refused (a clean turn boundary, so not a split), or at j == n, which keeps
	// nothing (compact everything).
	// why j == n is written before roleOf(path[j]) in the Split expression: that index is one past the
	// end of the path on purpose, and Go's || short-circuits.
	for j := 0; j <= n; j++ {
		if j < n && !legalBoundary(path[j]) {
			continue
		}
		if overCap(j) {
			continue
		}
		if j < minWire {
			continue // the wall cannot hold a tail this heavy
		}
		if !floors(j) {
			continue
		}
		pl := &Plan{
			Cut: j, Split: j == n || roleOf(path[j]) != "user", Empty: j == n,
			SummarizeTokens: total - suffix[j], KeptTokens: suffix[j],
			KeptUserTurns: countUsers(path[j:]),
			Budget:        budget, WireBudget: wireBudget, KeptWire: tailWire(j), Replaced: j,
		}
		if j < n {
			// why minKeptUserTurns is not checked again here: the floor is a rule about turn boundaries
			// (phase 1), and a cut that reaches this line either is not a turn boundary at all or is the
			// only one that fits the tail — refusing then would turn the floor into a way to stop
			// compaction, which §2.3 does not allow.
			id := path[j].ID
			pl.BoundaryID = &id
		}
		return pl, true
	}
	return &Plan{Reason: ReasonNoBoundary}, false
}

// Tipping returns the PLANNING PATH of one replay round and the size table to plan it with: the
// shortest prefix of path whose estimated cost (head plus entries) first crosses level, or the whole
// path when nothing crosses it.
//
// Why a virtual path at all: a compaction is specced against the conversation as it would have been
// sent, and when one such event is over the window the answer is not a different compaction — it is
// the normal one run again from an earlier message (round 1 plans against [cmp0?, ...msgX], its
// summary becomes round 2's cmp0, and so on until the estimate is back under the line). Replaying against the full path every round would plan every round's cut against
// bytes the round never asks about, so a round is planned, summarised and judged exactly like a
// normal compaction of the prefix it was given — same floors, same boundary rules, same Select.
//
// The estimate is sizes', which is the estimate the loop's own accounting runs on: a prefix that
// does not tip on it is a path the trigger would not have fired on, and the caller plans it whole.
func Tipping(path []*ir.Entry, sizes *asm.Sizes, level int) ([]*ir.Entry, *asm.Sizes) {
	if sizes == nil || level <= 0 || len(path) == 0 {
		return path, sizes
	}
	n := sizes.Head()
	for i, e := range path {
		if e == nil {
			continue
		}
		n += sizes.Tokens(e.ID)
		if n > level {
			v := path[:i+1]
			return v, sizes.View(v)
		}
	}
	return path, sizes
}

// floorCut is the deepest cut index that still leaves keep entries at a legal boundary, or -1 when
// the path has no legal boundary that far back. Walking from n-keep towards 0 and stopping at the
// first legal entry rounds the cut OUTWARD on purpose: the kept tail grows past the floor rather
// than falling below it, which is the only reading of "keep at least N" that survives an illegal
// boundary (a tool result cannot start the kept tail, §2.2). Select only ever asks for 1 ≤ keep <
// len(path) (§2.1), but every keep is answered rather than left to index out of range.
func floorCut(path []*ir.Entry, keep int) int {
	// why keep <= 0 answers len(path): that cut keeps nothing, and keeping nothing is legal for every
	// path — phase 2 of Select writes it as j == n without a boundary check — so it is the deepest cut
	// there is, and path[len(path)] is exactly the index that does not exist.
	if keep <= 0 {
		return len(path)
	}
	for j := len(path) - keep; j >= 0; j-- {
		if legalBoundary(path[j]) {
			return j
		}
	}
	return -1
}

func roleOf(e *ir.Entry) string {
	if e == nil {
		return ""
	}
	if e.Kind == ir.KindCompaction {
		// The active summary travels with the user role and counts as a user message.
		return "user"
	}
	if e.Role == "" {
		return string(e.Kind)
	}
	return e.Role
}

// legalBoundary is §2.2: the boundary may be preceded by nothing, a user message or an
// assistant message — never a tool result and never the system head.
func legalBoundary(e *ir.Entry) bool {
	switch roleOf(e) {
	case "user", "assistant":
		return true
	}
	return false
}

// LegalBoundary is exported for the optional manual-inspector path (§4), which must
// validate exactly the same rule.
func LegalBoundary(e *ir.Entry) bool { return legalBoundary(e) }

func countUsers(path []*ir.Entry) int {
	n := 0
	for _, e := range path {
		if roleOf(e) == "user" {
			n++
		}
	}
	return n
}

// SummaryInstruction returns the summary instruction to append (§3.6). It is named apart from
// the Params.Instruction config override because a type cannot hold a field and a method of the
// same name.
func (p Params) SummaryInstruction(split bool) string {
	if split {
		if strings.TrimSpace(p.SplitInstruction) != "" {
			return p.SplitInstruction
		}
		return defaultSplitInstruction
	}
	if strings.TrimSpace(p.Instruction) != "" {
		return p.Instruction
	}
	return defaultInstruction
}

const defaultInstruction = `═══════════════════════════════════════════════════════════════
  CRITICAL: TASK CHANGE - MEMORY COMPRESSION MODE
═══════════════════════════════════════════════════════════════
  The conversation above has ENDED. You are now in MEMORY COMPRESSION MODE.

CRITICAL INSTRUCTIONS - READ CAREFULLY:

1. This is NOT a continuation of the conversation
2. DO NOT respond to any requests in the conversation above
3. DO NOT call ANY tools or functions
4. DO NOT use tool_calls in your response
5. Your response MUST be PURE TEXT ONLY

YOUR ONLY TASK: Create a comprehensive summary of the conversation above.

Compress the conversation above into a dense summary that lets the work continue without the original messages.

Include, concretely and with no pleasantries:
1) decisions and the reasoning behind them
2) facts, names, paths, URLs
3) code changes / file operations performed
4) important tool results
5) unfinished tasks and constraints

Keep it factual and self-contained. Write in the same language as the conversation.`

const defaultSplitInstruction = `═══════════════════════════════════════════════════════════════
  CRITICAL: TASK CHANGE - MEMORY COMPRESSION MODE
═══════════════════════════════════════════════════════════════
  The conversation above has ENDED. You are now in MEMORY COMPRESSION MODE.

CRITICAL INSTRUCTIONS - READ CAREFULLY:

1. This is NOT a continuation of the conversation
2. DO NOT respond to any requests in the conversation above
3. DO NOT call ANY tools or functions
4. DO NOT use tool_calls in your response
5. Your response MUST be PURE TEXT ONLY

YOUR ONLY TASK: Create a comprehensive summary of the conversation above.

Compress the conversation above into a dense summary that lets the work continue without the original messages. The cut falls inside the turn in progress, so write two parts:

(a) earlier conversation: decisions and their reasoning, facts, names, paths, URLs, work already completed
(b) the turn in progress: the current task goal (keep the user's wording when it is not long), how far it got, which files were touched, important tool results, the likely next step

Be concrete, no pleasantries. Write in the same language as the conversation.`

// Prefix adds the fixed marker to a summary text when creating the entry (§3.6).
func (p Params) Prefix(body string) string {
	marker := strings.TrimSpace(p.Marker)
	if marker == "" {
		return body
	}
	return marker + "\n" + strings.TrimLeft(body, " \t\n")
}

// SummaryCall is the summary request, in a shape the caller turns into a provider request.
// Keeping the type here means the policy layer never has to know about HTTP bodies, while the
// loop keeps full control of model and sampling parameters (§5.3).
type SummaryCall struct {
	Messages    []asm.Message
	Tools       []llm.Tool
	MaxTokens   int
	Temperature float64
	// Stream is always false (§3.5: the complete summary and that call's timings in one shot).
	Stream bool
}

// BuildRequest builds the summary call (§3.1 + §3.5 + §5.2 + §5.3).
//
// lastMessages must be the messages array the session actually sent last time — the same
// value produced by the assembler for the effective path, not a hand-made copy — so the
// rendered prompt shares its whole prefix with the live payload.
//
// tools must be exactly the tool array the loop sent: the chat template renders tool
// definitions at the start of the prompt, so a missing or reordered array forks at token 0.
func (p Params) BuildRequest(nctx int, lastMessages []asm.Message, tools []llm.Tool, split bool, userInstruction string) SummaryCall {
	call := SummaryCall{Temperature: p.Temperature, MaxTokens: p.SummaryCap(nctx)}
	instr := p.SummaryInstruction(split)
	if strings.TrimSpace(userInstruction) != "" {
		instr += "\n\nAdditional instruction from the user: " + strings.TrimSpace(userInstruction)
	}
	switch p.SummaryMode {
	case ModeTranscript:
		// No cache affinity by construction; used for servers that cannot take shape A.
		call.Messages = []asm.Message{{Role: "system", Content: instr}}
	default:
		msgs := make([]asm.Message, 0, len(lastMessages)+1)
		msgs = append(msgs, lastMessages...)
		msgs = append(msgs, asm.Message{Role: "user", Content: instr})
		call.Messages = msgs
		call.Tools = tools
	}
	return call
}

// Transcript renders the flat transcript of shape B (§3.1): `[role] content`, attachments as
// placeholders, tool calls degraded to a tool name — never base64 into a summary call.
func Transcript(path []*ir.Entry) string {
	var sb strings.Builder
	for _, e := range path {
		if e == nil {
			continue
		}
		role := roleOf(e)
		switch {
		case strings.TrimSpace(e.Content) != "":
			fmt.Fprintf(&sb, "[%s] %s\n", role, e.Content)
		case len(e.ToolCalls) > 0:
			names := make([]string, 0, len(e.ToolCalls))
			for _, tc := range e.ToolCalls {
				names = append(names, tc.Name)
			}
			fmt.Fprintf(&sb, "[%s called: %s]\n", role, strings.Join(names, ", "))
		case len(e.Parts) > 0:
			var bits []string
			for _, pt := range e.Parts {
				switch pt.Type {
				case ir.PartImage:
					name := pt.Name
					if name == "" {
						name = pt.MimeType
					}
					bits = append(bits, "[image: "+name+"]")
				default:
					if strings.TrimSpace(pt.Text) != "" {
						bits = append(bits, pt.Text)
					}
				}
			}
			fmt.Fprintf(&sb, "[%s] %s\n", role, strings.Join(bits, " "))
		}
	}
	return sb.String()
}

// SummarySize is the size used for the acceptance check (§3.4), and with it the size the summary
// occupies in the context: the completion tokens the server reported, else round(UTF-8 bytes / 4) —
// note /4, never raw bytes.
//
// A reported completion counts everything the model generated, and a thinking model spends most of that
// on reasoning nobody keeps: the path stores the summary, not the chain of thought (commitCompaction
// writes the text and drops the reasoning, whatever asm.sendReasoning says about replies). So the
// reported number is shared out by bytes between the two things it covers — the reasoning and the text —
// and only the text's share is the summary's size: 200 tokens over 40 bytes of reasoning and 60 of text
// is 120, not 200. Without reasoning, or without a server count, this is the old behaviour unchanged.
func SummarySize(reported, reasoningBytes int, text string) int {
	if reported <= 0 {
		return TextTokens(text)
	}
	if reasoningBytes <= 0 {
		return reported
	}
	share := reported * len([]byte(text)) / (reasoningBytes + len([]byte(text)))
	if share < 1 {
		return 1
	}
	return share
}

// Accepts is the acceptance check of §3.4. The kept region is NOT part of it in threshold
// mode: the boundary already constrained it to the budget. When n_ctx is unknown there is
// no basis for a judgement, so accept.
func (p Params) Accepts(nctx, summarySize int) bool {
	limit := p.SummaryCap(nctx)
	if limit <= 0 {
		return true
	}
	return summarySize <= limit
}

// MetaOf builds the compaction entry metadata (§3.8 step 1).
func MetaOf(p Params, plan *Plan, model string, contextUsedBefore, summarySize int) ir.CompactionMeta {
	return ir.CompactionMeta{
		BoundaryID:  plan.BoundaryID,
		Replaced:    plan.Replaced,
		IsSplitTurn: plan.Split,
		Model:       model,
		UsageBefore: contextUsedBefore,
		SummarySize: summarySize,
		SummaryMode: p.SummaryMode,
	}
}

// JSON is a small helper for debug output.
func JSON(v any) string {
	raw, err := json.Marshal(v)
	if err != nil {
		return fmt.Sprint(v)
	}
	return string(raw)
}
