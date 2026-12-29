// Original to blis. EXPERIMENTAL (DESIGN_R4 §2, Layer 3).

package moe

import (
	"fmt"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/motifs"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/trtform"
)

// The blocks of DeepGEMM's MegaMoE (csrc/jit_kernels/heuristics/mega_moe.hpp, v0.1.0 to v0.1.3): columns and depth of a
// step, and the rows an instruction's operand is padded to.
const (
	megaBlock = 128
	megaRows  = 16
)

// The serial steps around the products (sm100_fp8_fp4_mega_moe.cuh, comm/barrier.cuh). A barrier between ranks is a
// system-scope fence and a wait for the others' flags; a grid sync is an atomic, the last one's arrival and a reread. A token
// then follows three dependent reads of other ranks: its index, its row and its weight.
const (
	megaBarriers, megaRemoteReads = 3, 3
	megaGridSyncs, megaSyncTrips  = 5, 3
)

// megaMoE is DeepGEMM's MegaMoE over MXFP4 weights and block-FP8 activations: one launch counts the tokens each expert gets,
// pulls their rows from the other ranks, runs both products and pushes the results back while it computes, and adds a token's
// rows. The engine quantizes the rows in a launch of its own before it. Shape as TRTLLM's: M the group's tokens.
//
// Shared memory carries every byte in from the loads and out to the tensor cores, the weights unpacked to 8 bits. With MXFP4
// activations (mma_type mxf4xmxf4, sm100_fp8_fp4_mega_moe.cuh at sgl-deep-gemm 0.1.5.post3 and 0.1.7) both operands stay packed
// in 4 bits all the way to the tensor cores' own 4-bit product.
func megaMoE(s *motif.Shape, env *motif.Env, dst []motif.Work) ([]motif.Work, error) {
	ep := EPOf(s.Flags)
	acts, flops, packed := trtform.ExpertsMXFP48.Activation, trtform.FP8Flops, 1.0
	if s.Out == plan.DtypeMXFP4 {
		acts, flops, packed = trtform.ExpertsMXFP48.Weight, trtform.FP4Flops, motifs.Ratio(1, 2)
	}
	if s.In != plan.DtypeMXFP4 || s.Out != plan.DtypeFP8 && s.Out != plan.DtypeMXFP4 || ep < 2 || s.N <= 0 || s.K <= 0 || s.Batch <= 0 || s.Groups < ep {
		return dst, fmt.Errorf("mega moe: %q weights with %q activations over %d ranks, shape %+v", s.In, s.Out, ep, *s)
	}
	r, graph, sms := trtRoutingOf(s), motifs.Graph(s), float64(env.SMs)
	rows := megaRowsOf(s.Flags, motifs.Ratio(r.T*r.K, r.E), r.L)
	tiles, active, pairs := r.Tiles(rows), r.Active(), r.LocalPairs()
	tileRows := min(r.Tiles(megaRows)*megaRows/tiles, float64(rows))
	own := max(motifs.Ratio(r.T, ep), 1)
	if s.Own > 0 {
		own = float64(s.Own)
	}
	away := motifs.Ratio(ep-1, ep)
	// A rank's link carries the picks of its own tokens one way and those of the group's on its experts the other, in both
	// phases: the rows out and their results back. The larger fills it.
	moved := max(pairs, own*float64(r.K)) * away
	row := func(n int64) float64 { return float64(n) * acts }

	pre := motif.NewWork()
	pre.Grid, pre.Units, pre.Dep, pre.Graph = min(own, sms), min(own, sms), 1, graph
	pre.HBM = own * (float64(s.K*bf16) + row(s.K))
	dst = append(dst, pre)

	half := func(out, in int64, wrote, link float64) motif.Work {
		columns := float64(motifs.Cdiv(out, megaBlock))
		units := tiles * columns
		deep, wide := trtBlocksOf(units, r.Balanced, sms)
		steps := float64(motifs.Cdiv(in, megaBlock))
		shared := (tileRows + megaBlock) * (2 * megaBlock) * packed / trtform.SharedBytes
		mma := 2 * megaBlock * megaBlock * tileRows / flops
		weights := float64(out*in) * trtform.ExpertsMXFP48.Weight
		w := motif.NewWork()
		w.Grid, w.Units, w.Graph = wide, wide, graph
		w.Tiles, w.Clocks = 1, deep*steps*max(shared, mma)
		w.HBM = active * weights
		w.L2 = tiles*weights + units*row(in/2)*tileRows + pairs*(row(in)+wrote)
		w.LinkBytes, w.Overlapped = moved*link, true
		w.Products = 2 * units * steps * megaBlock * megaBlock * tileRows * trtform.ProductFlops / flops
		return w
	}
	up, down := half(2*s.N, s.K, row(s.N), row(s.K)), half(s.K, s.N, 0, float64(s.K*bf16))
	down.Within = true // the second product is a phase of the same launch
	up.Dep = megaGridSyncs*megaSyncTrips + float64(r.K+1)
	up.Once = float64(r.E) * megaCounterClocks

	// The barriers and the combine, which run in the launch too.
	end := motif.NewWork()
	end.Grid, end.Units, end.Graph, end.Within = min(own, sms), min(own, sms), graph, true
	end.Fences, end.Barriers = megaBarriers, megaBarriers
	end.Remote[0] = motif.RemoteTrips{Count: megaRemoteReads}
	end.L2 = own * float64((r.K+1)*s.K*bf16)
	return append(dst, up, down, end), nil
}
