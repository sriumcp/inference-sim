// Original to blis. EXPERIMENTAL (DESIGN_R4 §2, Layer 3).

package moe

import (
	"fmt"

	"github.com/inference-sim/inference-sim/substrate/kernel/layered/facts"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/gemm"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/motifs"
)

// KernelDeepGEMMMasked is DeepGEMM's grouped GEMM over a masked layout, m_grouped_fp8_gemm_nt_masked on sm_90
// (deep_gemm/include/deep_gemm/impls/sm90_fp8_gemm_1d2d.cuh at v0.2.9): every expert has its own slab of the most rows a
// step may bring, and the block scheduler cuts only the rows each really has (scheduler/gemm.cuh:199-215). Instance: Tile
// (block_m, block_n, 128), Stages, Algo ShareB or ShareA for a cluster of two along M or along N.
const KernelDeepGEMMMasked facts.KernelID = 164

// The clusters of a KernelDeepGEMMMasked instance: two CTAs that take turns loading the tile they share.
const (
	ShareB = 1
	ShareA = 2
)

// DeepGEMMMasked (KernelDeepGEMMMasked). Shape as FIGroupedGEMM's: M tokens, N output and K input features, Batch top_k,
// Groups experts, In fp8, BlockFlags(128), EPFlags, FlagGraph. The activations and their scales come quantized. The rows
// past an expert's own in its last tile are multiplied too; a CTA of a cluster along M whose tile is all past them skips it.
func DeepGEMMMasked(inst facts.Instance, s motif.Shape, _ motif.Load, _ facts.KernelFacts, env *motif.Env, dst []motif.Work) ([]motif.Work, error) {
	c, err := fiRouting(&s)
	if err != nil {
		return dst, err
	}
	bm, bn := int64(inst.Tile[0]), int64(inst.Tile[1])
	if bm <= 0 || bn <= 0 || s.N <= 0 || s.K <= 0 || BlockOf(s.Flags) != fiBlockK || s.In.Bits() != 8 || env == nil {
		return dst, fmt.Errorf("deepgemm masked grouped gemm: instance %+v, shape %+v (128x128 block-FP8 only)", inst, s)
	}
	mcA, mcB := int64(1), int64(1)
	switch inst.Algo {
	case ShareB:
		mcB = 2
	case ShareA:
		mcA = 2
	}
	return append(dst, persistentGrouped(&c, &s, bm, bn, false, mcA, mcB, env)), nil
}

// KernelDeepGEMMContiguous is DeepGEMM's grouped GEMM over a contiguous layout on compute capability 10
// (gemm.DeepGEMMContiguous), as vLLM's DeepGemmExperts call it inside a CUDA graph.
const KernelDeepGEMMContiguous facts.KernelID = 243

// contiguousAlign is the rows an expert's are padded to (get_mk_alignment_for_contiguous_layout).
const contiguousAlign = 128

// ContiguousRows is the rows of the buffer for tokens tokens of topk experts each on a rank of experts experts, whose counts
// the host does not know: the most any routing can fill (fused_moe/deep_gemm_utils.py compute_aligned_M).
func ContiguousRows(tokens, topk, experts int64) int64 {
	return motifs.Cdiv(tokens*topk+experts*(contiguousAlign-1), contiguousAlign) * contiguousAlign
}

// DeepGEMMContiguous (KernelDeepGEMMContiguous). Shape as DeepGEMMMasked's, MXFP8 (FlagMicroscaled).
func DeepGEMMContiguous(_ facts.Instance, s motif.Shape, _ motif.Load, _ facts.KernelFacts, env *motif.Env, dst []motif.Work) ([]motif.Work, error) {
	c, err := fiRouting(&s)
	if err != nil {
		return dst, err
	}
	if s.N <= 0 || s.K <= 0 || s.In.Bits() != 8 || s.Flags&FlagMicroscaled == 0 || env == nil {
		return dst, fmt.Errorf("deepgemm contiguous grouped gemm: shape %+v (MXFP8 only)", s)
	}
	return append(dst, gemm.DeepGEMMContiguous(ContiguousRows(c.t, c.k, c.l), c.nAct, &s, env)), nil
}

func init() {
	motifs.Register(KernelDeepGEMMMasked, DeepGEMMMasked)
	motifs.Register(KernelDeepGEMMContiguous, DeepGEMMContiguous)
}
