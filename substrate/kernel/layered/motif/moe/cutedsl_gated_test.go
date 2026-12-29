package moe_test

import (
	"testing"

	"github.com/inference-sim/inference-sim/substrate/kernel/layered/facts"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/moe"
)

// GIVEN the CuTe DSL MoE's first product with a gated activation in its epilogue, whose weights hold both halves
// WHEN it runs beside a non-gated one of as many features
// THEN both multiply the same tiles and read the same bytes, and the gated one writes half the features, which are what the
// second product reads, and evaluates a sigmoid for each.
func TestCuteDSLGatedProductWritesHalfItsFeatures(t *testing.T) {
	run := func(T int64, flag uint32) motif.Work {
		ws, err := moe.CDGroupedBF16(facts.Instance{Tile: [3]uint16{128, 128, 64}}, bf16Shape(T, 768, 6144, flag), motif.Load{}, facts.KernelFacts{}, fiEnv, nil)
		if err != nil || len(ws) != 1 {
			t.Fatal(ws, err)
		}
		return ws[0]
	}
	for _, T := range []int64{1, 200, 8192} {
		plain, gated := run(T, moe.FlagNonGated), run(T, moe.FlagClampedGLU)
		s := bf16Shape(T, 768, 6144, 0)
		written := float64(T*s.Batch) * 384 * 2
		if gated.TCBF16 != plain.TCBF16 || rel(plain.HBM-gated.HBM, written) > 1e-9 || gated.SFU <= 0 || plain.SFU != 0 || gated.CC <= plain.CC {
			t.Errorf("T %d: gated %+v\nnon-gated %+v", T, gated, plain)
		}
	}
}
