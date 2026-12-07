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
		Mode:          "threshold-target",
		SummaryMode:   ModePrefixStable,
		SummaryScope:  ScopePath,
		ThresholdPct:  70,
		SummaryCapPct: 70,
		KeepBudgetPct: intp(defaultKeepBudgetPct),
		// MinKeptUserTurns ships at 0 and that is a decision, not an oversight. Phase 1 exists to serve this
		// knob, so 0 means "geometry decides the cut" — which is what sessions actually ran anyway, because an
		// omitted key decodes to 0 (README's config table): the 4 was only reachable by writing it down, and
		// almost nobody did. It is also the preference that costs the most exactly where compaction matters
		// most: on a tool-loop path the only user entry is an earlier summary, so insisting on a user boundary
		// pins the cut there and the path never shrinks. Opt-in is the honest default.
		MinKeptUserTurns:   0,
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
	// about, and the one column that shows whether a cut actually bought headroom. Select leaves it to the
	// caller now — the caller holds both rulers, and a plan should not guess which units to report in.
	KeptWire int `json:"keptWire,omitempty"`
	// Unit names the currency Budget and KeptTokens are spoken in, because the ruler this round was planned
	// with is what decides it and nothing else in this struct can: "tokens" or "bytes". Numbers read in the
	// wrong unit are worse than no numbers.
	Unit string `json:"unit,omitempty"`
	// Replaced is the number of entries the summary replaces.
	Replaced int
	// Reason is empty when the plan is usable.
	Reason Reason
	// Detail says, for a refusal, which rule killed which candidate. It exists because "no legal boundary
	// keeps enough context" leaves the reader with three knobs to lower and no way to know which one is
	// actually the blocker — observed 2026-11-22 on a path whose newest entry alone was four times the
	// whole keepBudget, where the refusal was really about the shape of one message. Empty when usable.
	Detail string `json:"detail,omitempty"`
}

// firstWorthSummarising is the shallowest cut whose region reaches worth — the position that keeps the
// most while still leaving something worth a summary call. It always lands: Select has already refused a
// path whose total is below the minimum, so at worst the walk ends at len(path) and the answer is 0 kept.
func firstWorthSummarising(tok Ruler, worth int) int {
	for j := 0; j <= tok.Len(); j++ {
		if tok.Region(j) >= worth {
			return j
		}
	}
	return tok.Len()
}

// Select runs the two-phase, boundary-first selection of §2.3.
//
// path is the EFFECTIVE path for planning (§3.2): the same entries the assembler would
// send, i.e. [old summary(user), kept…] with the system head excluded (it is never
// summarised and never part of the search). tok is this round's currency: whichever unit it prices in is
// the unit the demand (Budget) and the hard bound (Wall) are spoken in, and Select never asks which one
// it was handed — that decision belongs to the caller, which is the only place that knows whether the
// wall was measured.
//
// The kept tail is the newest entries worth at least max(budget, MinKeptMessages): both numbers are
// demands and neither is a ceiling — keepBudget% asks in tokens, MinKeptMessages asks in messages — so
// a candidate cut is rejected for keeping too little, never for keeping too much, and the search takes
// the deepest legal cut that still honours the demand (§2.1). That is the whole point of asking in two
// units: summarise as much as possible without ever abandoning the budget. The collapse the ceiling used
// to allow is the loud one — a single newest message bigger than the budget answered "nothing fits, keep
// nothing", and the model was shown a summary with no question in it. A tail of 0 is therefore legal
// exactly when nothing was asked for: keepBudget 0 and minKeptMessages 0.
//
// Select is pure geometry: it does not know or care which trigger asked for the cut, so an
// automatic and a manual compaction of the same path land on the same boundary (§1.1).
func Select(path []*ir.Entry, tok Ruler, p Params) (*Plan, bool) {
	if !tok.Known() {
		// No line to plan against: for a token ruler that is an unknown window; for a byte ruler, neither a
		// ceiling nor a byte demand. Either way there is no basis for a budget, so keep everything (§3.10).
		return &Plan{Reason: ReasonNCTXUnknown}, false
	}
	// The demand comes from the ruler rather than from Params: keepBudget% is what a token ruler asks for
	// and WireBudgetBytes what a byte ruler asks for, and whoever handed the ruler over already decided
	// which currency this round is graded in. Select never asks which unit it is holding.
	budget := tok.Budget()
	n := len(path)
	if n == 0 {
		return &Plan{Reason: ReasonTooSmall}, false
	}
	total := tok.Entries()
	// why this is checked before the search and not as one more floor inside it: this is the one refusal
	// where minSummarizeTokens is certainly the blocker — the whole path is smaller than the minimum
	// worth summarising, so no cut of any kind can pass it — and reporting "no legal boundary" instead
	// sends the reader looking for a tool span when the number to change is the floor itself (§2.3).
	if total < p.MinSummarizeTokens {
		return &Plan{Reason: ReasonTooSmall}, false
	}

	// budget and MinKeptMessages are both demands, and allowed is the number they agree on: keepBudget%
	// asks in tokens and MinKeptMessages asks in messages, so when those messages cost more than the
	// tokens, allowed is raised to their cost — outward only, because a demand can only ever ask for more
	// (§2.1). Every entry is at least one token, so the ruler's Tail falls strictly as the cut goes deeper,
	// and the search below lands exactly on the deepest cut that still meets the demand: no shallower cut
	// is ever needed to honour it, and no deeper one survives it.
	//
	// why the plan still reports the unrevised budget: "KeptTokens > Budget" is the whole story of this
	// paragraph, and it has to stay visible in the log and the inspector instead of being smoothed out.
	allowed := budget
	if p.MinKeptMessages > 0 && p.MinKeptMessages < n {
		// why not raised when MinKeptMessages >= n: keeping all of it means summarising nothing, and the
		// floors below refuse that rather than committing a compaction that replaced zero messages.
		if j := floorCut(path, p.MinKeptMessages); j >= 0 && tok.Tail(j) > allowed {
			allowed = tok.Tail(j)
		}
	}

	floors := func(j int) bool {
		if tok.Region(j) < p.MinSummarizeTokens {
			return false // the region is not worth a summary call
		}
		if p.MinKeptMessages > 0 && len(path)-j < p.MinKeptMessages {
			return false // the floor: made reachable by the raised cap above, never negotiable here
		}
		return true
	}

	// One ruler, one currency: the demand (Budget) and the search's reach (Wall) are both spoken in the
	// deciding ruler's unit. The post-body round's byte bound is parked with the body work — it is what
	// clouded the token question for two rounds — so nothing here asks a byte question, and the tests that
	// pinned one are skipped with that reason rather than left red. When bytes come back they come back as
	// a maximum (a reach, in the same arithmetic as jcap), never as a second floor.
	wall := tok.Wall()
	tooHeavy := func(j int) bool { return wall > 0 && tok.Tail(j) > wall }
	// The demand is then capped by what the path can actually hand over, under BOTH of its other rules at
	// once: the region left behind has to stay worth a summary call, and the tail has to stay carriable
	// through the wall. Both constraints push the cut the same way (deeper), so the largest tail satisfying
	// both sits at the deeper of their two thresholds. Above that a demand is not a demand any more, it is a
	// refusal of the whole exercise: keepBudget at 20% of a 128k window is 25.6k tokens, and a manual
	// /compact on a short session would answer "no legal boundary" to someone who asked for the obvious
	// thing, when the honest sentence is "this is all there is to keep".
	//
	// The wall belongs in this arithmetic as a reach, not as a veto. The deeper the cut, the lighter the
	// tail, so the wall and the search agree on direction and disagree only about where to stop: the wall
	// decides how far a demand can reach, and above that reach the demand steps down to the deepest position
	// the transport can carry. The single case a wall answers alone is a wall no tail at all can cross, and
	// that sentence belongs to the guard, not to the search.
	jcap := firstWorthSummarising(tok, p.MinSummarizeTokens)
	if wall > 0 {
		for j := 0; j <= n; j++ {
			if !tooHeavy(j) {
				if j > jcap {
					jcap = j
				}
				break
			}
		}
	}
	// …and the cap has to be measured at a position the search may actually stand on. jcap's own legality
	// was never checked, so a path whose first worth-summarising position is a tool result — the common
	// shape: a user message, an assistant with a huge call, the tool result — capped the demand by a tail
	// nobody is allowed to keep: the demand stepped down, the cut stayed illegal, and the round still
	// answered "no legal boundary keeps enough context" (agentloop/64k/cjk, 2026-11-22: a 3-entry
	// sub-path, demand 11,026, the only reachable position the last one).
	// Advancing to the next reachable position is also what §2 ②' other half asks for: when keepBudget
	// cannot be met, the round takes the NEAREST cut, and the nearest cut is the shallowest position that
	// is legal, leaves a region worth a call and honours the message floor. Capping the demand there makes
	// that position pass the search's own test, so the round commits instead of refusing.
	for jcap < n && (!legalBoundary(path[jcap]) || !floors(jcap)) {
		jcap++
	}
	if allowed > tok.Tail(jcap) {
		allowed = tok.Tail(jcap)
	}
	// tooThin is the rejection: a candidate is refused for keeping less than the demand. j == n weighs
	// nothing, so an empty tail survives only when nothing was asked for (keepBudget 0 with no message
	// floor), which is the one case the spec calls "head + summary only".
	tooThin := func(j int) bool { return tok.Tail(j) < allowed }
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

	// Nothing demands a tail, so the cut that summarises everything wins before any boundary preference.
	// Under the ceiling reading this needed no special case — every non-empty tail was over a cap of 0 and
	// fell out of the search — but a floor is satisfied by everything, so j == n has to be chosen, not
	// merely tolerated. minKeptMessages is checked here rather than by allowed, because a floor of N >= n
	// leaves allowed at 0 while still refusing to keep nothing (§2.1: that case answers NoBoundary).
	if allowed == 0 && p.MinKeptMessages == 0 {
		return &Plan{
			Cut: n, Split: true, Empty: true,
			SummarizeTokens: tok.Region(n), KeptTokens: 0,
			KeptUserTurns: 0, Budget: budget, Unit: tok.Unit(), Replaced: n,
			WireBudget: p.WireBudgetBytes,
		}, true
	}

	// phase 1 — cut on a user-message span boundary (preferred: the summary covers whole turns). Walked
	// from the deep end: the budget is a floor, so the first candidate that meets it is also the cut that
	// summarises the most, which is what a compaction is for.
	//
	// It exists to honour minKeptUserTurns, so at 0 it must not run at all: an operator who set that knob to
	// 0 is saying "geometry decides, not turn shape". Leaving this loop in force anyway was how a tool-loop
	// session pinned its cut to the only user entry on the path — the previous summary — and then re-folded
	// that summary every round (ds4-role, 2026-11-23: 540 entries, replaced=1, before=210732 after~208560,
	// and a 94.5 MiB body wall that none of it relieved, with keepBudget at 1% and 3% behaving alike because
	// no budget was deciding anything). The shipped default is 4, so ordinary conversations keep the
	// preference; 0 now means what it says.
	for j := n - 1; j >= 0 && p.MinKeptUserTurns > 0; j-- {
		if roleOf(path[j]) != "user" {
			continue
		}
		if tooThin(j) {
			continue
		}
		if tooHeavy(j) {
			continue // this ruler's hard bound: the tail is heavier than it can be carried
		}
		if !floors(j) || !userTurnsOK(j) {
			continue
		}
		id := path[j].ID
		return &Plan{
			Cut: j, BoundaryID: &id,
			SummarizeTokens: tok.Region(j), KeptTokens: tok.Tail(j),
			KeptUserTurns: countUsers(path[j:]),
			Budget:        budget, Unit: tok.Unit(), Replaced: j,
			WireBudget: p.WireBudgetBytes,
		}, true
	}

	// phase 2 — the boundary may also sit anywhere else that is legal: before an assistant message inside
	// a user-message span (that is what makes a cut a split one), on a user message phase 1's
	// minKeptUserTurns refused (a clean turn boundary, so not a split), or at j == n, which keeps
	// nothing (compact everything).
	// why j == n is written before roleOf(path[j]) in the Split expression: that index is one past the
	// end of the path on purpose, and Go's || short-circuits.
	for j := n; j >= 0; j-- {
		if j < n && !legalBoundary(path[j]) {
			continue
		}
		if tooThin(j) {
			continue
		}
		if tooHeavy(j) {
			continue // this ruler's hard bound: the tail is heavier than it can be carried
		}
		if !floors(j) {
			continue
		}
		pl := &Plan{
			Cut: j, Split: j == n || roleOf(path[j]) != "user", Empty: j == n,
			SummarizeTokens: tok.Region(j), KeptTokens: tok.Tail(j),
			KeptUserTurns: countUsers(path[j:]),
			Budget:        budget, Unit: tok.Unit(), Replaced: j,
			WireBudget: p.WireBudgetBytes,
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
	// Nothing passed, and the walk that proved it is already over: "no legal boundary keeps enough context"
	// on its own leaves the reader to reconstruct which rule refused what, from numbers the log does not
	// carry. So walk the path once more and classify every candidate by the first rule that turned it down.
	// Only on this road — a successful selection pays nothing for the explanation.
	var thin, orphan, tiny, short, wallled, other int
	want := allowed
	for j := 0; j <= n; j++ {
		switch {
		case tooThin(j):
			thin++
		case j < n && !legalBoundary(path[j]):
			orphan++
		case tok.Region(j) < p.MinSummarizeTokens:
			tiny++
		case p.MinKeptMessages > 0 && n-j < p.MinKeptMessages:
			short++
		case p.MaxWireBytes > 0 && tooHeavy(j):
			wallled++
		default:
			// Everything this walk applies is satisfied, yet a phase still did not choose it: the only
			// rules phase 1 adds are the user-message edge and its kept-turn count, so this count is the
			// honest remainder rather than a bug.
			other++
		}
	}
	var parts []string
	// add prepends the count itself: the sentence is always "N did X", and passing N through the format's
	// leading %d instead (as this did first) silently shifts every argument by one — which go vet catches
	// only for the calls that have no arguments at all.
	add := func(count int, format string, args ...any) {
		if count > 0 {
			parts = append(parts, fmt.Sprintf("%d "+format, append([]any{count}, args...)...))
		}
	}
	add(thin, "kept less than keepBudget's %d %s", want, tok.Unit())
	add(orphan, "opened the tail on an orphaned tool result")
	add(tiny, "left a region under minSummarizeTokens (%d)", p.MinSummarizeTokens)
	add(short, "kept fewer than minKeptMessages (%d)", p.MinKeptMessages)
	add(wallled, "were heavier than the byte wall")
	add(other, "passed every rule and were still not chosen")
	return &Plan{
		Reason: ReasonNoBoundary,
		Detail: fmt.Sprintf("no cut works: %s. the newest entry alone costs %d %s against that demand",
			strings.Join(parts, ", "), tok.Tail(n-1), tok.Unit()),
	}, false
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
// The estimate is the ruler's, which is the estimate the loop's own accounting runs on: a prefix that
// does not tip on it is a path the trigger would not have fired on, and the caller plans it whole.
//
// The ruler must be built from this same path: the walk runs over the ruler's positions and the cut is
// taken at that index in path. The old walk skipped a nil entry and still cut at its index in path, and
// so does this one — they disagree only about a path containing nils, which is already outside what the
// assembler can send.
func Tipping(path []*ir.Entry, tok Ruler, level int) ([]*ir.Entry, Ruler) {
	if tok == nil || level <= 0 || len(path) == 0 {
		return path, tok
	}
	n := tok.Fixed()
	for i := 0; i < tok.Len() && i < len(path); i++ {
		n += tok.At(i)
		if n > level {
			v := path[:i+1]
			return v, tok.View(v)
		}
	}
	return path, tok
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
