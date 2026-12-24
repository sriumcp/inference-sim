package trt_test

import (
	"math"
	"testing"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/dispatch/trt"
	mm "github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/moe"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/trtform"
)

// The untuned tile is one below the smallest tile covering the mean rows per expert (FlashInfer v0.7.6.post1
// selectDefaultTileN); the public rows double their time where a second tile starts, at the counts below.
func TestTRTTileIsOneBelowTheCoveringTile(t *testing.T) {
	for _, c := range []struct{ tokens, want int64 }{
		{1, 8}, {256, 8}, {257, 8}, {512, 8}, {513, 16}, {1024, 16}, {1025, 32}, {2048, 32}, {2049, 64}, {16384, 64},
	} {
		if got := trt.TRTTile(c.tokens, 4, 128); got != c.want {
			t.Errorf("TRTTile(%d tokens) = %d, want %d", c.tokens, got, c.want)
		}
	}
}

// The tuner never prefers a tile that costs more than another candidate, and one row per expert needs no more
// than the smallest tile.
func TestTRTTunedTileIsTheCheapestCandidate(t *testing.T) {
	const peak = 7680
	cands := []int64{8, 16, 32, 64, 128}
	for _, tokens := range []int64{1, 16, 256, 4096, 16384} {
		r := mm.Routing{T: tokens, E: 128, K: 4, Spread: 200}
		got := mm.TRTTunedTile(r, plan.DtypeMXFP4, plan.DtypeBF16, peak, cands)
		cost := func(n int64) float64 {
			return r.Tiles(n) * math.Max(trtform.Experts[plan.DtypeMXFP4][plan.DtypeBF16].Step, float64(2*128*n*16)/peak)
		}
		for _, n := range cands {
			if cost(n) < cost(got)*(1-1e-12) {
				t.Errorf("%d tokens: tile %d chosen, %d is cheaper", tokens, got, n)
			}
		}
		if tokens == 1 && got != 8 {
			t.Errorf("one token: tile %d, want 8", got)
		}
	}
}
