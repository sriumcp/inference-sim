// Original to blis. EXPERIMENTAL (DESIGN_R4 §2, Layer 3).

package moe

import (
	"fmt"

	"github.com/inference-sim/inference-sim/substrate/kernel/layered/facts"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif"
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

func init() { motifs.Register(KernelDeepGEMMMasked, DeepGEMMMasked) }
