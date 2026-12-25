package trt_test

import (
	"math"
	"testing"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/dispatch"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/dispatch/trt"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif"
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

// GIVEN FlashInfer's MXFP4 experts of a server that tuned at start-up, one that tuned at other tokens than the step's, and one
// that did not tune
// WHEN Layer 4 picks their configurations
// THEN a step whose configuration was tuned at m tokens runs the one a step of m tokens runs, whatever its own tokens, and
// the untuned server runs FlashInfer's default.
func TestTheExpertsRunTheConfigurationTheirServerTuned(t *testing.T) {
	pick := func(tokens, tunedAt int64, flags uint32) uint16 {
		q := &dispatch.Query{Desc: dispatch.ProblemDesc{Kind: dispatch.ProblemGroupedGEMM, Shape: motif.Shape{M: tokens, N: 3072,
			K: 7168, Batch: 6, Groups: 384, Spread: 200, In: plan.DtypeMXFP4, Out: plan.DtypeFP8, Flags: flags, Wide: [3]int64{tunedAt}}}}
		c, err := trt.Experts(q, nil)
		if err != nil {
			t.Fatal(err)
		}
		return c.Instance().Tile[1]
	}
	differ := false
	for _, tokens := range []int64{1, 100, 511, 1023, 2047, 8192} {
		for m := int64(1); m <= 2048; m *= 2 {
			if got, want := pick(tokens, m, 0), pick(m, 0, 0); got != want {
				t.Errorf("%d tokens tuned at %d: tile %d, want %d", tokens, m, got, want)
			}
			differ = differ || pick(tokens, m, 0) != pick(tokens, 0, 0)
		}
		if got, want := int64(pick(tokens, 0, mm.FlagUntuned)), trt.TRTTile(tokens, 6, 384); got != want {
			t.Errorf("%d tokens untuned: tile %d, want the default %d", tokens, got, want)
		}
	}
	if !differ {
		t.Error("no step runs another configuration than its own tokens'")
	}
}
