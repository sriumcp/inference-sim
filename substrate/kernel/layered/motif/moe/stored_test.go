package moe_test

import (
	"testing"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/facts"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/moe"
)

// GIVEN MXFP8 experts split over twice the ranks, down to 384 of the intermediate size a rank, a multiple of the 128 their
// launcher asks for (MiniMax-M3 on 8 GPUs)
// WHEN their products are priced
// THEN they read half the memory: no engine stores a padded copy of these weights.
func TestMXFP8ExpertsReadTheWeightsTheyStore(t *testing.T) {
	read := func(inter int64) (sum float64) {
		s := motif.Shape{M: 64, N: inter, K: 6144, Batch: 4, Groups: 128, In: plan.DtypeFP8, Out: plan.DtypeFP8, Flags: moe.FlagMicroscaled}
		ws, err := moe.TRTLLM(facts.Instance{Tile: [3]uint16{128, 8, 256}}, s, motif.Load{}, facts.KernelFacts{}, &motif.Env{SMs: 148}, nil)
		if err != nil {
			t.Fatal(err)
		}
		for _, w := range ws {
			if w.Products > 0 {
				sum += w.HBM
			}
		}
		return sum
	}
	if half, whole := read(384), read(768); rel(2*half, whole) > .01 {
		t.Errorf("384 a rank reads %.0f bytes, 768 a rank %.0f", half, whole)
	}
}
