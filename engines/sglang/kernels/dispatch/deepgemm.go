// Original to blis-sglang. EXPERIMENTAL (substrate/registry/experiments/invariance/DESIGN_R4.md §2, Layer 4).

package dispatch

import (
	"fmt"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/dispatch"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/dispatch/deepgemm"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/dispatch/rules"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/facts"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/csa"
	mm "github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/moe"
)

// WideDeepGEMM is the version a row states for the DeepGEMM the wheel sglang-kernel 0.4.2 carried.
const WideDeepGEMM = deepgemm.WavesVersion

// SerialDeepGEMM is the version a row states where the release leaves DeepGEMM's dependent launches off (config.Release.SerialDeepGEMM).
const SerialDeepGEMM = deepgemm.SerialVersion

var (
	// RowGroupedDeepGEMM is DeepGEMM's grouped GEMM (moe_runner_backend deep_gemm).
	RowGroupedDeepGEMM = rules.RowKey{Library: "sgl-deep-gemm", Variant: "m_grouped_fp8_gemm[jit]"}
	// RowSparseTileLang is SGLang's TileLang latent attention over chosen cache rows.
	RowSparseTileLang = rules.RowKey{Library: "sglang", Variant: "dsa.tilelang[jit]"}
)

// groupedDeepGEMM is DeepGEMM's own choice for the masked grouped GEMM, from the rows SGLang tells it to expect: the
// token-expert rows over the experts of all ranks, rounded up (pre_permute_standard_to_deep_gemm,
// layers/moe/moe_runner/deep_gemm.py:1054-1062@c4af57ff).
func groupedDeepGEMM(q *dispatch.Query, _ dispatch.Env) (dispatch.KernelChoice, error) {
	s := &q.Desc.Shape
	if s.In != plan.DtypeFP8 || s.Groups <= 0 || s.Batch <= 0 {
		return dispatch.KernelChoice{}, fmt.Errorf("layer 4 (sglang deep_gemm experts): only block-FP8 experts are lowered (%d experts, top-k %d, input %q)", s.Groups, s.Batch, s.In)
	}
	expected := (max(s.M, 1)*s.Batch + s.Groups - 1) / s.Groups
	c, err := deepgemm.SM90Masked(expected, s.N, s.K, s.Groups/mm.EPOf(s.Flags), int64(q.Ctx.SMs))
	if err != nil {
		return dispatch.KernelChoice{}, fmt.Errorf("layer 4 (sglang deep_gemm experts): %w", err)
	}
	var algo uint8
	switch {
	case c.ClusterM > 1:
		algo = mm.ShareB
	case c.ClusterN > 1:
		algo = mm.ShareA
	}
	return dispatch.NewKernelChoice(facts.Instance{Kernel: mm.KernelDeepGEMMMasked,
		Tile: [3]uint16{uint16(c.BlockM), uint16(c.BlockN), deepgemm.BlockK}, Stages: uint8(c.Stages), Algo: algo}), nil
}

// sparseTileLang runs the one kernel of its row, and no problem that does not name it.
func sparseTileLang(q *dispatch.Query, _ dispatch.Env) (dispatch.KernelChoice, error) {
	if k, _ := csa.KernelOf(q.Desc.Shape.Flags); k != csa.KernelTileLangSparse {
		return dispatch.KernelChoice{}, fmt.Errorf("layer 4 (sglang dsa.tilelang[jit]): a problem of kind %d does not name the sparse attention", q.Desc.Kind)
	}
	return dispatch.NewKernelChoice(facts.Instance{Kernel: csa.KernelTileLangSparse}), nil
}
