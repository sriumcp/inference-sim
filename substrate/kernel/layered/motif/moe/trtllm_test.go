package moe_test

import (
	"testing"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/facts"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/moe"
)

// GIVEN routed experts on FlashInfer's generated kernels, gated (SwiGLU: the up product writes a gate beside each value) and
// not (relu squared: one matrix, half the up product's rows)
// WHEN their launches are counted at every tile in bf16 and in NVFP4
// THEN both have the same launches and move the same activations, the non-gated up product does half the tensor work and
// reads half the weights in no more clocks, and the down product does not know the difference.
func TestANonGatedExpertHalvesTheUpProductAlone(t *testing.T) {
	const tokens, inter, hidden, topK, experts = 64, 384, 1024, 22, 512
	for _, f := range []struct {
		dtype        plan.Dtype
		bytes, wrote float64 // a stored element's, an activation element's
	}{{plan.DtypeBF16, 2, 2}, {plan.DtypeNVFP4, 9. / 16, 9. / 16}} {
		for _, tile := range []uint16{8, 16, 32, 64, 128} {
			launches := func(flags uint32) []motif.Work {
				ws, err := moe.TRTLLM(facts.Instance{Tile: [3]uint16{128, tile, 256}},
					motif.Shape{M: tokens, N: inter, K: hidden, Batch: topK, Groups: experts, In: f.dtype, Out: f.dtype, Flags: flags},
					motif.Load{}, facts.KernelFacts{}, &motif.Env{SMs: 148}, nil)
				if err != nil {
					t.Fatal(err)
				}
				return ws
			}
			gated, plain := launches(0), launches(moe.FlagNonGated)
			if len(gated) != len(plain) {
				t.Fatalf("%s tile %d: %d launches gated, %d not", f.dtype, tile, len(gated), len(plain))
			}
			up := len(plain) - 3 // the up product, the down product, the reduction
			active := moe.Routing{T: tokens, E: experts, K: topK}.Active()
			weights := active * inter * hidden * f.bytes
			if e := rel(gated[up].HBM-plain[up].HBM, weights); e > 1e-9 {
				t.Errorf("%s tile %d: the gate's weights are %.0f bytes, want %.0f", f.dtype, tile, gated[up].HBM-plain[up].HBM, weights)
			}
			if e := rel(plain[up].HBM, weights+tokens*topK*(hidden*f.bytes+inter*f.wrote)); e > 1e-9 {
				t.Errorf("%s tile %d: the up product moves %.0f bytes", f.dtype, tile, plain[up].HBM)
			}
			if e := rel(2*plain[up].Products, gated[up].Products); e > 1e-9 {
				t.Errorf("%s tile %d: tensor work %v, gated %v", f.dtype, tile, plain[up].Products, gated[up].Products)
			}
			if p, g := plain[up].Tiles*(plain[up].Clocks+plain[up].Tail), gated[up].Tiles*(gated[up].Clocks+gated[up].Tail); p > g {
				t.Errorf("%s tile %d: %v clocks without a gate, %v with", f.dtype, tile, p, g)
			}
			for i := range plain {
				if i != up && plain[i] != gated[i] {
					t.Errorf("%s tile %d: launch %d is %+v, gated %+v", f.dtype, tile, i, plain[i], gated[i])
				}
			}
		}
	}
	// FlashInfer raises for any activation but SwiGLU over block-scaled fp8, and the other formats' kernels are not counted.
	for _, in := range [][2]plan.Dtype{{plan.DtypeFP8, plan.DtypeFP8}, {plan.DtypeMXFP4, plan.DtypeBF16}} {
		if _, err := moe.TRTLLM(facts.Instance{Tile: [3]uint16{128, 32, 256}}, motif.Shape{M: tokens, N: inter, K: hidden, Batch: topK, Groups: experts,
			In: in[0], Out: in[1], Flags: moe.FlagNonGated}, motif.Load{}, facts.KernelFacts{}, &motif.Env{SMs: 148}, nil); err == nil {
			t.Errorf("%v: priced without a gate", in)
		}
	}
}
