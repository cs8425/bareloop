package compact

import (
	"fmt"

	"bareloop/internal/asm"
	"bareloop/internal/ir"
)

// A ruler asks one question about a path in one unit: how heavy is this stretch, and where is the
// line it must stay under.
//
// It exists because the same judgement — walk the path until a sum crosses a line — is written twice
// in this package with two units, and each copy hand-rolls the direction it needs: the token side
// reads asm.Sizes.Suffix (head-free suffix sums) while the byte side reads asm.Sizes.WirePrefixes and
// subtracts to get a tail (Select's tailWire). Neither side has the other direction, so neither could
// reuse the other's walk.
//
// The 413 round then added its byte numbers as a fork inside Select (byteCap, allowedWire, the
// WireBudgetBytes swap) rather than as a second instance of the thing Select already had. That is how
// a unit swap reached exactly one decision and left the others reading tokens: Tipping, the replay
// judge and the flat-transcript fallback never got a ruler to ask, so a path that was too heavy but
// not too long was planned as if nothing were wrong.
//
// So: no new policy lives here. A ruler is only the measuring half. Which knob feeds which unit
// stays in Params until the call sites move over.
type Ruler interface {
	// Unit names what this ruler counts, for log and error sentences that must not lie about it.
	Unit() string
	// Known is false when this ruler has no line yet — no window probed, no wall refused — and a
	// caller reading false must not ask it to veto anything. A demand priced in this unit counts as a line:
	// a byte round handed a byte budget while nobody has measured a ceiling is still a round that can be
	// planned, and a ruler with neither has nothing to say about where the cut goes.
	Known() bool

	// Len is the number of entries this ruler walks.
	Len() int
	// Entries is the weight of all of them, fixed part excluded.
	Entries() int
	// Region is the weight of the first i entries, fixed part excluded: what a cut at i would put in
	// the summary.
	Region(i int) int
	// Tail is the weight of the entries from j on, fixed part excluded: what a cut at j keeps verbatim.
	Tail(j int) int
	// Request is what a request carrying the first i entries costs, fixed part included: the number a
	// window or a body ceiling is compared against.
	Request(i int) int
	// Total is Request(Len).
	Total() int
	// Fixed is the part in front of every request that is nobody's message — the system prompt and the
	// tool schemas for tokens, the measured skeleton for bytes.
	Fixed() int

	// Limit is the line's source: n_ctx or the endpoint's body ceiling. 0 means unknown.
	Limit() int
	// Act is where the pre-send guard moves, not where the wall is: the limit with this ruler's margin
	// applied. Planning to the wall itself while acting short of it is how a round ends up compacting
	// again on its own numbers.
	Act() int
	// Budget is what this ruler's currency demands of the kept tail — the newest entries worth at least
	// this much, never a ceiling. It lives here because keepBudget asks in tokens and the byte round asks
	// in bytes, and the search that honours them is the same search (§2.1). 0 means nothing is demanded,
	// which is the only case in which a tail of 0 is an answer.
	Budget() int
	// WithBudget answers the same path with a different demand and nothing else: the sums, the unit, the
	// line and the margin all carry over, and the receiver is never rewritten. It exists for the replay
	// round, whose planning path is a truncated sub-path: that sub-path IS the round's full path, so
	// keepBudget is priced against it rather than against the window (docs/compact-logic.md §2 ②, the
	// WHEN ">=" / WHEN "~=" pair). Changing the base changes the number and must not change the meaning —
	// a truncated round still keeps a tail of its own, and 0 is not what a percentage of a non-empty path
	// is supposed to produce.
	WithBudget(demand int) Ruler
	// Wall is a hard maximum on the kept tail, 0 when this ruler imposes none. It is not the opposing half
	// of a demand: a deeper cut keeps a lighter tail, so both push the same way and the wall only decides how
	// far a demand can reach (Select steps the demand down to the deepest carriable position). The one case a
	// wall chooses the answer alone is a wall no tail can cross — which is a guard's sentence, not the
	// search's. §2.1: floors only ever RAISE; a wall only ever says how much less is reachable.
	Wall() int
	// At is one entry's own weight: the callers that walk the path a single entry at a time — Tipping
	// crossing a line, and anything asking how deep a cut must go — need the entry, not the difference of
	// two sums. Out of range answers 0, matching a position past the end of the table.
	At(i int) int

	// View is the same ruler read through a shorter path — the virtual path a replay round plans
	// against — with the same fixed part and the same line. It returns a new ruler; the receiver is
	// never rewritten.
	View(path []*ir.Entry) Ruler

	String() string
}

// bodyRuler also records how many image references no resolver could price (ruler.misses), because a
// byte sum with unpriced images is a floor rather than an estimate. It is deliberately NOT on the
// Ruler interface: the token path has no such thing, and the interface is defined by the token path.
//
// WindowActPct is guardFit's line, served by WindowLine below (it used to compare against a hand-written
// nctx*98/100); BodyActPct is the byte
// guard's (maxbytes.go: bodyGuardMarginPct). Both are spelled out here so the call sites can be
// pointed at one source: the two numbers are the same decision about two different walls, and a
// ruler that carries its own margin is the reason they cannot drift apart per unit.
// P2 retires bodyGuardMarginPct in favour of BodyActPct.
const (
	UnitTokens   = "tokens"
	UnitBytes    = "bytes"
	WindowActPct = 98
	BodyActPct   = 90
)

// WindowLine is the line a token ruler acts at: the window with the token margin applied. Exported so a
// guard does not re-derive the percentage by hand in two comparisons that must not drift apart — and so
// the number is next to the ruler that carries it, not in the caller's arithmetic.
// P2 retires this when guardFit holds a ruler and asks Act() of it.
func WindowLine(nctx int) int { return nctx * WindowActPct / 100 }

// pathRuler is the one implementation: a prefix-sum table over the entries in send order, plus the
// fixed part in front of them and the line they are judged against.
type pathRuler struct {
	unit   string
	s      *asm.Sizes // kept so View can rebuild the sums for a shorter path
	fixed  int
	pre    []int // pre[i] = the first i entries, in this unit; len(pre) == Len()+1
	limit  int
	actPct int
	misses int
	// budget is what this unit demands of the kept tail (Params.Budget for tokens, Params.WireBudgetBytes
	// for bytes) and wall its hard maximum (Params.MaxWireBytes; 0 for tokens, whose limit is the request).
	budget int
	wall   int
}

// TokenRuler prices path the way Select has priced it all along: the provider's own per-entry token
// counts where a response carried them, asm's bytes/4 estimate where nobody has counted. nctx is the
// model window (0 = not known yet), and the fixed part is asm's head estimate — the system prompt and
// the tool schemas, which are never summarised and never part of the cut.
func TokenRuler(s *asm.Sizes, path []*ir.Entry, nctx int, p Params) Ruler {
	r := &pathRuler{unit: UnitTokens, s: s, limit: nctx, actPct: WindowActPct}
	r.budget = p.Budget(nctx)
	if s != nil {
		r.fixed = s.Head()
	}
	r.pre = make([]int, 1, len(path)+1)
	for _, e := range path {
		if e == nil {
			continue
		}
		w := 0
		if s != nil {
			w = s.Tokens(e.ID)
		}
		r.pre = append(r.pre, r.pre[len(r.pre)-1]+w)
	}
	return r
}

// BodyRuler prices path in request-body bytes: the column a server counts before it refuses a body
// for being a body too large. env is the measured skeleton in front of the entries — model name,
// sampling fields, tool schemas, the system prompt — because compact weighs messages and a ceiling
// weighs requests; ceiling is the endpoint's wall (0 = nobody has said where it is yet).
func BodyRuler(s *asm.Sizes, path []*ir.Entry, env, ceiling int, p Params) Ruler {
	r := &pathRuler{unit: UnitBytes, s: s, fixed: env, limit: ceiling, actPct: BodyActPct}
	r.budget = p.WireBudgetBytes // the byte twin of keepBudget, set when the round was asked for in bytes
	r.wall = p.MaxWireBytes      // the bound a demand cannot argue with
	r.pre = make([]int, 1, len(path)+1)
	for _, e := range path {
		if e == nil {
			continue
		}
		w := 0
		if s != nil {
			if sz, ok := s.Get(e.ID); ok {
				w = sz.Wire
			}
		}
		r.pre = append(r.pre, r.pre[len(r.pre)-1]+w)
	}
	if s != nil {
		r.misses = s.MissingRefs()
	}
	return r
}

func (r *pathRuler) Unit() string { return r.unit }
func (r *pathRuler) Known() bool  { return r.limit > 0 || r.budget > 0 }
func (r *pathRuler) Len() int     { return len(r.pre) - 1 }
func (r *pathRuler) Entries() int { return r.pre[len(r.pre)-1] }
func (r *pathRuler) Fixed() int   { return r.fixed }
func (r *pathRuler) Limit() int   { return r.limit }
func (r *pathRuler) Budget() int  { return r.budget }
func (r *pathRuler) Wall() int    { return r.wall }
func (r *pathRuler) Missing() int { return r.misses }

// WithBudget is the demand the round actually chases: a copy with a new budget, because the entries a
// truncated round inherits are not its business to re-keep. Negative demands are refused the same way a
// negative percentage is — they mean nothing was asked for, not a negative allowance.
func (r *pathRuler) WithBudget(demand int) Ruler {
	c := *r
	if demand < 0 {
		demand = 0
	}
	c.budget = demand
	return &c
}

func (r *pathRuler) At(i int) int {
	if i < 0 || i >= r.Len() {
		return 0
	}
	return r.pre[i+1] - r.pre[i]
}

// clamp is why every index in this file is safe: a ruler built through a shorter View may be asked
// about a position past its own end, and Select's byte walk had exactly that clamp written by hand
// (the "planning path may be shorter than the payload it was sized from" comment). Past the end the
// answer is the whole path, which is the only reading that keeps a difference of two sums honest.
func (r *pathRuler) clamp(i int) int {
	if i < 0 {
		return 0
	}
	if i > r.Len() {
		return r.Len()
	}
	return i
}

func (r *pathRuler) Region(i int) int  { return r.pre[r.clamp(i)] }
func (r *pathRuler) Tail(j int) int    { return r.Entries() - r.Region(j) }
func (r *pathRuler) Request(i int) int { return r.fixed + r.Region(i) }
func (r *pathRuler) Total() int        { return r.Request(r.Len()) }

// Act applies this ruler's margin. An unknown line answers 0, not a division by nothing: a caller
// that sees 0 must read it as "these bytes have no vote", which is the same reading bodyActLine gives.
func (r *pathRuler) Act() int {
	if r.limit <= 0 {
		return 0
	}
	return r.limit * r.actPct / 100
}

// View rebuilds the sums for path. The fixed part and the line carry over unchanged: a shorter
// planning path does not move the wall, and it does not remove the skeleton in front of it.
func (r *pathRuler) View(path []*ir.Entry) Ruler {
	v := &pathRuler{unit: r.unit, s: r.s, fixed: r.fixed, limit: r.limit, actPct: r.actPct, misses: r.misses,
		budget: r.budget, wall: r.wall}
	v.pre = make([]int, 1, len(path)+1)
	for _, e := range path {
		if e == nil {
			continue
		}
		w := 0
		if r.s != nil {
			if r.unit == UnitBytes {
				if sz, ok := r.s.Get(e.ID); ok {
					w = sz.Wire
				}
			} else {
				w = r.s.Tokens(e.ID)
			}
		}
		v.pre = append(v.pre, v.pre[len(v.pre)-1]+w)
	}
	return v
}

func (r *pathRuler) String() string {
	return fmt.Sprintf("%s ruler: %d entries, %d entries-weight, %d total against a %d limit (act %d)",
		r.unit, r.Len(), r.Entries(), r.Total(), r.limit, r.Act())
}
