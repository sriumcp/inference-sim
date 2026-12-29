// EXPERIMENTAL (DESIGN_R4 §2, Layer 3).

package gate

import (
	"testing"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/facts"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif"
)

// GIVEN PyTorch's top-k over rows of 384 scores
// WHEN the rows grow
// THEN a block takes a row, five to an SM (384 of its 2,048 threads), the work of a row stays and the bytes grow with the rows;
// and a row no block's threads hold is refused.
func TestRowTopKTakesABlockARow(t *testing.T) {
	at := func(rows, n int64) (motif.Work, error) {
		w, err := RowTopK(facts.Instance{}, motif.Shape{M: rows, N: n, Batch: 12}, motif.Load{}, facts.KernelFacts{}, nil, nil)
		if err != nil {
			return motif.Work{}, err
		}
		return w[0], nil
	}
	one, err := at(1, 384)
	if err != nil {
		t.Fatal(err)
	}
	many, _ := at(8192, 384)
	if one.Units != 1 || many.Units != 8192 || many.Occ != 5 || many.CC != one.CC || many.HBM != 8192*one.HBM {
		t.Errorf("one row %+v, many %+v", one, many)
	}
	// 18 bits of a score at most tell 384 apart, two a pass, behind three barriers each.
	if one.UChain != 9*3+7 {
		t.Errorf("%g barriers a row", one.UChain)
	}
	if _, err := at(1, 2048); err == nil {
		t.Error("a row of 2,048 scores was priced")
	}
}

// GIVEN HPC-Ops's bf16 by fp32 product of 128 tokens by 384 experts, 3,072 deep
// WHEN its depth is split in 4 and in 1
// THEN the tensor work is the same, two products of the weight's halves over whole tiles, and the split's sum joins the launch.
func TestHalvesDoesTheProductTwice(t *testing.T) {
	env := &motif.Env{SMs: 132}
	for _, split := range []uint16{1, 4} {
		w, err := Halves(facts.Instance{Tile: [3]uint16{16, 64, 128}, Warps: 2, Stages: 3, Split: split}, motif.Shape{M: 128, N: 384, K: 3072, In: plan.DtypeFP32, Out: plan.DtypeFP32}, motif.Load{}, facts.KernelFacts{}, env, nil)
		if err != nil {
			t.Fatal(err)
		}
		if got := w[0].TCBF16 * w[0].Units; got != 2*2*128*384*3072 {
			t.Errorf("split %d: %g tensor operations", split, got)
		}
		if w[0].Grid != min(w[0].Units, 132) || len(w) != min(int(split), 2) || split > 1 && !w[1].Within {
			t.Errorf("split %d: %+v", split, w)
		}
	}
}
