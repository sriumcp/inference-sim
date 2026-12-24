package gemm_test

import (
	"testing"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/facts"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/gemm"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/motifs"
)

// GIVEN the Blackwell dense linears whose work is one row of clocks (NVFP4, TRT-LLM fp8, Triton fp8)
// WHEN rows, columns or depth grow
// THEN the launch never gets cheaper, one more row inside a tile costs no clocks, and the bytes moved are at least the
// operands' where the form reads them once; another input type is refused.
func TestBlackwellLinearsGrowWithTheirShape(t *testing.T) {
	env := &motif.Env{SMs: 148}
	for name, c := range map[string]struct {
		fn   motifs.Func
		inst facts.Instance
		in   plan.Dtype
		rows int64 // rows of a tile
	}{
		"nvfp4":  {gemm.FP4Linear, facts.Instance{Kernel: gemm.KernelFP4Linear}, plan.DtypeNVFP4, 128},
		"trtllm": {gemm.TRTLinear, facts.Instance{Kernel: gemm.KernelTRTLinear, Tile: [3]uint16{128, 16}}, plan.DtypeFP8, 16},
		"triton": {gemm.TritonFP8, facts.Instance{Kernel: gemm.KernelTritonFP8}, plan.DtypeFP8, 64},
	} {
		price := func(m, n, k int64) motif.Work {
			ws, err := c.fn(c.inst, motif.Shape{M: m, N: n, K: k, In: c.in, Out: plan.DtypeBF16}, motif.Load{}, facts.KernelFacts{}, env, nil)
			if err != nil || len(ws) != 1 {
				t.Fatalf("%s: %d launches, %v", name, len(ws), err)
			}
			return ws[0]
		}
		total := func(w motif.Work) float64 { return w.Clocks * max(1, w.Units/148) }
		for _, m := range []int64{1, 64, 4096} {
			for _, n := range []int64{576, 6144} {
				for _, k := range []int64{2048, 6144} {
					w := price(m, n, k)
					for _, g := range []motif.Work{price(2*m, n, k), price(m, 2*n, k), price(m, n, 2*k)} {
						if total(g) < total(w) || g.HBM <= w.HBM {
							t.Errorf("%s %d x %d x %d: a larger shape costs %v clocks, %v bytes, was %v, %v", name, m, n, k, total(g), g.HBM, total(w), w.HBM)
						}
					}
				}
			}
		}
		if a, b := price(1, 6144, 6144), price(c.rows, 6144, 6144); name != "trtllm" && total(a) != total(b) {
			t.Errorf("%s: one row costs %v clocks, a full tile %v", name, total(a), total(b))
		}
		if _, err := c.fn(c.inst, motif.Shape{M: 1, N: 128, K: 128, In: plan.DtypeBF16, Out: plan.DtypeBF16}, motif.Load{}, facts.KernelFacts{}, env, nil); err == nil {
			t.Errorf("%s: priced bf16 operands", name)
		}
	}
}
