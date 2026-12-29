package moe_test

import (
	"math"
	"testing"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/facts"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/moe"
)

// GIVEN SGLang's Triton experts split over the ranks of a tensor-parallel group (Qwen3.5: 512 experts, top-k 10)
// WHEN the width grows from one rank to eight
// THEN the grid still covers every token-expert row plus the rank's own experts' padding, and at large token counts, where
// every expert is touched, what the rank reads shrinks by the width while it still writes every row, zeros for the other ranks'.
func TestFusedMoEUnderExpertParallelismWorksOnItsOwnRows(t *testing.T) {
	inst := facts.Instance{Kernel: moe.KernelFusedMoE, Tile: [3]uint16{64, 64, 128}, Warps: 4, Stages: 3}
	at := func(m, ep int64) motif.Work {
		s := motif.Shape{M: m, N: 2048, K: 4096, Batch: 10, Groups: 512, In: plan.DtypeFP8, Flags: moe.BlockFlags(128) | moe.EPFlags(ep)}
		ws, err := moe.FusedMoE(inst, s, motif.Load{}, facts.KernelFacts{}, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		return ws[0]
	}
	for _, m := range []int64{1024, 8192, 32768} {
		for _, ep := range []int64{1, 2, 4, 8} {
			w := at(m, ep)
			if want := float64((10*m + 512/ep*63 + 63) / 64 * 32); w.Grid != want {
				t.Errorf("M %d ep %d: grid %.0f, want %.0f", m, ep, w.Grid, want)
			}
			one := at(m, 1)
			written := float64(10 * m * 2048 * 2)
			if r := (one.HBM - written) / (w.HBM - written) / float64(ep); m == 32768 && (r < 0.7 || r > 1.05) {
				t.Errorf("M %d ep %d: reads %.3g against one rank's %.3g", m, ep, w.HBM-written, one.HBM-written)
			}
			if w.HBM > one.HBM || math.IsNaN(w.HBM) || w.HBM <= 0 {
				t.Errorf("M %d ep %d: HBM %.3g, one rank %.3g", m, ep, w.HBM, one.HBM)
			}
		}
	}
}
