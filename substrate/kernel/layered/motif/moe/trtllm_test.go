package moe

import (
	"math"
	"testing"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/facts"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif"
)

// GIVEN one batch through TRT-LLM's fused experts at 4-bit and 8-bit weights and activations
// WHEN each is counted
// THEN the 4-bit weights are 9/16 of a byte each (a 4-bit value and an 8-bit scale per 16), so its two GEMMs read 9/16 of
// the 8-bit ones' weight bytes, and its intermediate rows, written and read quantized, move fewer bytes than bf16 ones.
func TestTRTNVFP4ReadsFourBitWeightsAndIntermediates(t *testing.T) {
	cost := func(in, out plan.Dtype) []motif.Work {
		s := motif.Shape{M: 1024, N: 1536, K: 3072, Batch: 8, Groups: 256, In: in, Out: out}
		w, err := TRTLLM(facts.Instance{Tile: [3]uint16{0, 32}}, s, motif.Load{}, facts.KernelFacts{}, &motif.Env{SMs: 148}, nil)
		if err != nil || len(w) != 4 {
			t.Fatalf("%s/%s: %d launches, %v", in, out, len(w), err)
		}
		return w
	}
	four, eight := cost(plan.DtypeNVFP4, plan.DtypeNVFP4), cost(plan.DtypeFP8, plan.DtypeFP8)
	for i := 1; i <= 2; i++ {
		if r := four[i].HBM / eight[i].HBM; math.Abs(r-9.0/16) > 1e-12 {
			t.Errorf("GEMM %d reads %g of the 8-bit weight bytes, want 9/16", i, r)
		}
	}
	pairs := 1024.0 * 8
	if saved := (eight[3].HBM - four[3].HBM) / pairs / 1536; saved < 2.8 || saved > 2.9 { // 4 bytes less 2 x 9/16
		t.Errorf("an intermediate element moves %g fewer bytes, want 2.875", saved)
	}
}
