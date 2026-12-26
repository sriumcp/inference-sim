package sim

import (
	"math"
	"testing"
)

// GIVEN requests that accept drafts at different rates
// THEN the run still emits the stated tokens a verify, no rate leaves what a verify can do, and a wider spread
// spreads the rates more.
func TestAcceptanceLevelsKeepTheRunsMean(t *testing.T) {
	for _, drafts := range []int{1, 3, 7} {
		for _, alpha := range []float64{0.1, 0.5, 0.9} {
			narrow := 0.0
			for _, cv := range []float64{0.05, 0.2, 0.6} {
				levels, steps := acceptanceLevels(alpha, drafts, cv), 0.0
				lo, hi := 1.0, 0.0
				for _, a := range levels {
					if a <= 0 || a > 1 {
						t.Fatalf("alpha %v drafts %d cv %v: rate %v", alpha, drafts, cv, a)
					}
					steps += 1 / (1 + a*float64(drafts)) / float64(len(levels))
					lo, hi = min(lo, a), max(hi, a)
				}
				if want := 1 / (1 + alpha*float64(drafts)); math.Abs(steps/want-1) > 1e-6 {
					t.Errorf("alpha %v drafts %d cv %v: %v verifies a token, want %v", alpha, drafts, cv, steps, want)
				}
				if hi-lo <= narrow {
					t.Errorf("alpha %v drafts %d cv %v: rates %v to %v, no wider than the last", alpha, drafts, cv, lo, hi)
				}
				narrow = hi - lo
			}
		}
	}
	if acceptanceLevels(0.5, 3, 0) != nil || acceptanceLevels(0, 3, 0.2) != nil || acceptanceLevels(1, 3, 0.2) != nil {
		t.Error("a run with nothing to spread takes rates of its own")
	}
}
