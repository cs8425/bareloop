package compact

// The ruler must reproduce, number for number, the sums it is being moved onto: it adds no policy, no
// rounding and no second estimate, so a call site that switches to it cannot move a cut. That is the
// P1 proof in this file; the other half lives in the existing suite, where not one expected number
// changes when Select, Tipping and the guards start asking a ruler.
//
// Each test compares against the table the call site reads today (asm.Sizes.Suffix for the cut,
// WirePrefixes for the byte walk) rather than against hand-written constants, because the thing being
// preserved is the arithmetic of those two walks — including the two directions only one of them has:
// the token side has suffix sums and hand-accumulates its prefix, the byte side has prefix sums and
// hand-subtracts its tails.

import (
	"testing"

	"bareloop/internal/asm"
	"bareloop/internal/ir"
)

func TestTheTokenRulerIsTheSuffixTableSeenFromTheOtherEnd(t *testing.T) {
	path := selPath()
	sizes := selSizes(path)
	suf, order := sizes.Suffix()
	r := TokenRuler(sizes, path, selNCtx, Params{})

	if r.Unit() != UnitTokens {
		t.Errorf("unit = %q, want %q", r.Unit(), UnitTokens)
	}
	if r.Len() != len(path) || len(order) != len(path) {
		t.Fatalf("ruler walks %d entries, the table walks %d, the path has %d", r.Len(), len(order), len(path))
	}
	if got, want := r.Entries(), suf[0]; got != want {
		t.Errorf("Entries = %d, want the whole path's %d (suffix[0])", got, want)
	}
	if got, want := r.Fixed(), sizes.Head(); got != want {
		t.Errorf("Fixed = %d, want asm's head %d", got, want)
	}
	if got, want := r.Total(), sizes.Total(); got != want {
		t.Errorf("Total = %d, want asm's Total %d", got, want)
	}
	if got, want := r.Limit(), selNCtx; got != want {
		t.Errorf("Limit = %d, want %d", got, want)
	}
	if got, want := r.Act(), selNCtx*WindowActPct/100; got != want {
		t.Errorf("Act = %d, want %d%% of the window (%d)", got, WindowActPct, want)
	}
	if !r.Known() {
		t.Error("a ruler over a known window says it is unknown")
	}
	for i := 0; i < len(path); i++ {
		if got, want := r.At(i), suf[i]-suf[i+1]; got != want {
			t.Errorf("At(%d) = %d, want that entry's own %d", i, got, want)
		}
	}
	if got := r.At(len(path)); got != 0 {
		t.Errorf("At past the end = %d, want 0", got)
	}

	// The heart of it: every position Select and Tipping can ask about, in both directions.
	for i := 0; i <= len(path); i++ {
		if got, want := r.Tail(i), suf[i]; got != want {
			t.Errorf("Tail(%d) = %d, want the suffix sum %d", i, got, want)
		}
		if got, want := r.Region(i), suf[0]-suf[i]; got != want {
			t.Errorf("Region(%d) = %d, want the entries before it, %d", i, got, want)
		}
		if got, want := r.Request(i), sizes.Head()+(suf[0]-suf[i]); got != want {
			t.Errorf("Request(%d) = %d, want head %d plus the region %d", i, got, sizes.Head(), suf[0]-suf[i])
		}
	}
}

func TestTheBodyRulerIsTheWireTablePlusTheSkeleton(t *testing.T) {
	path := selPath()
	sizes := selSizes(path)
	pre := sizes.WirePrefixes()
	const env, ceiling = 777, 5000

	r := BodyRuler(sizes, path, env, ceiling, Params{})
	if r.Unit() != UnitBytes {
		t.Errorf("unit = %q, want %q", r.Unit(), UnitBytes)
	}
	if got, want := r.Entries(), sizes.WireTotal(); got != want {
		t.Errorf("Entries = %d, want WireTotal %d", got, want)
	}
	if got, want := r.Fixed(), env; got != want {
		t.Errorf("Fixed = %d, want the skeleton %d it was given", got, want)
	}
	if got, want := r.Total(), env+sizes.WireTotal(); got != want {
		t.Errorf("Total = %d, want the skeleton %d plus the entries %d", got, env, sizes.WireTotal())
	}
	if got, want := r.Act(), ceiling*BodyActPct/100; got != want {
		t.Errorf("Act = %d, want %d%% of the wall (%d)", got, BodyActPct, want)
	}
	n := len(path)
	for i := 0; i < n; i++ {
		if got, want := r.At(i), pre[i+1]-pre[i]; got != want {
			t.Errorf("At(%d) = %d, want that entry's wire weight %d", i, got, want)
		}
	}
	for i := 0; i <= n; i++ {
		if got, want := r.Region(i), pre[i]; got != want {
			t.Errorf("Region(%d) = %d, want the wire prefix %d", i, got, want)
		}
		if got, want := r.Tail(i), pre[n]-pre[i]; got != want {
			t.Errorf("Tail(%d) = %d, want the wire tail %d", i, got, pre[n]-pre[i])
		}
		if got, want := r.Request(i), env+pre[i]; got != want {
			t.Errorf("Request(%d) = %d, want %d + %d", i, got, env, pre[i])
		}
	}
}

// View is what Tipping hands the next layer: the same price table read through the virtual path. It
// must carry the fixed part and the line over unchanged — a shorter planning path moves neither the
// wall nor the skeleton in front of it.
func TestViewIsTheSameRulerThroughAShorterPath(t *testing.T) {
	path := selPath()
	sizes := selSizes(path)
	suf, _ := sizes.Suffix()
	pre := sizes.WirePrefixes()
	r := TokenRuler(sizes, path, selNCtx, Params{})

	v := r.View(path[:2])
	if v.Len() != 2 {
		t.Fatalf("View walks %d entries, want 2", v.Len())
	}
	if got, want := v.Entries(), suf[0]-suf[2]; got != want {
		t.Errorf("View Entries = %d, want the two entries' %d", got, want)
	}
	if got, want := v.Tail(1), suf[1]-suf[2]; got != want {
		t.Errorf("View Tail(1) = %d, want the last of the two, %d", got, want)
	}
	if v.Fixed() != r.Fixed() || v.Limit() != r.Limit() || v.Unit() != r.Unit() {
		t.Error("View changed the fixed part, the line or the unit — none of them belong to the path")
	}

	w := BodyRuler(sizes, path, 777, 5000, Params{}).View(path[:2])
	if got, want := w.Entries(), pre[2]-pre[0]; got != want {
		t.Errorf("byte View Entries = %d, want %d", got, want)
	}
	// The clamp Select needed by hand ("the planning path may be shorter than the payload it was sized
	// from") is now a property of the ruler: past the end the answer is the whole path.
	if got := w.Tail(9); got != 0 {
		t.Errorf("Tail(9) past the end = %d, want 0", got)
	}
	if got, want := w.Region(9), pre[2]; got != want {
		t.Errorf("Region(9) past the end = %d, want the whole path's %d", got, want)
	}
}

// Nobody has probed the window and nothing has refused a body yet: the ruler exists, the line does
// not. Every caller must read Act()==0 as "this unit has no vote" rather than as "the budget is zero",
// which is the mistake that would compact a session to nothing on a server that has not answered yet.
func TestARulerWithoutALineHasNoVote(t *testing.T) {
	path := selPath()
	sk := selSizes(path)
	if r := BodyRuler(sk, path, 40, 0, Params{}); r.Known() {
		t.Error("a wall of 0 is an unknown wall, not a zero-byte one")
	} else if got := r.Act(); got != 0 {
		t.Errorf("Act against an unknown wall = %d, want 0", got)
	} else if got, want := r.Total(), 40+sk.WireTotal(); got != want {
		t.Errorf("Total = %d, want the skeleton's 40 plus the entries' %d: an unknown ceiling does not delete them",
			got, want-40)
	}
	if r := TokenRuler(nil, path, 0, Params{}); r.Known() || r.Len() != len(path) || r.Entries() != 0 {
		t.Errorf("a nil table must not panic and must not invent weights: len %d entries %d known %v",
			r.Len(), r.Entries(), r.Known())
	}
}

// selectTable is the extraction's test shim: it keeps the old call shape for the tests that only care
// about the cut, and builds the ruler from the very table the byte fork reads, so the two cannot drift.
// P2 retires it when Select takes its rulers and no longer takes an asm table.
func selectTable(path []*ir.Entry, sizes *asm.Sizes, nctx int, p Params) (*Plan, bool) {
	// The byte round is a choice of ruler now, not a fork inside Select: this is where the tests that used
	// to set WireBudgetBytes make that choice, the same way the agent does. env 0 because Select never
	// reads the ruler's fixed part, and the ceiling doubles as the ruler's line, as it does in production.
	// The byte round is parked with the post-body work: this shim used to hand Select a second, carrying
	// ruler, and now every test here decides in the one currency the search still speaks.
	return Select(path, TokenRuler(sizes, path, nctx, p), p)
}
