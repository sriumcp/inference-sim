// Original to blis. EXPERIMENTAL (DESIGN_R4 §2, Layer 3). FlashInfer's CUTLASS fused MoE over unquantized bf16
// weights on sm90, at FlashInfer v0.7.4 (77039051, the release SGLang c4af57ff pins): FCM is csrc/fused_moe/
// cutlass_backend/cutlass_fused_moe_kernels.cuh, MGD csrc/nv_internal/tensorrt_llm/kernels/cutlass_kernels/
// moe_gemm/moe_gemm_template_dispatch.h, MTL .../moe_gemm_tma_ws_launcher.inl, CU cutlass@b46b16d0.
//
// runMoe without block scales (FCM:4371-4509): the row sort and expandInputRows as the block-scale path runs them
// (ficutlass.go: the three prefix-sum kernels whenever floor(log2(L+1))+1 > 9 or top_k is not in {1,2,4,6,8}),
// computeStridesTmaWarpSpecializedKernel once for both GEMMs (grid ceil(L/32) of 32 threads, FCM:4567-4618), the
// w13 grouped GEMM, doActivation (FCM:3604-3611, 2669-2826: Hopper fuses no activation into the TMA epilogue,
// isValidHopperMOESpecialisation), the w2 grouped GEMM and finalizeMoeRouting (SGLang leaves the fused finalize
// off, SGLANG_FLASHINFER_MOE_FUSED_FINALIZE default False, environ.py:1443). The grouped GEMMs are CUTLASS's
// KernelPtrArrayTmaWarpSpecializedCooperative: persistent (the grid one CTA per SM, CU sm90_tile_scheduler_group.hpp:
// 220-223), two MMA warp-groups and a producer, K tiles of 64 bf16 elements (128 bytes, cutlass_heuristic.cpp:
// 220-224). Counts only, no θ, no time.

package moe

import (
	"fmt"

	"github.com/inference-sim/inference-sim/substrate/kernel/layered/facts"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/motifs"
)

// The bf16 kernels of the FlashInfer CUTLASS row (KernelIDs 28-29 of this family).
const (
	// KernelFIGroupedBF16 is one bf16 TMA warp-specialized grouped GEMM; the w13 GEMM's problem also runs the
	// strides kernel before it. Instance: Tile (block_m, block_n, 64) in the kernel's own M and N, Algo AlgoSwapAB.
	KernelFIGroupedBF16 facts.KernelID = 28
	// KernelFIActNonGated is doActivation over a non-gated activation (relu², silu, gelu without the up half).
	KernelFIActNonGated facts.KernelID = 29
)

// FlagNonGated marks an activation problem of the FlashInfer CUTLASS row whose activation is not gated (bit 11:
// on this row no other flag holds it; FlagTriton's bit 11 is the Triton row's).
const FlagNonGated uint32 = 1 << 11

const (
	fiTileKBF16    = 64 // K tile: 128 bytes of bf16
	fiStrideGroup  = 32 // experts per strides CTA (FCM:4567-4591)
	fiStrideBytes  = 64 // per expert per GEMM: the problem shape, strides and pointers written
	fiTMAWarpGroup = 2  // MMA warp-groups per cooperative CTA (384 threads with the producer)
	reluSqOps      = 3  // compare, multiply, store per element
)

// FIGroupedBF16 (KernelFIGroupedBF16): one bf16 grouped GEMM of the rank's local experts. Shape: M tokens, N output
// features, K input features, Batch top_k, Groups experts, In bf16, EPFlags, FlagDown for w2; FlagGraph. The token
// tile is block_m (block_n under swap-AB) over each expert's rows (expected tiles under uniform routing), the
// feature tile the other; padding rows count as tensor work. The w13 problem first runs the strides kernel.
func FIGroupedBF16(inst facts.Instance, s motif.Shape, _ motif.Load, _ facts.KernelFacts, env *motif.Env, dst []motif.Work) ([]motif.Work, error) {
	c, err := fiRouting(&s)
	if err != nil {
		return dst, err
	}
	bm, bn := int64(inst.Tile[0]), int64(inst.Tile[1])
	if bm <= 0 || bn <= 0 || s.N <= 0 || s.K <= 0 || s.In.Bits() != 16 {
		return dst, fmt.Errorf("flashinfer cutlass moe bf16 gemm: instance %+v, shape %+v", inst, s)
	}
	g := motifs.Graph(&s)
	if s.Flags&FlagDown == 0 {
		hbm := c.l * fiStrideBytes * 2
		dst = append(dst, smallF(f64(motifs.Cdiv(c.l, fiStrideGroup)), fiStrideGroup, f64(c.l*2), f64(hbm), f64(hbm), 1, g))
	}
	tok, out := bm, bn
	if inst.Algo == AlgoSwapAB {
		tok, out = bn, bm
	}
	tiles := c.r.Tiles(tok)
	nTiles := f64(motifs.Cdiv(s.N, out))
	work := max(tiles*nTiles, 1)
	sms := f64(int64(max(env.SMs, 1)))
	n, k := f64(s.N), f64(s.K)
	hbm := times(c.nAct*n*k, bf16) + times(c.pairs, s.K*bf16+s.N*bf16)
	l2 := nTiles*times(c.pairs, s.K*bf16) + times(tiles*nTiles*f64(out)*k, bf16) + times(c.pairs, s.N*bf16)
	w := motif.NewWork()
	w.Grid, w.Units, w.Occ = min(work, sms), work, 1
	w.TCBF16 = tiles * f64(tok) * nTiles * f64(out*fiOpsPerMAC) * k / work
	w.HBM, w.L2 = hbm, max(l2, hbm)
	w.Dep = 2
	w.UChain, w.UMchain, w.UGdep = fiTileSteps, f64(motifs.Cdiv(s.K, fiTileKBF16)), 1
	w.Smem = f64(fiTileKBF16 * (bm + bn) * bf16 * fiTMAWarpGroup)
	w.Graph = g
	return append(dst, w), nil
}

// FIActNonGated (KernelFIActNonGated): doActivation over a non-gated activation, in place over the w13 output.
// Shape: N the intermediate per expert, Batch top_k, Groups experts, EPFlags, FlagNonGated; FlagGraph. Reads and
// writes N bf16 per row.
func FIActNonGated(_ facts.Instance, s motif.Shape, _ motif.Load, _ facts.KernelFacts, _ *motif.Env, dst []motif.Work) ([]motif.Work, error) {
	c, err := fiRouting(&s)
	if err != nil || s.N <= 0 || s.Flags&FlagNonGated == 0 {
		return dst, fmt.Errorf("flashinfer cutlass moe non-gated activation: shape %+v: %v", s, err)
	}
	el := c.pairs * f64(s.N)
	return append(dst, ewF(el, times(el, bf16), times(el, bf16), times(el, 2*bf16), reluSqOps, 0, 0, motifs.Graph(&s))), nil
}

func f64(x int64) float64 { return float64(x) }

func init() {
	motifs.Register(KernelFIGroupedBF16, FIGroupedBF16)
	motifs.Register(KernelFIActNonGated, FIActNonGated)
}
