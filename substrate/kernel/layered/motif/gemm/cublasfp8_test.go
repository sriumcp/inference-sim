package gemm_test

import (
	"testing"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/facts"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/exceptions"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/gemm"
)

// GIVEN cuBLAS's tiled product on compute capability 10
// WHEN its operands are fp8 with one scale a tensor in place of bf16
// THEN it reads one byte an element and writes the same bf16 result, takes no more clocks and no fewer than half, and is marked
// as resting on a step timed on bf16; the Hopper form, which was never read for fp8, refuses it.
func TestCublasFP8MovesHalfTheOperands(t *testing.T) {
	for _, s := range [][3]int64{{1, 2320, 4096}, {16, 4096, 1024}, {8192, 672, 4096}} {
		m, n, k := s[0], s[1], s[2]
		run := func(in plan.Dtype, algo uint8) (motif.Work, error) {
			ws, err := gemm.Cublas(facts.Instance{Kernel: gemm.KernelCublas, Tile: [3]uint16{64, 128, gemm.BK}, Stages: 8, Split: 1, Algo: algo},
				motif.Shape{M: m, N: n, K: k, In: in, Out: plan.DtypeBF16}, motif.Load{}, facts.KernelFacts{}, &motif.Env{SMs: 148}, nil)
			if err != nil {
				return motif.Work{}, err
			}
			return ws[0], nil
		}
		half, err := run(plan.DtypeFP8, gemm.AlgoTiled)
		if err != nil {
			t.Fatal(err)
		}
		full, err := run(plan.DtypeBF16, gemm.AlgoTiled)
		if err != nil {
			t.Fatal(err)
		}
		if want := float64((m+n)*k + 2*m*n); half.HBM != want || full.HBM != 2*want-float64(2*m*n) {
			t.Errorf("%v: fp8 moves %v bytes, bf16 %v; want %v and twice its operands", s, half.HBM, full.HBM, want)
		}
		if half.Clocks > full.Clocks || 2*half.Clocks < full.Clocks || half.Load*2 != full.Load {
			t.Errorf("%v: fp8 %v clocks, %v bytes loaded; bf16 %v, %v", s, half.Clocks, half.Load, full.Clocks, full.Load)
		}
		if half.Outside != &exceptions.HGEMM {
			t.Errorf("%v: the fp8 product is not marked beyond the bf16 timings", s)
		}
		if _, err := run(plan.DtypeFP8, 0); err == nil {
			t.Errorf("%v: fp8 priced on the form read for bf16", s)
		}
	}
}
