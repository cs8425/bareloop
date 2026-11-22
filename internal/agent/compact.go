package agent

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"time"

	"bareloop/internal/asm"
	"bareloop/internal/compact"
	"bareloop/internal/ir"
	"bareloop/internal/llm"
)

// CompactResult is what one compaction attempt reports. Every path out of the compactor
// returns a reason (spec §3.9: never fail silently — the inspector and the log line carry
// the exact reason a compaction did not happen).
type CompactResult struct {
	// Noop means the caller should not even report it (below trigger, trigger disabled…).
	Noop bool `json:"noop,omitempty"`
	// Committed means a compaction entry was written.
	Committed bool `json:"committed"`
	// Skipped is the human-readable reason nothing was committed.
	Skipped string `json:"skipped,omitempty"`

	Trigger  compact.Trigger `json:"trigger,omitempty"`
	Manual   bool            `json:"manual,omitempty"`
	EntryID  string          `json:"entryId,omitempty"`
	Boundary string          `json:"boundary,omitempty"`
	// Empty marks compact-everything: the boundary field is absent (spec §2.5).
	Empty bool `json:"empty,omitempty"`
	// Split marks a cut that is not a user-message span boundary (§2.3): the summary covers part of a
	// turn, or the whole path when Empty.
	Split      bool `json:"split,omitempty"`
	Replaced   int  `json:"replaced,omitempty"`
	Summarized int  `json:"summarizeTokens,omitempty"`
	Kept       int  `json:"keptTokens,omitempty"`
	// KeptWire is what the kept tail weighs, and WireBudget the byte cap the cut was graded against.
	// WireBudget is 0 whenever the token cap did the work, so a non-zero one is the mark of a round the
	// wall itself planned — and KeptWire is the column that shows whether the cut bought headroom or only
	// cleared the floor by a few megabytes.
	KeptWire   int `json:"keptWire,omitempty"`
	WireBudget int `json:"wireBudget,omitempty"`
	Attempts   int `json:"attempts,omitempty"`
	// SummaryUsage is every summariser call this compaction made, failures included —
	// the line items behind the committed entry's usage total, and the whole record for a
	// round that committed nothing (a stop has no entry to attach a bill to).
	SummaryUsage  []ir.SummaryAttempt `json:"summaryUsage,omitempty"`
	Model         string              `json:"model,omitempty"`
	SummaryText   string              `json:"-"`
	SummaryTokens int                 `json:"summaryTokens,omitempty"`
	SummaryCap    int                 `json:"summaryCap,omitempty"`
	// Before is the real contextUsed before the commit; After is the derived estimate after
	// it (the real number only comes back with the next completion, spec §3.8.6).
	Before int `json:"before"`
	After  int `json:"after"`
	// Gate records what the user decided when the summary stayed oversized.
	Gate string `json:"gate,omitempty"`
	// Rounds is the replay round this result committed through: 1 for an ordinary compaction, N
	// when the catch-up replays (each round commits its own entry; this reports the last one).
	// Absent when nothing committed.
	Rounds int `json:"rounds,omitempty"`
}

// byteRound is the option that grades a round's kept tail in BYTES instead of tokens. Only the 413 rescue
// passes it, because that is the one place the wall is a measurement rather than a prediction: the unit
// that failed is the unit the plan has to answer in (compact.Params.WireBudgetBytes). The pre-send guard
// acts on the same wall without it — reaching 90% of a ceiling is not the same claim as being refused by
// it, and a byte cap sized from the path is far more aggressive than the token cap it replaces.
type byteRound bool

const planInBytes = byteRound(true)

func wantsBytes(opts []byteRound) bool {
	for _, o := range opts {
		if o {
			return true
		}
	}
	return false
}

// compactHere is the entry point used by the loop (T1/T2) and by the pre-send guard.
// It performs the cheap checks that keep the caller from taking the lock at all.
func (s *Session) compactHere(ctx context.Context, trig compact.Trigger, force bool, opts ...byteRound) CompactResult {
	cfg := s.Config()
	manual := trig == compact.TriggerManual
	res := CompactResult{Trigger: trig, Manual: manual}
	if !manual && !cfg.Compact.UseAuto() {
		res.Noop = true
		res.Skipped = string(compact.ReasonAutoOff)
		return res
	}
	if trig == compact.TriggerInLoop && !cfg.Compact.UseInLoop() {
		res.Noop = true
		res.Skipped = string(compact.ReasonInLoopOff)
		return res
	}
	if s.isGenerating() && !force {
		// Spec §1.1: compaction never runs while a generation is in flight.
		res.Skipped = string(compact.ReasonNotStreaming)
		return res
	}
	if !manual && !force {
		nctx := s.nctxLocked()
		used, available := s.usedNow()
		if nctx <= 0 {
			res.Noop = true
			res.Skipped = string(compact.ReasonNCTXUnknown)
			return res
		}
		if !available {
			res.Noop = true
			res.Skipped = string(compact.ReasonNoUsage)
			return res
		}
		// The trigger is a comparison against the last real measurement, and a forced compaction is
		// exactly the case where that number is known to be wrong: the provider refused the payload,
		// or the pre-send guard measured more than the window. Skipping then left the session bricked,
		// because every later turn sends the same oversized payload (observed: "could not shrink it
		// (context usage below threshold)" next to a 185k-token request against a 40960 window).
		// force overrides this measurement only - never the policy above it (auto off, in-loop off),
		// so "never compact automatically" is still respected and the caller says what to do instead.
		if !cfg.Compact.ShouldTrigger(nctx, used, available) {
			res.Noop = true
			res.Skipped = string(compact.ReasonBelowTrigger)
			return res
		}
	}
	return s.doCompact(ctx, trig, manual, force, "", opts...)
}

// CompactNow is trigger T3: the user pressed the button. Manual compaction bypasses the
// trigger condition and the need for real usage, never the safety floors and never the cut
// itself (§1.1), and it still runs the full acceptance gate.
//
// The summary belongs to the session rather than to the request that asked for it: nothing the work
// produces depends on the caller still being there, and a closed tab or a proxy that gave up is not a
// change of mind. So it runs on a context of its own, and the only hand on its cancellation is Stop() -
// which is also the only way to end one early, and ends it by committing nothing (the path is simply
// still the one it was, and the next compaction starts from scratch).
func (s *Session) CompactNow(ctx context.Context, instruction string) (CompactResult, error) {
	res := CompactResult{Trigger: compact.TriggerManual, Manual: true}
	if s.isGenerating() {
		return res, errors.New(string(compact.ReasonNotStreaming) + " — abort the run first, then compact")
	}
	// why a session holding an unanswered tool call is refused rather than allowed: it reports "running"
	// and is not generating, so nothing else stops a compaction from cutting the path at that call — and
	// the wake would then find the call it exists to answer sitting behind a summary boundary, with the
	// result it produces a second answer to a call that already has one.
	if s.isAnswering() {
		return res, errors.New(string(compact.ReasonUnanswered) + " — let it answer or interrupt it, then compact")
	}
	if !s.compMu.TryLock() {
		return res, errors.New(string(compact.ReasonAlreadyActive))
	}
	defer s.compMu.Unlock()

	ctx, cancel := context.WithCancelCause(context.WithoutCancel(ctx))
	defer cancel(nil)
	// Announced the way doCompact announces its own, for the same three reasons: status says so, the
	// composer has something to press, and Send starts no run in the middle of a summary. Deliberately
	// not leaveCompaction, which continues a run when the path ends on a question - asking for a summary
	// is not asking for another turn.
	s.mu.Lock()
	s.compactCancel = cancel
	s.compacting = true
	if s.phase == phaseIdle {
		s.phase = phaseCompacting
	}
	s.mu.Unlock()
	s.emitState()
	defer s.endManualCompaction()

	r := s.runCompact(ctx, compact.TriggerManual, true, false, instruction)
	return r, nil
}

// endManualCompaction puts back what CompactNow announced, in the order leaveCompaction uses: the flags
// first and the state event after, so no reader is told about a summary by the event that ends it.
//
// Then it releases whatever waited behind the summary. That is safe here and only here, and the reason is
// worth keeping next to the line: a manual summary cannot share its session with a debt, because CompactNow
// refuses to start while a run is generating or while the path owes an answer. So anything in this session's
// queue is a message a person typed while the summary was running, and draining it cannot be writing
// between a tool call and its result - the hole flushHeld exists to avoid.
//
// If the flush wrote anything, this is the one case where a manual summary asks for a run: not because a
// summary wants a turn (it never does, which is why this deliberately is not leaveCompaction), but because
// a message that just landed is a question with no other owner. A summary that was skipped or stopped
// appended nothing, so a path that was already holding an older unanswered question keeps holding it.
func (s *Session) endManualCompaction() {
	s.mu.Lock()
	s.compactCancel = nil
	s.compacting = false
	if s.phase == phaseCompacting {
		s.phase = phaseIdle
	}
	// A summary holds a queue, and a held queue is a promise (park.go). This is where the promise is paid:
	// the flush below writes what waited, and the run started after it is the one that answers. Cleared here
	// rather than left for some run's epilogue to notice, because this function owns the queue from this
	// moment and a promise kept twice would be a run nobody asked for.
	s.acceptedWhileBusy = false
	s.mu.Unlock()
	s.emitState()
	if s.flushHeld() == 0 {
		return
	}
	s.mu.Lock()
	if s.phase == phaseIdle {
		s.startRunLocked(context.Background(), 0)
	}
	s.mu.Unlock()
}

// manualSummaryLocked reports whether this session is inside a manual summary - the one compaction a person
// asked for, and the only one whose cancellation the session owns, since compactCancel is written by
// CompactNow and cleared on every way out of it. A run's own in-loop summary is not this: that session has a
// run holding its messages, and answeringLocked already covers it. Callers hold s.mu.
func (s *Session) manualSummaryLocked() bool { return s.compactCancel != nil }

// enterCompaction takes the compaction lock. Spec §1.4 requires the lock to be taken before
// the first await, so the window "summary generated, entry not yet committed" cannot be
// entered twice and cannot overlap the workflow.
func (s *Session) enterCompaction() bool {
	if !s.compMu.TryLock() {
		return false
	}
	s.mu.Lock()
	s.compacting = true
	if s.phase == phaseIdle {
		s.phase = phaseCompacting
	}
	s.mu.Unlock()
	s.emitState()
	return true
}

// leaveCompaction puts back what enterCompaction announced. It deliberately does not drain anything held: the
// run that asked for this summary owns the queue and writes it at its own turn boundary (turns), and draining
// here would put a message between a tool call and its result. All it does is continue the loop when the path
// now ends on a question nobody has answered (§1.4/§6), which is the state an end-of-turn compaction leaves.
func (s *Session) leaveCompaction() {
	s.mu.Lock()
	s.compacting = false
	if s.phase == phaseCompacting {
		s.phase = phaseIdle
	}
	s.mu.Unlock()
	s.compMu.Unlock()
	s.emitState()
	// A path ending on a question nobody answered is the state an end-of-turn compaction leaves behind, and
	// it needs a run to read it (§1.4/§6).
	if s.endsWithUserMsg() {
		s.mu.Lock()
		if s.phase == phaseIdle {
			s.startRunLocked(context.Background(), 0)
		}
		s.mu.Unlock()
	}
}

// doCompact wraps runCompact with the lock.
func (s *Session) doCompact(ctx context.Context, trig compact.Trigger, manual, force bool, instruction string, opts ...byteRound) CompactResult {
	if !s.enterCompaction() {
		r := CompactResult{Trigger: trig, Manual: manual}
		r.Skipped = string(compact.ReasonAlreadyActive)
		r.Noop = !manual
		return r
	}
	defer s.leaveCompaction()
	return s.runCompact(ctx, trig, manual, force, instruction, opts...)
}

// runCompact is the whole compaction run: plan, summarise, gate, commit — replayed until the
// context is back inside the line. manual decides only whether real usage is required (§1.1);
// compact.Select chooses the same cut either way.
//
// Replay is what "the conversation grew past the window" was always specced to mean: pretend the
// messages are still being appended one at a time and run the normal compaction at the message that
// tipped the context over — once per tipping point, in one breath. Round 1 summarises
// [cmp0?, ...msgX] into cmp1; round 2 plans against [cmp1, kept..., ...msgY] exactly like the next
// turn would have, and so on until the estimate of the whole real path (sizes.Total, the number
// every trigger reads) is back under threshold% of n_ctx. An ordinary compaction — a path that
// tipped once — runs exactly one round and behaves exactly as it always did: the loop is invisible,
// there is no new switch, and every rule (floors, acceptance, attempts, the gate) binds each round
// as if it were the only one. A gate skip aborts the whole replay: the rounds already committed are
// real compactions and stay, which is what a stop mid-catch-up meant in the one-message-at-a-time
// world this replays.
func (s *Session) runCompact(ctx context.Context, trig compact.Trigger, manual, force bool, instruction string, opts ...byteRound) CompactResult {
	res := CompactResult{Trigger: trig, Manual: manual}
	for round := 1; ; round++ {
		var more bool
		res, more = s.compactOnce(ctx, trig, manual, force, instruction, round, wantsBytes(opts), res)
		if !more {
			return res
		}
	}
}

// maxReplayRounds guards the replay against a world gone wrong — not against a long conversation:
// every round commits a region of at least one entry (Select's floors), so the path shrinks
// monotonically and honest rounds run out long before the guard can be reached.
const maxReplayRounds = 100

// compactOnce runs one round of the replay: one normal compaction of this round's virtual path,
// committing at most one entry. It reports whether another round follows (a commit whose estimate
// is still over the line, commitRound). res carries across rounds and the report aggregates: the
// per-round fields describe the last round, SummaryUsage is every round's bill — while each
// committed entry carries only what its own round spent, never the run's running total.
func (s *Session) compactOnce(ctx context.Context, trig compact.Trigger, manual, force bool, instruction string, round int, wire bool, res CompactResult) (CompactResult, bool) {
	cfg := s.Config()
	p := cfg.Compact
	// A round the provider forced out of us is never "not worth a call". minSummarizeTokens exists to spare
	// pointless traffic, not to brick a session, and after a 400 the compaction is the only lever left. The
	// case that made this visible (normal/64k/cjk, 2026-11-22): the owed-send floor held M5 and the error
	// reply out of the region, which left only the older summaries to fold — a region our ruler priced far
	// below minSummarizeTokens — so the rescue answered "no legal boundary keeps enough context" and the run
	// died with an unanswered question that would have fitted on its own. Only for a forced round, and only
	// for the in-loop trigger: a manual /compact still means "show me whether there is anything to fold".
	if force && trig == compact.TriggerInLoop {
		p.MinSummarizeTokens = 0
	}
	// The body ceiling gets a vote on where the cut lands, and outside a 413 round only in the direction
	// of cutting deeper (compact.Params.MaxWireBytes). Without it a path of images is planned as if
	// history were free in bytes: the token budget happily keeps twenty-five screenshots because they are
	// twelve thousand tokens, while the endpoint refuses the request they serialize into, and every turn
	// then pays a compaction that could not have rescued it. Derived from the session's ceiling rather
	// than the config because the ceiling is half learned — it is a measured refusal most of the time.
	//
	// A round the wall actually refused (wire) does not stop there: it moves the ceiling from a veto into
	// the cap itself, sized from the bytes the path weighs (see below), because "the shallowest cut that
	// still fits" leaves no headroom for a turn that is still growing — measured: three compactions in
	// ninety seconds, the request parked at 95 MiB against a 102 MiB wall the whole time.
	p.MaxWireBytes = s.keptWireBudget()

	// Planning input = assembler input: both come out of the single choke point (§3.2).
	built, sizes, tools, err := s.build()
	if err != nil {
		// The window could not be read: there is no planning input, and a compaction without one
		// is exactly the thing §1.1 refuses to guess its way through. Mid-replay the earlier rounds
		// keep — what committed is a real compaction, and nothing here guesses a second one.
		res.Skipped = "window read failed: " + err.Error()
		s.logf("compaction (%s): skipped: %v", trig, err)
		return res, false
	}
	region := built.Entries
	// The cap swap, for the round a measured wall refused: the kept tail is then graded against a fifth
	// of what the path weighs instead of a fifth of the window. Both numbers are the same percentage of
	// "what there is to keep", which is the whole point — the token one is meaningless when the thing that
	// just failed was a byte count, and the two disagree by four orders of magnitude on a path of images
	// (an entry the provider bills at 505 tokens can carry 3.7 MiB of base64).
	if wire {
		if pct := p.KeepPct(); pct > 0 {
			p.WireBudgetBytes = sizes.WireTotal() * pct / 100
			// Parked with the rest of the post-body work: this number no longer decides the cut — the token
			// ruler does, in every round — so it is reported as the byte allowance the wall was asked about,
			// not as "the unit the tail is graded in". When the body comes back into scope, this is the line
			// that either becomes a wall input or goes away.
			s.logf("compaction: this round was asked by the body wall — the byte allowance is %s of the %s the path weighs (keepBudget %d%%); the cut is still decided in tokens",
				humanBytes(p.WireBudgetBytes), humanBytes(sizes.WireTotal()), pct)
		}
	}
	nctx := s.nctxLocked()
	res.Model = cfg.LLM.Model
	if nctx <= 0 {
		// Without n_ctx there is no basis for a budget, so refuse and keep everything (§3.10).
		res.Skipped = string(compact.ReasonNCTXUnknown)
		return res, false
	}
	before, available := s.usedNow()
	// A replay round has no "now" to measure: usedNow() was zeroed by the first commit (spec 1.5)
	// and is restored by the next completion, while usedNow's real subject — the payload before the
	// first commit — no longer exists. Its before is the estimate of what the path is.
	replay := round > 1
	// "No measurement, so do not guess" is a rule for a round we start on our own: without a number a
	// voluntary compaction might fold a conversation that was perfectly well off. A FORCED round has its
	// measurement already in hand — the server just refused this very payload — and skipping there is how a
	// session cannot bootstrap: at 1 token per byte the first turn of a dense session is refused, so no usage
	// ever arrives, so the rescue declines to act, so the same oversized request goes out again
	// (normal/64k/dense and agentloop/64k/dense, 2026-11-24: "real context usage unavailable: not guessing"
	// three times over, with I2 losing M3, M4 and M5 to summaries nothing ever answered).
	if !manual && !available && !replay && !force {
		res.Skipped = string(compact.ReasonNoUsage)
		return res, false
	}
	// Where there is no server number to report, the ruler's estimate of the path is what we print, and it
	// says so: replay rounds already do this (§1.5 zeroes usedNow at the first commit), and a bootstrap round
	// has nothing else. Refusing to guess the TRIGGER is the discipline above; naming the size we are working
	// from is not a guess, it is the only number in the room.
	if replay || !available {
		res.Before = sizes.Total()
	} else {
		res.Before = before
	}

	// This round plans against a virtual path: the real one cut at the entry whose estimate first
	// tips it past the trigger line (compact.Tipping). A path that never tips past the line by more
	// than one message — every ordinary compaction — is planned whole, exactly as it always was;
	// past that point each round is asked only about the bytes up to the tipping message, and the
	// entries behind it do not exist for this round's plan, request, or bill.
	level := p.TriggerLevel(nctx)
	// One ruler per round, in the currency that round is graded in: tokens normally, bytes on the round a
	// measured wall refused — where the kept tail is a fifth of what the path weighs instead of a fifth of
	// the window, because the two disagree by four orders of magnitude on a path of images.
	// This is the whole fork that used to live inside Select, and it lives here because this is the only
	// place that knows whether the wall was measured: Select is told which ruler to use and never asks what
	// unit it is holding.
	// One currency decides the cut, always tokens. The post-body round used to swap the deciding ruler to
	// bytes (WireBudgetBytes acting as a floor), and that is the half parked with the body work: a byte
	// floor demanded MORE of the kept tail than the wall could carry — it kept the 800 KiB entry that had
	// just been refused for being 800 KiB. What still works here is the carrier below, where bytes are only
	// ever a maximum, and a maximum never fights the search over direction.
	lineRuler := compact.TokenRuler(sizes, region, nctx, p)
	virt, tok := compact.Tipping(region, lineRuler, level)
	vsizes := sizes
	if vsizes != nil {
		vsizes = sizes.View(virt)
	}
	if replay {
		s.logf("compaction (%s): replay round %d: %d of %d entries, the virtual path is ~%d tokens against the %d-token line",
			trig, round, len(virt), len(region), vsizes.Total(), level)
	}
	// The byte ruler that used to be handed over as a second, carrying scale is parked with the post-body
	// work (it is the same thing that stopped the token path from being judged on its own): the cut here is
	// decided in tokens, and KeptWire is reported only where the body round still computes it.
	// A truncated round's planning path IS its full path, and keepBudget is measured against it: the normal
	// round prices the demand against the window, the replay round prices it against the sub-path it holds.
	// The distinction is not arithmetic tidiness — the tail is a promise about raw history. Subtracting what
	// the round inherits (which is what this used to do) drove the demand to zero, and a zero demand let the
	// round keep nothing from its own path: the newest, still-unanswered user message went into the summary
	// and the session answered everything except the thing it was asked. That is the original defect wearing
	// a new coat — a summary with no question in it — and a percentage of the path cannot produce it, because
	// the path is never empty when there is something to compact.
	planner := tok
	if len(virt) < len(region) {
		holds := tok.Region(tok.Len())
		planner = tok.WithBudget(p.Budget(holds))
		s.logf("compaction (%s): the planning path is %d of %d entries, so keepBudget is measured against it: %d tokens of the %d this round holds (a sub-path is this round's full path)",
			trig, len(virt), len(region), planner.Budget(), holds)
	}
	// A pre-send trigger may not replace the entries whose weight justified it. The appended-since term says
	// "we still owe these a send"; a cut that swallows them answers "we will summarize them instead", and
	// that is how a question vanished before it was asked (normal/64k/cjk, 2026-11-22: T2 fired on 44,091
	// measured + 22,025 owed against a 65,536-token window, and the request that finally went out weighed 104
	// bytes — the model never read the message that caused the round). Fed through §2 ④ so Select stays pure
	// geometry: owing N unsent entries is exactly "keep at least N entries". Only on a full-path round, and
	// that is not a hedge: on a truncated (replay) round the owed entries sit ABOVE the planning path and are
	// carried whatever the cut decides, so demanding they be kept from the sub-path would over-constrain the
	// one round that has the least room to move. If the floor leaves nothing worth summarising, Select
	// refuses, and a pre-send refusal is simply "send it" — which is the design: 400, then replay.
	if trig == compact.TriggerInLoop && len(virt) == len(region) {
		if owed := s.unsentTailCount(); owed > 0 && p.MinKeptMessages < owed {
			p.MinKeptMessages = owed
			s.logf("compaction (%s): %d entries at the tip are still owed a send, so this round may not replace them (minKeptMessages raised to %d)",
				trig, owed, owed)
		}
	}
	plan, ok := compact.Select(virt, planner, p)
	// Detection only, not policy: a round whose region is nothing but earlier summaries re-folds its own
	// output — path length and body bytes both survive it, and the summary text barely changes. ds4-role ran
	// exactly that every round (540 entries, replaced=1, before=210732 after~208560) until phase 1 stopped
	// answering at minKeptUserTurns 0. It stays a log rather than a rule so the field can say how often it
	// happens, and at what cost, before anyone decides what it should refuse.
	if ok && plan != nil && plan.Cut > 0 && onlySummaries(virt[:plan.Cut]) {
		s.logf("compaction (%s): the region is %d entries and every one of them is an earlier summary — this round re-folds its own output, so nothing but the summary text will change",
			trig, plan.Cut)
	}
	// An empty cut answers for the VIRTUAL path, and the real path may continue above the tipping
	// point. Those entries were declared only "not there this round" (docs/compact-logic.md §5) — never
	// replaced: the next round's window is "[cmp1, kept…, …msgY]" (docs/design.md:227), so they have to
	// survive into it. "Keep nothing" is therefore truly empty only when the round planned against the
	// whole path; otherwise the boundary is the first entry beyond the virtual path, and §6's "absent ⇔
	// empty kept" is not a licence to delete what this round never read.
	//
	// That first unread row may be a tool result whose call is the entry this round tipped over, and a
	// kept tail may not open on an orphan (rule ①), so it steps forward to the next legal start: the
	// odd result is replaced rather than carried — its call was read by the summariser, and pulling the
	// huge entry that just tipped the window back into the tail would undo the round's whole point.
	carried := false
	if plan != nil && plan.Empty && len(virt) < len(region) {
		i := len(virt)
		for i < len(region) && !compact.LegalBoundary(region[i]) {
			i++
		}
		if i < len(region) {
			bid := region[i].ID
			plan.BoundaryID = &bid
			plan.Empty = false
			plan.Replaced = i // what the commit actually replaces, which may be more than this round read
			// Priced in the real path's currency: `tok` is this round's VIEW ruler, and everything from
			// here on sits above the virtual path it covers, so it would answer 0 for all of it.
			kept, keptWire := 0, 0
			if sizes != nil {
				for _, e := range region[i:] {
					kept += sizes.Tokens(e.ID)
					if sz, ok := sizes.Get(e.ID); ok {
						keptWire += sz.Wire
					}
				}
			}
			plan.KeptTokens, plan.KeptWire = kept, keptWire
			carried = true
			s.logf("compaction (%s): empty cut carried %d of %d entries above the virtual path (boundary %s, ~%d tokens kept, this round read %d)",
				trig, len(region)-i, len(region), bid, plan.KeptTokens, len(virt))
		}
	}
	if plan != nil {
		res.Replaced = plan.Replaced
		res.Summarized = plan.SummarizeTokens
		res.Kept = plan.KeptTokens
		res.KeptWire = plan.KeptWire
		res.WireBudget = plan.WireBudget
		res.Split = plan.Split
		res.Empty = plan.Empty
		if plan.BoundaryID != nil {
			res.Boundary = *plan.BoundaryID
		}
	}
	if !ok {
		res.Skipped = string(plan.Reason)
		if plan.Detail != "" {
			// The reason names the rule; the detail names the geometry, and it is the part anyone acting on
			// this line needs (which knob, and for how little room it leaves).
			s.logf("compaction (%s): skipped: %s — %s", trig, plan.Reason, plan.Detail)
		} else {
			s.logf("compaction (%s): skipped: %s", trig, plan.Reason)
		}
		return res, false
	}
	res.SummaryCap = p.SummaryCap(nctx)
	// keepBudget is a demand and the cut rounds outward to the first entry that reaches it, so a tail a
	// little over budget is the normal answer and needs no explanation. Two cases do: a message floor
	// asking for more than the tokens demanded (a number a reader cannot derive from keepBudget at all),
	// and a tail overshooting by more than the demand itself — which says one entry is bigger than the
	// whole budget, the shape that makes compaction impossible one message further out.
	switch {
	case p.MinKeptMessages > 0 && plan.KeptTokens > plan.Budget:
		s.logf("compaction (%s): kept tail %d tokens against a %d-token demand: minKeptMessages %d asked for more",
			trig, plan.KeptTokens, plan.Budget, p.MinKeptMessages)
	case plan.KeptTokens > plan.Budget*2 && !carried:
		s.logf("compaction (%s): kept tail %d tokens against a %d-token demand: a single entry is heavier than keepBudget, so the floor overshoots",
			trig, plan.KeptTokens, plan.Budget)
	}
	if plan.WireBudget > 0 && plan.KeptWire > plan.WireBudget {
		// The same honesty in the other currency: a byte cap can be overruled by the floors too, and a
		// reader who then compares the tail with the byte number in the log line above finds no
		// configuration that explains it.
		s.logf("compaction (%s): kept tail %s over its %s byte cap (minKeptMessages %d wins over the cap)",
			trig, humanBytes(plan.KeptWire), humanBytes(plan.WireBudget), p.MinKeptMessages)
	}

	// The summary request is cut from the last payload actually sent (§5.2), because that is the byte
	// sequence the provider's KV cache holds: a first call that starts anywhere else is a new
	// conversation, and "new conversation" at 180k tokens is eight minutes of GPU. After a restart
	// nothing was sent by this process, so the payload assembled now is the only honest prefix, and
	// the log says so.
	sentMsgs, sentIDs, _ := s.lastSentPayload()
	refs := summaryPayload(sentMsgs, sentIDs, built.All(), asm.EntryIDs(built), tools, len(built.Entries))
	if !refs.warm {
		// Two different reasons, one honest sentence: nothing was sent by this process (a restart), or
		// something was and the path has moved since (a time travel, a deleted entry). Either way the
		// provider has nothing to reuse and the summary is worth what a full prefill costs.
		s.logf("compaction (%s): the payload this process sent is not a prefix of the path, so the summary is cut from the one assembled now: expect a full prefill", trig)
	}

	summaryModel := cfg.LLM.Model
	tries := p.MaxAttempts
	if tries < 1 {
		tries = 1
	}
	extra := strings.TrimSpace(instruction)
	// This round's bill starts here: every call record appends from this line to the commit belongs
	// to the entry this round commits — a gate retry's extra attempts included, because those calls
	// were this entry's money spent — while res keeps the same calls as the run's running total for
	// the report. Round 2 must not be billed for round 1's requests, and the entry written in round
	// 2 must not claim them either.
	start := len(res.SummaryUsage)

	for {
		var (
			text string
			size int
			err  error
		)
		// roundText/roundSize are the attempts of THIS round and only this round. res is the
		// run's carry-over across the replay — and its SummaryText/SummaryTokens still hold the
		// PREVIOUS round's committed summary when this round's every attempt fails. The oversized
		// gate reads res, so without this the gate would offer — and an Accept would commit —
		// a stale summary at a boundary that never produced it (live-fire 2026-11-12: round 3's
		// three failed attempts opened the gate quoting round 2's 3405 tokens).
		var (
			roundText string
			roundSize int
		)
		// One line per call the summariser actually made, into the result that carries every
		// outcome — committed, gated or skipped — because a summariser call costs what it costs
		// whether or not its text was kept.
		record := func(a ir.SummaryAttempt) { res.SummaryUsage = append(res.SummaryUsage, a) }
		for attempt := 1; attempt <= tries; attempt++ {
			res.Attempts = attempt
			text, size, err = s.summarize(ctx, cfg, p, plan, virt, vsizes, refs, extra, attempt, round, record)
			if err != nil {
				s.logf("compaction (%s): attempt %d failed: %v", trig, attempt, err)
				if errors.Is(err, errBodyCeiling) {
					// Measured, not guessed: the request does not fit and there is nothing left to cut, so a
					// second attempt would upload the same bytes for the same refusal. The round ends here
					// with the two numbers in its skip reason.
					break
				}
				extra = ""
				continue
			}
			res.SummaryTokens = size
			res.SummaryText = text
			roundText, roundSize = text, size
			if p.Accepts(nctx, size) {
				return s.commitRound(ctx, cfg, p, plan, text, size, summaryModel, res, res.SummaryUsage[start:], level, round)
			}
			// The percentage printed beside the cap is the config's own summaryCap — the number
			// that sized this very request and now grades its answer; there is no second number
			// left to misprint.
			s.logf("compaction (%s): attempt %d produced %d tokens, cap is %d (summaryCap %d%% of n_ctx)",
				trig, attempt, size, res.SummaryCap, p.SummaryCapPct)
			extra = fmt.Sprintf("your previous attempt was %d tokens and the cap is %d: compress further, drop detail instead of structure",
				size, res.SummaryCap)
		}
		// the attempt of a later replay round must not be measured against an earlier
		// round's kept summary, which res still carries when this round produced nothing
		if roundText == "" {
			// Every attempt failed on the provider: fail open, keep everything (§1.1). Mid-replay the
			// earlier rounds keep — res still reports the entry they committed.
			res.Skipped = "summary generation failed"
			if err != nil {
				res.Skipped += ": " + err.Error()
			}
			return res, false
		}
		// Oversized after maxAttempts: the three-option gate (§3.4). The compaction lock is
		// still held while waiting, so nothing else can write during the wait.
		s.logf("compaction (%s): oversized after %d attempt(s): the summary is %d tokens and the cap is %d",
			trig, p.MaxAttempts, roundSize, res.SummaryCap)
		decision := s.askGate(ctx, &res)
		switch decision {
		case GateAccept:
			res.Gate = string(GateAccept)
			return s.commitRound(ctx, cfg, p, plan, roundText, roundSize, summaryModel, res, res.SummaryUsage[start:], level, round)
		case GateRetry:
			tries = p.MaxAttempts
			if tries < 1 {
				tries = 1
			}
			extra = fmt.Sprintf("the earlier attempts were %d tokens and the cap is %d: this must fit", roundSize, res.SummaryCap)
			continue
		default: // skip / aborted: history is left exactly as it was (§3.4) — the whole replay ends,
			// committed rounds included; a person said stop, not "stop after the next entry fits"
			res.Gate = string(GateSkip)
			res.Skipped = "user chose to keep the full history"
			return res, false
		}
	}
}

// ─── what a summary is cut from ─────────────────────────────────
//
// A summary is not asked about the conversation in the abstract; it is asked about a particular
// sequence of bytes, and the cheaper candidate is always the one already sitting in the provider's KV
// cache. Which one that is a fact about what this process has sent, so it is worked out once, here,
// and the answer is carried to the round's request.
type payloadRefs struct {
	// msgs is the payload a summary is cut from: the messages that went on the wire, or the ones
	// assembled now when nothing matches them.
	msgs []asm.Message
	// ids[i] is the entry behind msgs[i]; empty when the payload was recorded before ids were kept.
	ids []string
	// off is the number of messages before the first entry: 1 with a system prompt, 0 without. The
	// assembler builds the two lists in step (§2.1), so a region index is a message index plus this.
	off int
	// tools is the tool array of that same request. A chat template renders the definitions before the
	// messages, so a summary asked without them can reuse nothing — and is asked about a conversation
	// in which the assistant had no tools either.
	tools []llm.Tool
	// warm says the payload was sent by this process, so a prefix of it is a prefix of what the
	// provider has cached. When it is false the summary still runs — a summary is worth eight minutes
	// of prefill — but the log says what it costs, and nothing here may claim a cache it does not have.
	warm bool
}

// summaryPayload decides what a summary is cut from, and what may then be claimed about the cache.
// Those are two decisions and they used to be one, which is how the second one came to contradict the
// first: the bytes come from the payload assembled now, because that is the payload that describes
// every entry of the path, while the sent payload is only ever a prefix of it and a part reaching past
// that prefix still has to be summarised. The claim follows the prefix rule, because that is what a KV
// cache is: the bytes the provider already holds are worth their bytes only while they are still the
// front of the path. One entry differing — a time travel, a deleted message, an assembler setting
// flipped mid-run, a restart — and there is nothing to reuse, so the log stops saying otherwise.
func summaryPayload(sent []asm.Message, sentIDs []string,
	cur []asm.Message, curIDs []string, curTools []llm.Tool, entries int) payloadRefs {
	// Where the entries begin in the payload is a fact about that payload's own shape, told by the
	// marker EntryIDs leaves on the one message that is not an entry — not a subtraction against an
	// entry count that may have come from a different payload.
	off := asm.HeadLen(curIDs)
	if len(cur) != off+entries {
		// ids does not describe msgs, so no boundary through it can be trusted. Everything still gets
		// summarised — the parts fall back to a flat transcript and say so in the log — because a
		// summary that is merely slow beats a compaction that refuses to run.
		return payloadRefs{tools: curTools}
	}
	// Warmth is a claim about bytes, so it is checked as bytes and not as ids. The ids say the two
	// payloads describe the same conversation in the same order; the comparison says the front they
	// share really is the same request. The second half is not decoration: an edited entry keeps its
	// id, so ids alone will call an edited message a prefix, and a stale prefix is not a slow summary —
	// it is a summary of a conversation that no longer exists, billed to a cache that was never filled.
	//
	// An id list of nothing but empty strings says the payload came from a caller that never named its
	// entries, which is a payload no claim can be checked against: no ids means no claim.
	warm := len(sent) > 0 && named(sentIDs) && samePrefix(sentIDs, curIDs) && sameBytes(sent, cur)
	return payloadRefs{msgs: cur, ids: curIDs, off: off, tools: curTools, warm: warm}
}

// sameBytes reports whether sent is still the front of cur, message for message. Deep equality is the
// point: one assembler builds both, so anything but an equal prefix means the bytes the provider
// cached are not the bytes about to be sent.
func sameBytes(sent, cur []asm.Message) bool {
	if len(sent) > len(cur) {
		return false
	}
	for i := range sent {
		if !reflect.DeepEqual(sent[i], cur[i]) {
			return false
		}
	}
	return true
}

// samePrefix reports whether a is the front of b. A payload longer than the path is never a prefix of
// it: the path got shorter (a time travel, a rollback), which is exactly when the tail of the cache
// has been thrown away.
func samePrefix(a, b []string) bool {
	if len(a) > len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// named reports whether every message of a payload is identified, which is the precondition of trusting
// samePrefix at all — a list of empty strings is a prefix of anything, and "anything" is precisely the
// answer that must not be yes.
func named(ids []string) bool {
	if len(ids) == 0 {
		return false
	}
	for _, id := range ids {
		if id == "" {
			return false
		}
	}
	return true
}

// through is a round's prefix: the payload from its first message through the end of entry hi-1 —
// the planning path up to the cut, in the bytes the provider already holds wherever they are warm.
// It is the conversation the summary is asked about and the cache boundary in the same slice: what
// follows it on the path is, for this round, not there yet.
func (r payloadRefs) through(hi int) ([]asm.Message, bool) {
	if r.msgs == nil || hi <= 0 || r.off+hi > len(r.msgs) {
		return nil, false
	}
	return r.msgs[:r.off+hi], true
}

// ─── the request every LLM call of a session is cut from ───────────────────
//
// A KV cache is keyed on bytes, and thinking is a byte-level change to the prompt: a server that is
// told to reason renders a different template around the same messages. So the summariser of a session
// that reasons must reason at the same level as the turn it is summarising, and no two calls of one
// conversation may differ in these fields by accident — which cannot be guaranteed from call sites
// that each build their own request, so there is one source and everything is cut from it.

// or0 reads a number that keeps its absence apart from its zero. An unset output cap and an explicit 0 are
// the same request on the wire - neither sends `max_tokens` - so they meet here instead of at every caller.
func or0(p *int) int {
	if p == nil {
		return 0
	}
	return *p
}

// requestIdentity is the part of an llm.Request that must not vary between calls of one session: the
// model, the sampling, and above all the thinking switch and its level — here that is
// `reasoning_effort` plus whatever thinking knob the endpoint takes through `extra`.
func requestIdentity(cfg Config) llm.Request {
	return llm.Request{
		Model:           cfg.LLM.Model,
		Temperature:     cfg.Temperature,
		MaxTokens:       or0(cfg.MaxTokens),
		ReasoningEffort: cfg.ReasoningEffort,
		Extra:           cfg.Extra,
	}
}

// summaryRequest is one summary call on top of that identity: the same thinking level as the turn the
// summary is about, and the same tools.
//
// Two fields are overridden on purpose — the summariser's own budget, and §3.5's request that a
// summariser be more deterministic than the conversation it reads — and both are sampling parameters
// applied after the prompt, so neither forks the prefix the way thinking does. Before this function
// existed the two call sites drifted by exactly one field that is not sampling: the loop sent
// `reasoning_effort` and the summary did not, so a chain of summaries over a 184k-token conversation
// reused 0 tokens of it. That is the price of a setting nobody chose.
func summaryRequest(cfg Config, call compact.SummaryCall) llm.Request {
	req := requestIdentity(cfg)
	temp := call.Temperature
	req.Messages = call.Messages
	req.Tools = call.Tools
	req.Temperature = &temp
	req.MaxTokens = call.MaxTokens
	return req
}

// summarize performs one summary attempt of the replay round with the complete (non-streaming)
// call of §3.5. The request is the round's own path (§3.1's scope): by default every byte this round
// is looking at — [head?][cmp0?][…the whole way…] — with the instruction appended, which is the request
// the conversation itself would have been making at this moment plus one question. The summary is
// therefore written with the surviving tail in front of the summariser, and the tail then goes out
// verbatim beside it: the two describe the same stretch on purpose. Where those bytes cannot carry the
// question the same stretch goes as a flat transcript instead, which is lossy but honest. record sees
// every summariser call this attempt made — kept, refused or broken — because the money was spent per
// call, not per kept text.
func (s *Session) summarize(ctx context.Context, cfg Config, p compact.Params, plan *compact.Plan,
	virt []*ir.Entry, vsizes *asm.Sizes, refs payloadRefs, extra string, attempt int, round int, record func(ir.SummaryAttempt)) (string, int, error) {

	nctx := s.nctxLocked()
	// The ruler this round measures the path with, from the same table the caller handed over: the two
	// gates below compare a request against a line, and both halves of that comparison now come from one
	// place instead of re-adding the head inline next to a locally held window.
	tok := compact.TokenRuler(vsizes, virt, nctx, s.Config().Compact)

	// How far the round is asked. The narrow rule (the cut alone) stays spellable through
	// summaryScope:"region"; it is the one that lost the thread, because a summariser that never sees the
	// part of the conversation still standing writes down what was dropped instead of where the work is.
	// Nothing else follows this: the boundary still decides what the compaction replaces (§7.1).
	scope := len(virt)
	if !p.ReadsWholePath() {
		scope = plan.Cut
	}
	instrTok := compact.TextTokens(p.SummaryInstruction(plan.Split)) + compact.TextTokens(extra)

	// A size refusal outlives the call that collected it. summarize is entered once per attempt and once per
	// trigger, and scope restarts at the whole planning path each time, which is how the same 28,380-token
	// ask went out six times in one cell and collected the same answer every time. So the window's refusal
	// is honoured here the way bodyCeiling honours a refused body: the question starts under what was
	// already refused, and the comparison is made on this ruler (see noteAskRefused for why the server's own
	// number is the wrong half of that test).
	if ceiling := s.askCeiling(nctx); ceiling > 0 && tok.Region(scope) >= ceiling {
		for k := scope - 1; k >= 1; k-- {
			if !compact.LegalBoundary(virt[k]) {
				continue
			}
			if tok.Region(k) < ceiling {
				s.logf("compaction: this window already refused an ask of %d tokens on this ruler, so the question starts at %d entries instead of %d",
					ceiling, k, scope)
				scope = k
				break
			}
		}
	}

	// The byte wall, cut here rather than discovered later (maxbytes.go). The summary request reads the
	// whole path, which makes it about as big as the conversation it is being asked to shrink: on a
	// session that has just been refused for size, the rescue request is refused too, and a session
	// cannot be saved by anything it is able to send. So the question is cut to fit before it goes out.
	//
	// It is cut from the near end, not the far one: `asked` is a prefix of the path, and a prefix is what
	// the whole cache-affinity design rests on — drop the oldest and every byte after it moves, which
	// re-prefills the conversation to save an upload. Dropping the newest costs less than it sounds:
	// those entries are the kept tail, and they survive the compaction verbatim, so the only thing the
	// summariser loses is a second copy of something still standing next to the summary.
	ceil := s.bodyCeiling()
	// maxAskCuts bounds how many times the question is narrowed after refusals. The arithmetic above is
	// meant to land in one cut; a fourth refusal is not a rounding error, it means the window cannot hold
	// this round's region at all — and every cut is an upload, cheap in generated tokens but not free.
	const maxAskCuts = 4
	askCuts := 0
	var req llm.Request
	for cuts := 0; ; cuts++ {
		asked := virt[:scope]
		// The round's conversation is the planning path's own bytes, as far as the scope reaches.
		prefix, sliced := refs.through(scope)
		call := p.BuildRequest(nctx, prefix, refs.tools, plan.Split, extra)
		if p.SummaryMode != compact.ModePrefixStable || !sliced || tok.Total()+instrTok > tok.Limit() {
			// Three roads to the flat transcript, all of them "these bytes cannot carry this question".
			// Shape B (mode "transcript") asks with no cache affinity, so the region itself is the payload
			// (spec §3.1). A payload whose ids did not describe its messages has nothing that may be
			// sliced at any boundary. And a planning path that still overfits the window when read as bytes —
			// under the default scope this is the request itself, and under the narrow one it is the widest
			// the request could be — can only be asked about flattened. Left alone, the last two are a
			// request of two messages — a system prompt and "compress the conversation above" — over a
			// conversation the model was never given, and the answer would pass acceptance and replace the
			// path with a fiction. The transcript is lossy (structuredContent is not in it); a summary of
			// nothing is not lossy, it is wrong.
			call = p.BuildRequest(nctx, nil, refs.tools, plan.Split, extra)
			src := asked
			if sliced && tok.Total()+instrTok > tok.Limit() {
				// Every entry bigger than what one request could read is clipped to its beginning and end; a
				// path that overfits without any single oversized entry can only hope the flattening itself
				// saved enough — the structuredContent a transcript drops is all it has to give.
				free := (nctx - instrTok) / 2
				var clipped int
				src, clipped = compact.ClipOversized(asked, free)
				s.logf("compaction: this round's path read as bytes would be ~%d tokens against a %d-token window; %d entries go as a flat transcript (%d oversized messages read only at their beginning and end)",
					tok.Total()+instrTok, nctx, len(src), clipped)
			} else if !sliced {
				s.logf("compaction: the payload could not be sliced, so %d entries go to the summariser as a flat transcript", len(src))
			}
			call.Messages = append(call.Messages, asm.Message{
				Role:    "user",
				Content: "Conversation to compress:\n\n" + compact.Transcript(src),
			})
		}
		req = summaryRequest(cfg, call)
		// The summary's prefix arrives as references — what this process remembers
		// sending — and owes the same expansion the main send does: byte-identical
		// pixels, or a refusal that says which blob is gone.
		wireMsgs, err := asm.ExpandMessages(req.Messages, logBlobs{log: s.log})
		if err != nil {
			record(ir.SummaryAttempt{Attempt: attempt, Failed: err.Error()})
			return "", 0, err
		}
		req.Messages = wireMsgs

		if ceil > 0 {
			// The byte wall, expressed as "cut and rebuild" rather than break, so that the send below can
			// re-enter this loop when the provider refuses the ask for its size.
			n := s.bodyBytesOf(req)
			switch {
			case n == 0:
				// this provider cannot size a request, so the wall cannot be checked before sending
			case n <= ceil:
				if cuts > 0 {
					s.logf("compaction: the summary request fits after cutting: %s against a %s limit, reading %d of %d entries",
						humanBytes(n), humanBytes(ceil), scope, len(virt))
				}
			case scope <= plan.Cut:
				// The floor is the cut: a summariser may read less of the path than the round replaces, but
				// then it is writing down a region it was never shown. Below that line the honest answer is
				// not to ask at all, and not to ask twice — the size is measured, so re-sending is re-uploading
				// bytes this server has already refused.
				msg := fmt.Sprintf("the narrowest summary this round can ask is %s and this endpoint takes %s: raise llm.maxRequestBodyBytes, or shrink what the round keeps (keepBudget, minKeptMessages)",
					humanBytes(n), humanBytes(ceil))
				s.logf("compaction: %s (reading %d entries, which is the floor the round cannot go below)", msg, scope)
				record(ir.SummaryAttempt{Attempt: attempt, Failed: "not sent: " + msg})
				return "", 0, fmt.Errorf("%w: %s", errBodyCeiling, msg)
			default:
				// What the request holds besides the entries (the skeleton, the instruction, and whatever the
				// estimate leaves out) is measured at this scope and treated as fixed while the search picks how
				// many entries survive: it is a few percent of a request this size, and deriving it exactly for
				// every candidate would mean building the request again for each one.
				fixed := n - vsizes.WirePrefix(scope)
				want := fitScope(vsizes, plan.Cut, scope-1, ceil-fixed)
				stay := "stay"
				if scope-want == 1 {
					stay = "stays"
				}
				s.logf("compaction: the summary request is %s against a %s limit, so the round is asked about %d of %d entries (%d of the kept tail %s out of the question)",
					humanBytes(n), humanBytes(ceil), want, len(virt), scope-want, stay)
				scope = want
				continue
			}
		}

		s.emit(Event{Type: EvtCompact, Data: map[string]any{"stage": "summarizing", "attempt": attempt, "round": round}})
		started := time.Now()
		sres, serr := s.provider.Complete(ctx, req)
		att := ir.SummaryAttempt{Attempt: attempt, Ms: time.Since(started).Milliseconds()}
		if serr != nil && isContextOverflow(serr.Error()) {
			// A size refusal is not a failed attempt: it is a measurement of the one number the table did
			// not have — what this ask really costs — and the window it must fit is already in hand, because
			// a replay round runs on the number the provider reported. So cut the ask and re-ask it: from the
			// near end, since `asked` is a prefix and the cache affinity rests on the prefix, and down to a
			// legal boundary, since an ask that ends on an unanswered tool call is a worse question than a
			// shorter one.
			//
			// The table decides how far to cut; the refusal decides that cutting is mandatory. That order is
			// the whole point on a session whose server bills hungrier than runes/4 (a Chinese conversation is
			// the everyday case, not a stress case): the table will insist this scope already fits, and sending
			// it again unchanged would be re-uploading a refusal we already own.
			refused, refWindow := sizeRefusal(serr.Error())
			if refWindow > 0 && refWindow < nctx {
				nctx = refWindow // the number the request was measured against outranks the one we remembered
			}
			budget := nctx - instrTok
			// How much the near end has to give up, translated into OUR table's units — which is the honest
			// translation and not a calibration: the refusal says the same ask really cost `refused` while that
			// ask reads `table` to us, and the ratio between the two is exactly the error this cut has to
			// survive. Nothing is assumed about the tokenizer or persisted as a rate; both numbers belong to
			// this request and this server. With no numbers in the error, over stays the raw difference and the
			// walk below still guarantees a strictly smaller ask.
			table, over := tok.Region(scope), 0
			if refused > 0 {
				// Remembered on this ruler, for this window: the next call into summarize starts under it
				// instead of discovering the same wall with the same upload. Path weight only, with the
				// instruction deliberately left out of both sides: the instruction changes between attempts, and
				// when it was part of the fingerprint two refusals 16 tokens apart let the same seven entries
				// upload twice (replay/256k/dense, 2026-11-24). A few hundred constant tokens must not decide
				// whether this is the payload we already had refused.
				s.noteAskRefused(nctx, table)
			}
			if refused > budget {
				over = refused - budget
				if table > 0 && refused > table {
					over = over * table / refused
				}
			}
			next, fallback := -1, -1
			// The walk stops at 1, not at plan.Cut, and that is deliberate: the byte wall above treats the cut
			// as a floor, and on a full-path round that is right. But a TRUNCATED round with an empty cut — the
			// shape the ~= aim produces, where the inherited entries alone already satisfy keepBudget — has its
			// cut at the far end of the ask, so a floor there blocks every cut and the session asks the same
			// refused question once per attempt forever (fifteen times in the field). Going below the cut costs
			// less than it sounds here: the newest entries of such a round are carried above the virtual path
			// verbatim, so what leaves the question is middle history, not the thread being answered.
			// The search runs from the near end inward, so a k at or above the cut still wins whenever one fits:
			// the cut stays the preference, and only becomes breakable when nothing above it can be asked.
			for k := scope - 1; k >= 1; k-- {
				if !compact.LegalBoundary(virt[k]) {
					continue
				}
				if fallback < 0 {
					fallback = k // the deepest legal step, whatever the arithmetic says
				}
				if tok.Region(k) <= budget && table-tok.Region(k) >= over {
					next = k
					break
				}
			}
			if next < 0 {
				next = fallback
			}
			if next < 0 || next >= scope || askCuts >= maxAskCuts {
				// Only the region itself is left to ask about, and that was just refused too. The compaction
				// stops here with both numbers, rather than asking a fourth, fifteenth, hundred-and-sixty-fifth
				// time — which is what a session did before this branch existed, on bytes it had already paid.
				msg := fmt.Sprintf("the summary request does not fit the %d-token context even at its narrowest: this round must write down %d entries (~%d tokens) and the provider refused them",
					nctx, scope, tok.Region(scope))
				s.logf("compaction: %s", msg)
				att.Failed = "not sent: " + msg
				record(att)
				return "", 0, errors.New(msg)
			}
			s.logf("compaction: the summary request was refused as too large (~%d tokens against a %d-token window), so it is asked about %d of %d entries instead of %d (a size refusal does not burn an attempt: that budget is for a summary worth rewriting)",
				refused, nctx, next, len(virt), scope)
			askCuts++
			scope = next
			continue
		}
		if serr != nil {
			// Nil-safe for the same reason as the chain: a failed call has a Result only if the
			// provider read one before it died.
			if sres != nil && sres.Usage != nil {
				att.Usage = sres.Usage
			}
			att.Failed = serr.Error()
			record(att)
			return "", 0, serr
		}
		att.Usage = sres.Usage
		text := strings.TrimSpace(sres.Content)
		if text == "" {
			reason, tokens := "unknown", "n/a"
			if sres.FinishReason != "" {
				reason = sres.FinishReason
			}
			if sres.Usage != nil {
				tokens = fmt.Sprint(sres.Usage.CompletionTokens)
			}
			att.Failed = fmt.Sprintf("empty summary (finish_reason %s, %s completion tokens, %d characters of reasoning)",
				reason, tokens, len(sres.Reasoning))
			record(att)
			return "", 0, errors.New(att.Failed)
		}
		record(att)
		reported, reasoned := 0, len(sres.Reasoning)
		if sres.Usage != nil {
			reported = sres.Usage.CompletionTokens
		}
		return text, compact.SummarySize(reported, reasoned, text), nil
	}
}

// commitRound commits one replay round and decides whether another one follows.
//
// The entry carries only the summariser calls this round made — res has been accumulating every
// round's since the run began, and writing that running list onto the second entry would bill
// round 1's requests a second time (the total of a catch-up must stay the sum of its entries, not
// grow into a triangle). The next round exists when the post-commit estimate is still over the line
// that started the replay; an estimate of 0 means the post-commit rebuild failed, and a round with
// no number to plan against stops rather than spins in the dark.
func (s *Session) commitRound(ctx context.Context, cfg Config, p compact.Params, plan *compact.Plan,
	text string, size int, model string, res CompactResult, roundAtts []ir.SummaryAttempt, level int, round int) (CompactResult, bool) {
	res = s.commitCompaction(ctx, cfg, p, plan, text, size, model, res, roundAtts)
	res.Rounds = round
	if !res.Committed || res.After == 0 || res.After <= level {
		return res, false
	}
	if round >= maxReplayRounds {
		s.logf("compaction (%s): replay stopped at the round cap with the context still ~%d tokens against the %d-token line — something is wrong with the sizing, not with the conversation",
			res.Trigger, res.After, level)
		return res, false
	}
	return res, true
}

// commitCompaction writes the entry and advances the path tip in one storage write (§3.8).
//
// roundAtts is the bill of the round that is committing: every summariser call it made, and only
// its own — the run's running total lives in res for the report, while the entry tells exactly what
// this compaction cost (§2.4's honest accounting: a compaction entry cost what its own calls cost).
//
// It checks the context first because a summary is one entry written at the end or nothing at all, and the
// gap between the last token and this line is a moment somebody could have spent stopping it: a boundary
// arriving after a stop is a change to a path whose owner just said stop, and the text in hand is worth
// nothing to a session that stopped asking. This is what makes "nothing is written until it finishes" true
// even for a stop that lands on the final turn of the summary - which is the promise the composer's square
// and the summary row of the API both make.
func (s *Session) commitCompaction(ctx context.Context, cfg Config, p compact.Params, plan *compact.Plan, text string, size int, model string, res CompactResult, roundAtts []ir.SummaryAttempt) CompactResult {
	if err := ctx.Err(); err != nil {
		res.Skipped = "nothing was written: the summary was ended before it could be committed"
		return res
	}
	meta := compact.MetaOf(p, plan, model, res.Before, size)
	meta.Summary = roundAtts
	content := p.Prefix(text)
	entry, err := s.appendEntry(&ir.Entry{
		Kind:    ir.KindCompaction,
		Role:    "user",
		Content: content,
		// The entry's own usage is the total of the summariser calls that wrote it, refused
		// retries included: those requests are exactly what this entry cost, and the cost bill
		// can then count a compaction like any other request without learning about meta. Under
		// replay this holds per entry — summing a catch-up's entries is its true total, never a
		// re-count of an earlier round.
		Usage:      summaryTotal(roundAtts),
		Compaction: &meta,
		Model:      model,
		Label:      fmt.Sprintf("compaction (%s)", res.Trigger),
	})
	if err != nil {
		res.Skipped = "commit failed: " + err.Error()
		s.logf("compaction commit failed: %v", err)
		return res
	}
	// Rebuild the in-memory session array with the assembler (§3.8 step 4). The loop re-reads
	// storage before every send, and new entries hang off the tip, which is now the
	// compaction entry — so the workflow attach point moved with it (§3.8 step 3).
	// The usage cached from the last completed turn priced the payload we just replaced, so it is
	// no longer a measurement of anything (spec 1.5). Drop it rather than substitute a number:
	// usedNow() then reports "unavailable", guardFit uses the built payload size (the only honest
	// answer for an unsent request), and the next completed turn restores the real value.
	s.mu.Lock()
	s.ctxUsed, s.ctxKnown = 0, false
	s.mu.Unlock()
	built, sizes, _, err := s.build()
	if err != nil {
		// The summary is committed either way; "after" is a number the report would like, not a
		// decision, and a dashboard that sees 0 beside a committed compaction reads the log line.
		s.logf("compaction: post-commit size: %v", err)
	} else {
		// Priced by the ruler so the unit of this number is named where it is produced: commitRound
		// compares it against the trigger line, and P2 asks the same question in bytes.
		res.After = compact.TokenRuler(sizes, built.Entries, s.nctxLocked(), s.Config().Compact).Total()
	}
	res.Committed = true
	res.EntryID = entry.ID
	res.SummaryCap = p.SummaryCap(s.nctxLocked())
	res.Replaced = plan.Replaced
	if res.SummaryText == "" {
		res.SummaryText = text
	}
	s.logf("compaction committed: entry=%s before=%d after~%d summary=%d/%d replaced=%d split=%v empty=%v",
		entry.ID, res.Before, res.After, res.SummaryTokens, res.SummaryCap, plan.Replaced, plan.Split, plan.Empty)
	s.emitState()
	return res
}

// summaryTotal adds the usage every recorded summariser call reported into one number for
// the committed entry. nil when no call reported anything: an unknown total is said as
// unknown, never as zero — zero would bill a compaction as free.
func summaryTotal(atts []ir.SummaryAttempt) *ir.Usage {
	var t ir.Usage
	seen := false
	for _, a := range atts {
		if a.Usage == nil {
			continue
		}
		seen = true
		t.PromptTokens += a.Usage.PromptTokens
		t.CacheTokens += a.Usage.CacheTokens
		t.CompletionTokens += a.Usage.CompletionTokens
		t.HasPrompt = t.HasPrompt || a.Usage.HasPrompt
		t.HasCompletion = t.HasCompletion || a.Usage.HasCompletion
	}
	if !seen {
		return nil
	}
	return &t
}

// askGate shows the three-option card and waits (§3.4). Aborting the wait counts as skip: so does the
// timeout, and so does the context this summary is running on dying (Stop ends a manual one, an interrupt
// ends an automatic one) - a card nobody can answer any more is a decision nobody is waiting for.
func (s *Session) askGate(ctx context.Context, res *CompactResult) GateAnswer {
	id := fmt.Sprintf("gate-%d", time.Now().UnixNano())
	ch := make(chan gateDecision, 1)
	s.mu.Lock()
	s.gate = ch
	s.gateID = id
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		s.gate = nil
		s.gateID = ""
		s.mu.Unlock()
	}()

	preview := res.SummaryText
	if len(preview) > 600 {
		preview = preview[:600] + "…"
	}
	s.emit(Event{Type: EvtRequest, Gate: &GateAsk{
		ID: id, SummarySize: res.SummaryTokens, SummaryCap: res.SummaryCap,
		Attempts: res.Attempts, Preview: preview,
	}})
	s.logf("compaction needs a decision: summary %d tokens, cap %d, %d attempts", res.SummaryTokens, res.SummaryCap, res.Attempts)

	decision := GateSkip
	why := ""
	select {
	case d := <-ch:
		decision = d.answer
	case <-ctx.Done():
		// Not a person's skip: the summary's own context died (Stop, an interrupt, or the
		// gate opening over an already-cancelled run). Say so — "gate decision: skip" after
		// a stop reads like someone clicked the button (live-fire 2026-11-12).
		decision, why = GateSkip, " (nothing waited: the summary was ended)"
	case <-time.After(30 * time.Minute):
		decision, why = GateSkip, " (nobody answered within 30 minutes)"
	}
	s.emit(Event{Type: EvtRequestDone, Info: id})
	s.logf("gate decision: %s%s", decision, why)
	return decision
}

// AnswerGate delivers the user's answer to the oversized-summary gate.
func (s *Session) AnswerGate(id string, answer GateAnswer) error {
	s.mu.Lock()
	ch, gateID := s.gate, s.gateID
	s.mu.Unlock()
	if ch == nil || (id != "" && gateID != "" && id != gateID) {
		return fmt.Errorf("agent: no pending gate request (asked %q, waiting for %q)", id, gateID)
	}
	switch answer {
	case GateAccept, GateRetry, GateSkip:
	default:
		return fmt.Errorf("agent: unknown gate answer %q (accept|retry|skip)", answer)
	}
	ch <- gateDecision{answer: answer}
	return nil
}

// isGenerating reports whether an LLM stream is open right now (spec §1.1 forbids compaction
// while a generation is in flight; between turns is fine).
func (s *Session) isGenerating() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.generating
}

func (s *Session) setGenerating(v bool) {
	s.mu.Lock()
	s.generating = v
	s.mu.Unlock()
}

// onlySummaries reports whether every entry handed over here is a compaction summary: the shape that makes
// a compaction pointless, because what it replaces is the last round's output rather than conversation. Used
// for a log line, not for a rule — see compactOnce.
func onlySummaries(entries []*ir.Entry) bool {
	if len(entries) == 0 {
		return false
	}
	for _, e := range entries {
		if !e.IsCompaction() {
			return false
		}
	}
	return true
}
