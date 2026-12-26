// Original to blis-vllm. EXPERIMENTAL (substrate/registry/experiments/invariance/DESIGN_R4.md §2, Layer 4).

// Package fixed is Layer 4 for vLLM rows whose kernel the problem decides alone, with no launch
// parameter to choose (the kernels' launchers fix their geometry from the shape): the MiniMax
// Lamport q/k norm, the Triton per-token norm kernels, the fp32-weight gate kernels and FlashInfer's
// fused top-k/top-p sampler. Each rule refuses a problem kind its row does not run.
package fixed

import (
	"fmt"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/dispatch"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/dispatch/rules"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/facts"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/gate"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/gemm"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/motifs"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/norm"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/sampling"
)

func byKind(row string, m map[dispatch.ProblemKind]facts.KernelID) rules.Rule {
	return func(q *dispatch.Query, _ dispatch.Env) (dispatch.KernelChoice, error) {
		k, ok := m[q.Desc.Kind]
		if !ok {
			return dispatch.KernelChoice{}, fmt.Errorf("layer 4 (vllm %s): problem kind %d has no kernel on this row", row, q.Desc.Kind)
		}
		return dispatch.NewKernelChoice(facts.Instance{Kernel: k}), nil
	}
}

// CutlassLinear is the version the cute_dsl.linear[jit] row states in a build whose NVFP4 and MXFP8 linears ran FlashInfer's
// CUTLASS GEMM: vLLM puts the CuTe DSL one first from v0.24.0 (kernels/linear/__init__.py _POSSIBLE_MXFP8_KERNELS@93d8f834).
const CutlassLinear = "flashinfer-cutlass"

// bf16x3 is the sm90 bf16x3 router GEMM: the cute_dsl.linear[jit] row runs it for fp32 weights
// (gate_linear.py:589-590@3b3ffc97), and FlashInfer's CuTe DSL linear for NVFP4 and MXFP8 weights on compute capability 10; no
// other linear on that row is lowered.
func bf16x3(q *dispatch.Query, _ dispatch.Env) (dispatch.KernelChoice, error) {
	if q.Desc.Kind == dispatch.ProblemGEMM && (q.Desc.Shape.In == plan.DtypeNVFP4 || q.Desc.Shape.In == plan.DtypeFP8) {
		i := facts.Instance{Kernel: gemm.KernelFP4Linear}
		if q.Row.Version == CutlassLinear {
			i.Algo = gemm.AlgoCUTLASS
		}
		return dispatch.NewKernelChoice(i), nil
	}
	if q.Desc.Kind != dispatch.ProblemGEMM || q.Desc.Shape.In != plan.DtypeFP32 {
		return dispatch.KernelChoice{}, fmt.Errorf("layer 4 (vllm cute_dsl.linear): only the fp32-weight bf16x3 router GEMM is lowered (kind %d, input %q)", q.Desc.Kind, q.Desc.Shape.In)
	}
	return dispatch.NewKernelChoice(facts.Instance{Kernel: gate.KernelBF16x3}), nil
}

// Set is the rules. Compose it before rules.Streaming: the Triton row's elementwise problems keep
// the streaming kernel.
func Set() rules.Set {
	return rules.Set{ByRow: map[rules.RowKey]rules.Rule{
		{Library: "vllm-csrc", Variant: "_C_stable_libtorch[other]"}: byKind("_C_stable_libtorch[other]",
			map[dispatch.ProblemKind]facts.KernelID{dispatch.ProblemCollective: norm.KernelLamportARRMS}),
		{Library: "vllm-csrc", Variant: "triton.elementwise[jit]"}: byKind("triton.elementwise[jit]",
			map[dispatch.ProblemKind]facts.KernelID{dispatch.ProblemReduction: norm.KernelRowNorm, dispatch.ProblemElementwise: motifs.KernelStream,
				dispatch.ProblemCopy: motifs.KernelH2D}),
		{Library: "vllm-csrc", Variant: "_C.fp32_router_gemm+dsv3_fused_a_gemm"}: byKind("fp32_router_gemm",
			map[dispatch.ProblemKind]facts.KernelID{dispatch.ProblemGEMM: gate.KernelFP32Router}),
		{Library: "vllm-csrc", Variant: "cute_dsl.linear[jit]"}: bf16x3,
		{Library: "flashinfer", Variant: "top_k_top_p_sampling_from_logits"}: byKind("top_k_top_p_sampling_from_logits",
			map[dispatch.ProblemKind]facts.KernelID{dispatch.ProblemReduction: sampling.KernelTopKTopP}),
	}}
}
