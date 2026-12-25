package moe_test

import (
	"math"
	"testing"

	"github.com/inference-sim/inference-sim/substrate/kernel/layered/facts"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/moe"
)

func masked(t *testing.T, tokens, ep int64, algo uint8) motif.Work {
	t.Helper()
	inst := facts.Instance{Kernel: moe.KernelDeepGEMMMasked, Tile: [3]uint16{64, 128, 128}, Stages: 8, Algo: algo}
	ws, err := moe.DeepGEMMMasked(inst, fiShape(tokens, 4096, 4096, ep, 0), motif.Load{}, facts.KernelFacts{}, fiEnv, nil)
	if err != nil || len(ws) != 1 {
		t.Fatalf("%d tokens over %d ranks: %d launches, %v", tokens, ep, len(ws), err)
	}
	return ws[0]
}

// GIVEN DeepGEMM's masked grouped GEMM over the experts of one rank
// WHEN the tokens, the ranks that split the experts or the cluster change
// THEN the work grows with the tokens and covers at least the rows routed to the rank; memory never brings more than its
// experts' weights and its rows, and at least the weights of the experts in use; splitting the experts over 8 ranks leaves
// each an eighth; and a cluster saves cache traffic alone.
func TestMaskedGroupedGEMMLaws(t *testing.T) {
	const n, k = 4096, 4096
	flops := func(w motif.Work) float64 { return w.Units * w.TCFP8 }
	for _, ep := range []int64{1, 8} {
		prev := motif.Work{}
		for _, T := range []int64{1, 6, 48, 700, 9000} {
			w := masked(t, T, ep, 0)
			rows := float64(T*8) / float64(ep)
			if flops(w) < 2*rows*n*k {
				t.Errorf("%d tokens over %d ranks: %g operations for %g rows", T, ep, flops(w), rows)
			}
			if flops(w) < flops(prev) || w.HBM < prev.HBM {
				t.Errorf("%d tokens over %d ranks cost less than fewer: %+v, %+v", T, ep, w, prev)
			}
			weights := float64(256/ep) * n * k * (1 + 4.0/(128*128))
			if most := weights + rows*(k+2*n); w.HBM > most*(1+1e-9) || w.L2 < w.HBM {
				t.Errorf("%d tokens over %d ranks read %g from memory, at most %g exist (L2 %g)", T, ep, w.HBM, most, w.L2)
			}
			if w.Grid > float64(fiEnv.SMs) {
				t.Errorf("%d tokens: %g programs on %d SMs", T, w.Grid, fiEnv.SMs)
			}
			prev = w
		}
	}
	all, eighth := masked(t, 700, 1, 0), masked(t, 700, 8, 0)
	if r := flops(all) / flops(eighth); math.Abs(r-8) > 1e-9 {
		t.Errorf("8 ranks leave each 1/%g of the work", r)
	}
	for _, algo := range []uint8{moe.ShareA, moe.ShareB} {
		c := masked(t, 700, 1, algo)
		if c.L2 >= all.L2 || c.HBM != all.HBM || flops(c) != flops(all) {
			t.Errorf("cluster %d: %+v, alone %+v", algo, c, all)
		}
	}
}
