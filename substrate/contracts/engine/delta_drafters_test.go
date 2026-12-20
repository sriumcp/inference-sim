package engine

import (
	"math"
	"strings"
	"testing"

	"pgregory.net/rapid"
)

// GIVEN an acceptance rate in [0, 1] and a number of drafts
// WHEN a request verifies k times under the rule (SteadyOutcome.AcceptStep)
// THEN each verify accepts between none and all of its drafts, and the accepted total is the
// whole part of rate x drafts x k, give or take the float carry: never more, and less by under one.
func TestAcceptStepAcceptsTheRateOfTheDraftsInTheLongRun(t *testing.T) {
	rapid.Check(t, func(rt *rapid.T) {
		o := SteadyOutcome{Alpha: rapid.Float64Range(0, 1).Draw(rt, "alpha")}
		drafts := rapid.IntRange(1, 8).Draw(rt, "drafts")
		k := rapid.IntRange(1, 400).Draw(rt, "verifies")
		var carry float64
		total := 0
		for i := 0; i < k; i++ {
			var n int
			carry, n = o.AcceptStep(carry, drafts)
			if n < 0 || n > drafts {
				rt.Fatalf("verify %d accepted %d of %d drafts", i, n, drafts)
			}
			total += n
		}
		want := o.Alpha * float64(drafts) * float64(k)
		if float64(total) > want+1e-6 || float64(total) < math.Floor(want)-1-1e-6 {
			rt.Fatalf("%d verifies accepted %d drafts, rate x drafts x verifies is %v", k, total, want)
		}
	})
}

// drafterRun reads a three-batch run of one request r through a tracker: listed as a verify of
// width w in batch 1, steady in batches 2 and 3, each completed before the next is read.
func drafterRun(t *testing.T, o SteadyOutcome, w int) (emitted []int, computed []int) {
	t.Helper()
	var tr SteadyTracker
	r := Scheduled{ID: "r", Tokens: w, Drafts: w - 1, Computed: 100, PromptLen: 10}
	b1 := Batch{ID: 1, Reqs: []Scheduled{r}, Steady: &SteadyDelta{Width: w}}
	full, steady, err := tr.Batch(b1)
	if err != nil || len(steady) != 0 || full.Reqs[0].Computed != 100 {
		t.Fatalf("batch 1: %+v %v %v", full, steady, err)
	}
	_, n1 := o.AcceptStep(0, w-1)
	if _, err := tr.ResultWith(1, steady, Outcome{Accepted: map[string]int{"r": n1}, Steady: &o},
		Result{Emitted: map[string]int{"r": 1 + n1}, Steady: &SteadyResult{}}); err != nil {
		t.Fatal(err)
	}
	joined := r
	joined.Computed = 100 + 1 + n1
	for id, d := range []*SteadyDelta{{Count: 1, Width: w, Joined: []Scheduled{joined}}, {Count: 1, Width: w}} {
		full, steady, err := tr.Batch(Batch{ID: BatchID(id + 2), Steady: d})
		if err != nil {
			t.Fatalf("batch %d: %v", id+2, err)
		}
		computed = append(computed, full.Reqs[0].Computed)
		res, err := tr.ResultWith(BatchID(id+2), steady, Outcome{Steady: &o}, Result{Emitted: map[string]int{}, Steady: &SteadyResult{}})
		if err != nil {
			t.Fatalf("result %d: %v", id+2, err)
		}
		emitted = append(emitted, res.Emitted["r"])
	}
	return emitted, computed
}

// GIVEN a request that verified once listed and then runs as a steady drafter of width 3 (two
// drafts) at an acceptance rate of 0.75
// WHEN the tracker reads its batches and results with the rule
// THEN each covered result emits one token plus the drafts the rule accepted at that verify (the
// carry continuing from the listed verify: 1.5 -> 1, 0.5+1.5 -> 2, 0+1.5 -> 1), and each batch
// runs it at the context its results committed.
func TestASteadyDrafterEmitsAndAdvancesByItsAcceptedDrafts(t *testing.T) {
	emitted, computed := drafterRun(t, SteadyOutcome{Alpha: 0.75}, 3)
	if want := []int{3, 2}; emitted[0] != want[0] || emitted[1] != want[1] {
		t.Errorf("emitted %v, want %v", emitted, want)
	}
	if want := []int{102, 105}; computed[0] != want[0] || computed[1] != want[1] {
		t.Errorf("computed %v, want %v", computed, want)
	}
}

// GIVEN a steady set of drafters of width 3
// WHEN a batch states a joined entry of another width, or an outcome changes the rule
// THEN the tracker refuses it: every steady drafter of a batch verifies the same width, and a
// request's accepted sequence follows one rule.
func TestTheTrackerRefusesAJoinOfAnotherWidthAndAChangedRule(t *testing.T) {
	var tr SteadyTracker
	ok := Scheduled{ID: "a", Tokens: 3, Drafts: 2, Computed: 50, PromptLen: 10}
	if _, _, err := tr.Batch(Batch{ID: 1, Steady: &SteadyDelta{Count: 1, Width: 3, Joined: []Scheduled{ok}}}); err != nil {
		t.Fatal(err)
	}
	if _, err := tr.ResultWith(1, []string{"a"}, Outcome{Steady: &SteadyOutcome{Alpha: 0.5}},
		Result{Emitted: map[string]int{}, Steady: &SteadyResult{}}); err != nil {
		t.Fatal(err)
	}
	var other SteadyTracker
	bad := ok
	bad.Tokens, bad.Drafts = 1, 0
	if _, _, err := other.Batch(Batch{ID: 1, Steady: &SteadyDelta{Count: 1, Width: 3, Joined: []Scheduled{bad}}}); err == nil ||
		!strings.Contains(err.Error(), "no steady decoder of width 3") {
		t.Errorf("a one-token entry joined drafters of width 3: %v", err)
	}
	_, steady, err := tr.Batch(Batch{ID: 2, Steady: &SteadyDelta{Count: 1, Width: 3}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tr.ResultWith(2, steady, Outcome{Steady: &SteadyOutcome{Alpha: 0.6}},
		Result{Emitted: map[string]int{}, Steady: &SteadyResult{}}); err == nil {
		t.Error("the acceptance rule changed between results and the tracker read on")
	}
	if _, err := tr.Result(steady, Result{Emitted: map[string]int{}, Steady: &SteadyResult{}}); err == nil {
		t.Error("Result read drafters with no outcome")
	}
}
