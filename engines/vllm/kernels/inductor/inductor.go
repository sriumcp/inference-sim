// Original to blis-vllm. EXPERIMENTAL (substrate/registry/experiments/invariance/DESIGN_R4.md §2, Layer 4).

// Package inductor is Layer 4 for the PyTorch Inductor row (pytorch inductor[triton-jit]): its
// elementwise and copy problems keep the streaming kernels (rules.Streaming); a reduction problem is
// a per-token dynamic fp8 quantization, run at the configuration round 3 lowered
// (breadth/lower_gemm.py, lowering/inductor_fp8_quant.py quant_launch with the INNER reduction hint at
// 88021c79a: XBLOCK 1, R0_BLOCK 2048, 16 warps; guessed there, since the autotuned pick at the
// engine's compile is not logged). vLLM compiles QuantFP8's native path into the model graph
// (vllm/model_executor/layers/quantization/input_quant_fp8.py@3b3ffc97).
package inductor

import (
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/dispatch"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/dispatch/rules"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/facts"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/gemm"
)

// Row is the kernel_impls row.
var Row = rules.RowKey{Library: "pytorch", Variant: "inductor[triton-jit]"}

// The per-token quantization's configuration.
const (
	QuantR0Block = 2048
	QuantXBlock  = 1
	QuantWarps   = 16
)

// Set is the row's rule. Compose it before rules.Streaming.
func Set() rules.Set { return rules.Set{ByRow: map[rules.RowKey]rules.Rule{Row: Rule}} }

// Rule: a reduction is the token quantization; any other kind is the streaming rule's.
func Rule(q *dispatch.Query, env dispatch.Env) (dispatch.KernelChoice, error) {
	if q.Desc.Kind == dispatch.ProblemReduction {
		return dispatch.NewKernelChoice(facts.Instance{Kernel: gemm.KernelTokenQuant,
			Tile: [3]uint16{QuantR0Block, QuantXBlock}, Warps: QuantWarps}), nil
	}
	return rules.Chooser{rules.Streaming}.Choose(q, env)
}
