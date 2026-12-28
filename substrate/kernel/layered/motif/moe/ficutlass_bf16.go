// Original to blis. EXPERIMENTAL (DESIGN_R4 §2, Layer 3). FlashInfer's CUTLASS fused MoE over unquantized bf16,
// MXFP4 or per-tensor FP8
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
//
// Per-tensor FP8 (one scale a weight, both activations quantized to fp8 ahead of their product), read at FlashInfer
// 0.7.6.post1, the release vLLM 3b3ffc97 pins, is the same sequence: expandInputRows copies fp8 rows (InputActivationsType,
// FCM:4430-4475), doActivation writes fp8 at the fixed scale of the second product (fp8_quant, FCM:2562-2563,2673), the
// strides kernel writes the scale pointers with the other strides, and no empty-rank pad runs (it is the block-scale
// path's, FCM:4496-4504). The grouped GEMMs are the same cooperative kernel with fast fp8 accumulation, so that no
// accumulator is promoted (KernelPtrArrayTmaWarpSpecializedCooperativeFP8FastAccum, MTL:520-522), and K tiles of 128
// elements.

package moe

import (
	"fmt"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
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
	// Out fp8: it quantizes what it writes.
	KernelFIActNonGated facts.KernelID = 29
)

// FlagClampedGLU marks an activation problem of the FlashInfer CUTLASS row that is gpt-oss's clamped SwiGLU (bit 9: on this
// row no other flag holds it; FlagNaive's bit 9 is the Triton row's).
const FlagClampedGLU uint32 = 1 << 9

// FlagNonGated marks an activation problem of the FlashInfer CUTLASS row whose activation is not gated (bit 11:
// on this row no other flag holds it; FlagTriton's bit 11 is the Triton row's).
const FlagNonGated uint32 = 1 << 11

const (
	fiTileKBF16    = 64 // K tile: 128 bytes of bf16
	fiStrideGroup  = 32 // experts per strides CTA (FCM:4567-4591)
	fiStrideBytes  = 64 // per expert per GEMM: the problem shape, strides and pointers written
	fiTMAWarpGroup = 2  // MMA warp-groups per cooperative CTA (384 threads with the producer)
	reluSqOps      = 3  // compare, multiply, store per element
	fiTileKMXFP4   = 128
	fiTileKFP8     = 128 // K tile: 128 bytes of fp8
	fp8QuantOps    = 1   // the product with the quantization scale; the conversion to fp8 saturates by itself
	// the mixed-input GEMM's unpacking of eight e2m1 weights to bf16, by the consumer threads ahead of each K tile's MMA
	// (cutlass_extensions mixed_input_utils.hpp:59-103 psx_cvt_triton_fp4x8_to_bf16x8_interleaved: 15 operations)
	fiUnpackOps, fiUnpackElems = 15, 8
	fiWeightGroup              = 32 // weight elements a scale covers: the accumulator is drained and scaled per group (apply_groupwise_scale_smem)
	// clamp of the gate and of the value (2 each), alpha, the shift by beta, the product, and the conversions the SiLU has
	clampedGLUOps = 12
)

// mxfp4Bytes is the stored bytes of x MXFP4 weights: 4 bits each and an 8-bit scale per 32.
func mxfp4Bytes(x float64) float64 { return per(x, 2) + per(x, fiWeightGroup) }

// FIGroupedBF16 (KernelFIGroupedBF16): one grouped GEMM of bf16 activations with bf16 weights, or with MXFP4 ones (In) that
// the consumer threads unpack to bf16 and scale per 32 (use_w4_group_scaling, moe_gemm_tma_ws_mixed_input_launcher.inl:
// DeviceGemmGroupGmmaRSWarpSpecializedMixedInput), of the rank's local experts. Shape: M tokens, N output
// features, K input features, Batch top_k, Groups experts, In bf16 (or fp8: per-tensor FP8 weights and activations), EPFlags, FlagDown for w2; FlagGraph. The token
// tile is block_m (block_n under swap-AB) over each expert's rows (expected tiles under uniform routing), the
// feature tile the other; padding rows count as tensor work. The w13 problem first runs the strides kernel.
func FIGroupedBF16(inst facts.Instance, s motif.Shape, _ motif.Load, _ facts.KernelFacts, env *motif.Env, dst []motif.Work) ([]motif.Work, error) {
	c, err := fiRouting(&s)
	if err != nil {
		return dst, err
	}
	bm, bn := int64(inst.Tile[0]), int64(inst.Tile[1])
	if bm <= 0 || bn <= 0 || s.N <= 0 || s.K <= 0 || s.In.Bits() != 16 && s.In != plan.DtypeMXFP4 &&
		(s.In != plan.DtypeFP8 || inst.Tile[2] != fiTileKFP8 || BlockOf(s.Flags) != 0) {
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
	packed, tileK, act := s.In == plan.DtypeMXFP4, int64(fiTileKBF16), int64(bf16)
	weights := func(x float64) float64 { return times(x, bf16) }
	switch {
	case packed:
		tileK, weights = fiTileKMXFP4, mxfp4Bytes
	case s.In == plan.DtypeFP8:
		tileK, act, weights = fiTileKFP8, fp8, func(x float64) float64 { return times(x, fp8) }
	}
	hbm := weights(c.nAct*n*k) + times(c.pairs, s.K*act+s.N*bf16)
	l2 := nTiles*times(c.pairs, s.K*act) + weights(tiles*nTiles*f64(out)*k) + times(c.pairs, s.N*bf16)
	w := motif.NewWork()
	w.Grid, w.Units, w.Occ = min(work, sms), work, 1
	flops := tiles * f64(tok) * nTiles * f64(out*fiOpsPerMAC) * k / work
	if s.In == plan.DtypeFP8 {
		w.TCFP8 = flops
	} else {
		w.TCBF16 = flops
	}
	if packed {
		scaled := f64(tok*out*fiPromoteOps) * f64(motifs.Cdiv(s.K, fiWeightGroup))
		w.CC = tiles * nTiles * (per(times(f64(out)*k, fiUnpackOps), fiUnpackElems) + scaled) / work
	}
	w.HBM, w.L2 = hbm, max(l2, hbm)
	w.Dep = 2
	w.UChain, w.UMchain, w.UGdep = fiTileSteps, f64(motifs.Cdiv(s.K, tileK)), 1
	w.Smem = f64(tileK * (bm + bn) * act * fiTMAWarpGroup)
	w.Graph = g
	return append(dst, w), nil
}

// FIActNonGated (KernelFIActNonGated): doActivation over a non-gated activation, in place over the w13 output.
// Shape: N the intermediate per expert, Batch top_k, Groups experts, EPFlags, FlagNonGated; FlagGraph. Reads and
// writes N bf16 per row, or writes N fp8 (Out) under the second product's scale.
func FIActNonGated(_ facts.Instance, s motif.Shape, _ motif.Load, _ facts.KernelFacts, _ *motif.Env, dst []motif.Work) ([]motif.Work, error) {
	c, err := fiRouting(&s)
	if err != nil || s.N <= 0 || s.Flags&FlagNonGated == 0 {
		return dst, fmt.Errorf("flashinfer cutlass moe non-gated activation: shape %+v: %v", s, err)
	}
	el := c.pairs * f64(s.N)
	wr, ops := int64(bf16), int64(reluSqOps)
	if s.Out == plan.DtypeFP8 {
		wr, ops = fp8, reluSqOps+fp8QuantOps
	}
	return append(dst, ewF(el, times(el, bf16), times(el, wr), times(el, bf16+wr), ops, 0, 0, motifs.Graph(&s))), nil
}

func f64(x int64) float64 { return float64(x) }

func init() {
	motifs.Register(KernelFIGroupedBF16, FIGroupedBF16)
	motifs.Register(KernelFIActNonGated, FIActNonGated)
}
