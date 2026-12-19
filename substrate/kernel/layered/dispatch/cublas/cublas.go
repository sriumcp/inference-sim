// Original to blis. EXPERIMENTAL (substrate/registry/experiments/invariance/DESIGN_R4.md §2.4, Layer 4).
// Ports round 3's cuBLAS bf16 alternatives (gemm_hw.py GEN_TILES, GEN_SPLITS, GEN_STAGES and the
// candidate order of phi; lowering/cublas_bf16.md) and its resolution, step/stepmodel.py
// price_alts (the least G+H), at 88021c79a.

// Package cublas is Layer 4 for cuBLAS(Lt)'s dense bf16 GEMM (F.linear): its heuristic is closed,
// so the rule is the argmin at θ over the generic candidate space, what an autotuner picks.
//
// Shape convention (dispatch.ProblemGEMM): M the rows (tokens), N the output features and K the
// input features on this rank; In and Out plan.DtypeBF16; Flags bit 0 motifs.FlagGraph (the launch
// is replayed in a CUDA graph). Batch, Groups and Coll are zero.
package cublas

import (
	"fmt"

	"github.com/inference-sim/inference-sim/substrate/kernel/layered/dispatch"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/dispatch/rules"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/facts"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/gemm"
)

// The rows of engines/vllm/kernel_impls_layered.json that run an unquantized linear (F.linear ->
// cuBLASLt): the precompiled kernel and the runtime-generated nvjet kernel, one candidate set.
const (
	Library     = "cublas"
	Precompiled = "cublasLtMatmul[precompiled]"
	NVJet       = "nvjet[runtime-generated]"
)

// The generic candidate space, in round 3's order: for each tile, each split, each schedule
// (data-parallel, then persistent).
var (
	tiles  = [...][2]uint16{{64, 64}, {64, 128}, {128, 64}, {128, 128}, {128, 256}, {256, 128}, {64, 256}, {16, 128}, {32, 128}, {16, 256}, {32, 256}, {64, 32}, {128, 32}}
	splits = [...]uint16{1, 2, 4}
)

const stages = 4

// Candidates appends to dst the candidates that can run depth k, in order; each one's Config is
// its index in the full space (round 3's alt).
func Candidates(k int64, dst []facts.Instance) []facts.Instance {
	i := 0
	for _, t := range tiles {
		for _, s := range splits {
			for ps := uint8(0); ps < 2; ps++ {
				c := facts.Instance{Kernel: gemm.KernelCublas, Config: facts.ConfigID(i),
					Tile: [3]uint16{t[0], t[1], gemm.BK}, Stages: stages, Split: s, Algo: ps}
				i++
				if gemm.Valid(c, k) {
					dst = append(dst, c)
				}
			}
		}
	}
	return dst
}

// Choose is the rule: the argmin at θ over Candidates(K).
func Choose(q *dispatch.Query, env dispatch.Env) (dispatch.KernelChoice, error) {
	if q.Desc.Kind != dispatch.ProblemGEMM {
		return dispatch.KernelChoice{}, fmt.Errorf("layer 4 (dispatch): %s %s runs GEMMs, not problem kind %d", q.Row.Library, q.Row.Variant, q.Desc.Kind)
	}
	var buf [len(tiles) * len(splits) * 2]facts.Instance
	return dispatch.Argmin(Candidates(q.Desc.Shape.K, buf[:0]), env)
}

// Set is the rule keyed by both rows.
func Set() rules.Set {
	return rules.Set{ByRow: map[rules.RowKey]rules.Rule{
		{Library: Library, Variant: Precompiled}: Choose,
		{Library: Library, Variant: NVJet}:       Choose,
	}}
}
