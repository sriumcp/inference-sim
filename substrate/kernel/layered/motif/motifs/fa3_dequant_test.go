package motifs

import (
	"testing"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/facts"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif"
)

// GIVEN one decode batch over a bf16 cache and over an fp8 cache each tile converts (FA3Dequant)
// WHEN the context is long enough that the cache dominates the memory traffic
// THEN the tensor-core work is the same and the memory traffic is close to half.
func TestFA3DequantReadsHalfTheCacheForTheSameWork(t *testing.T) {
	at := func(in plan.Dtype, algo uint8) motif.Work {
		s := motif.Shape{Batch: 64, M: 1, K: 8192, N: 128, Groups: 32<<16 | 2, In: in}
		ws, err := FA3(facts.Instance{Kernel: KernelFA3, Tile: [3]uint16{128, 192}, Split: 1, Algo: FA3NonTMA | algo}, s, motif.Load{}, facts.KernelFacts{}, &motif.Env{SMs: 132}, nil)
		if err != nil {
			t.Fatal(err)
		}
		return ws[0]
	}
	bf, fp := at(plan.DtypeBF16, 0), at(plan.DtypeFP8, FA3Dequant)
	if bf.TCBF16 != fp.TCBF16 || bf.TCBF16 == 0 {
		t.Errorf("tensor-core work %g over fp8, %g over bf16", fp.TCBF16, bf.TCBF16)
	}
	if r := fp.HBM / bf.HBM; r < 0.5 || r > 0.52 {
		t.Errorf("memory traffic ratio %.3f, want just above one half", r)
	}
}
