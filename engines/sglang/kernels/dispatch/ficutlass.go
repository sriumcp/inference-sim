// Original to blis-sglang. EXPERIMENTAL (substrate/registry/experiments/invariance/DESIGN_R4.md §2, Layer 4).
// SGLang's JIT build of FlashInfer's CUTLASS fused MoE over unquantized bf16 or MXFP4 weights on sm90 and NVFP4 ones on sm100, at FlashInfer
// v0.7.4 (the release SGLang c4af57ff pins): fimoe.Unscaled, whose tactic rule the BASIS states.

package dispatch

import (
	"fmt"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/dispatch"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/dispatch/fimoe"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/dispatch/rules"
)

// RowFICutlass is SGLang's FlashInfer CUTLASS fused MoE (moe_runner/flashinfer_cutlass.py).
var RowFICutlass = rules.RowKey{Library: "flashinfer", Variant: "cutlass_fused_moe[jit]"}

// ficutlass is the row's rule: fimoe.Unscaled over the weights SGLang's runner is lowered for.
func ficutlass(q *dispatch.Query, env dispatch.Env) (dispatch.KernelChoice, error) {
	if q.Desc.Kind == dispatch.ProblemGroupedGEMM && q.Desc.Shape.In == plan.DtypeFP8 {
		return dispatch.KernelChoice{}, fmt.Errorf("layer 4 (sglang %s): fp8 weights have no lowering on this row", q.Row)
	}
	return fimoe.Unscaled(q, env)
}
