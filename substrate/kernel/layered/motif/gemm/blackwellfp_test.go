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
// THEN the launch never gets cheaper, a tile of one row costs at least half a full one, and the bytes moved are at least the
// operands' where the form reads them once; another input type is refused.
func TestBlackwellLinearsGrowWithTheirShape(t *testing.T) {
	env := &motif.Env{SMs: 148}
	for name, c := range map[string]struct {
		fn   motifs.Func
		inst facts.Instance
		in   plan.Dtype
		rows int64 // rows of a tile
	}{
		"nvfp4":  {gemm.FP4Linear, facts.Instance{Kernel: gemm.KernelFP4Linear, Tile: [3]uint16{128, 64, 1}}, plan.DtypeNVFP4, 128},
		"trtllm": {gemm.TRTLinear, facts.Instance{Kernel: gemm.KernelTRTLinear, Tile: [3]uint16{128, 16}}, plan.DtypeFP8, 16},
		"triton": {gemm.TritonFP8, facts.Instance{Kernel: gemm.KernelTritonFP8}, plan.DtypeFP8, 64},
	} {
		price := func(m, n, k int64) motif.Work {
			ws, err := c.fn(c.inst, motif.Shape{M: m, N: n, K: k, In: c.in, Out: plan.DtypeBF16}, motif.Load{}, facts.KernelFacts{}, env, nil)
			if err != nil || len(ws) == 0 {
				t.Fatalf("%s: %d launches, %v", name, len(ws), err)
			}
			w := ws[len(ws)-1] // the product; a launch before it quantizes its input
			for _, q := range ws[:len(ws)-1] {
				w.HBM += q.HBM
			}
			return w
		}
		total := func(w motif.Work) float64 { return (w.Clocks + w.Tail) * max(1, w.Units/148) }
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
		if a, b := price(1, 6144, 6144), price(c.rows, 6144, 6144); name != "trtllm" && (total(a) > total(b) || total(b) > 2*total(a)) {
			t.Errorf("%s: one row costs %v clocks, a full tile %v: it computes the whole tile and loads its own rows", name, total(a), total(b))
		}
		if _, err := c.fn(c.inst, motif.Shape{M: 1, N: 128, K: 128, In: plan.DtypeBF16, Out: plan.DtypeBF16}, motif.Load{}, facts.KernelFacts{}, env, nil); err == nil {
			t.Errorf("%s: priced bf16 operands", name)
		}
	}
}

// GIVEN FlashInfer's 4- and 8-bit linears
// WHEN a decode step of a few tokens runs each at the widths of a sharded layer
// THEN MXFP8 costs at least NVFP4.
func TestTheEightBitLinearCostsAtLeastTheFourBit(t *testing.T) {
	env := &motif.Env{SMs: 148}
	clocks := func(in plan.Dtype, m, n int64) float64 {
		ws, err := gemm.FP4Linear(facts.Instance{Kernel: gemm.KernelFP4Linear, Tile: [3]uint16{128, 64, 1}}, motif.Shape{M: m, N: n, K: 6144, In: in, Out: plan.DtypeBF16},
			motif.Load{}, facts.KernelFacts{}, env, nil)
		if err != nil || len(ws) == 0 {
			t.Fatalf("%d launches, %v", len(ws), err)
		}
		return ws[len(ws)-1].Clocks
	}
	for _, m := range []int64{1, 32, 128} {
		for _, n := range []int64{768, 1536, 6144} {
			if a, b := clocks(plan.DtypeNVFP4, m, n), clocks(plan.DtypeFP8, m, n); b < a {
				t.Errorf("%d x %d: MXFP8 %v clocks, NVFP4 %v", m, n, b, a)
			}
		}
	}
}
