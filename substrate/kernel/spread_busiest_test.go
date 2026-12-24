package latencykernel

import (
	"math"
	"testing"
)

// The busiest rank under a stated expert-use spread, against MiniMax-M2.5's picks counted by rank
// (experiments/invariance/e2e/routing_rank_profile.py: 256 experts, top 8, decode).
func TestSpreadBusiestMatchesPicksCountedByRank(t *testing.T) {
	for _, c := range []struct {
		tokens, ranks int
		measured      float64
	}{{16, 2, 1.0946}, {16, 4, 1.2644}, {16, 8, 1.5439}, {64, 2, 1.075}, {64, 4, 1.2069}, {64, 8, 1.451}, {1024, 2, 1.0681}, {1024, 4, 1.1869}, {1024, 8, 1.419}} {
		u := ballsInBins(c.tokens*8, c.ranks)
		got := spreadBusiest(u, 256, 8, c.ranks, 0.47)
		t.Logf("%d tokens, %d ranks: uniform %.3f, spread %.3f, counted %.3f", c.tokens, c.ranks, u, got, c.measured)
		if math.Abs(got/c.measured-1) > 0.08 {
			t.Errorf("%d tokens on %d ranks: %.3f, counted %.3f", c.tokens, c.ranks, got, c.measured)
		}
		if got < u {
			t.Errorf("%d tokens on %d ranks: a spread lowered the busiest rank's load (%.3f < %.3f)", c.tokens, c.ranks, got, u)
		}
	}
	if got := spreadBusiest(1.1, 256, 8, 4, 0); got != 1.1 {
		t.Errorf("no spread changed the load: %v", got)
	}
}
