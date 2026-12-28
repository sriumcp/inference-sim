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
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/dispatch/ficutedsl"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/dispatch/rules"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/facts"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/coll"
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

// bf16x3 is the sm90 bf16x3 router GEMM: the cute_dsl.linear[jit] row runs it for fp32 weights
// (gate_linear.py:589-590@3b3ffc97), and FlashInfer's CuTe DSL linear for NVFP4 and MXFP8 weights on compute capability 10; no
// other linear on that row is lowered. The row's version is the FlashInfer release a build runs (engineconfig.Runs.FlashInfer), or
// the pin's.
// Every product of FlashInfer's is a dependent launch, CUTLASS's too (include/flashinfer/gemm/*_gemm_template_sm100.h
// enablePDL), but only behind a kernel that triggers it: FlashInfer's MXFP8 quantizer does, and vLLM's own NVFP4 one from
// v0.28.0 (nvfp4_quant_kernels.cu); the builds before it state FlashInfer 0.6.16 or older.
// vLLM tunes MXFP8 at start-up and leaves NVFP4 to FlashInfer's own rule (warmup/kernel_warmup.py _flashinfer_autotune_skip_ops).
func bf16x3(q *dispatch.Query, _ dispatch.Env) (dispatch.KernelChoice, error) {
	if q.Desc.Kind == dispatch.ProblemGEMM && (q.Desc.Shape.In == plan.DtypeNVFP4 || q.Desc.Shape.In == plan.DtypeFP8) {
		b, err := ficutedsl.BuildOf(q.Row.Version)
		if err != nil {
			return dispatch.KernelChoice{}, err
		}
		i := ficutedsl.Choice(&q.Desc.Shape, int64(q.Ctx.SMs), b)
		if i.Algo |= gemm.AlgoLinked; q.Desc.Shape.In == plan.DtypeNVFP4 && !quantizerTriggers(q.Row.Version) {
			i.Algo &^= gemm.AlgoLinked
		}
		return dispatch.NewKernelChoice(i), nil
	}
	if q.Desc.Kind != dispatch.ProblemGEMM || q.Desc.Shape.In != plan.DtypeFP32 {
		return dispatch.KernelChoice{}, fmt.Errorf("layer 4 (vllm cute_dsl.linear): only the fp32-weight bf16x3 router GEMM is lowered (kind %d, input %q)", q.Desc.Kind, q.Desc.Shape.In)
	}
	return dispatch.NewKernelChoice(facts.Instance{Kernel: gate.KernelBF16x3}), nil
}

// quantizerTriggers is whether vLLM's NVFP4 quantizer starts its dependents in the builds that run that FlashInfer release.
func quantizerTriggers(version string) bool {
	return ficutedsl.AtLeast(version, "0.6.17")
}

// Set is the rules. Compose it before rules.Streaming: the Triton row's elementwise problems keep
// the streaming kernel.
func Set() rules.Set {
	return rules.Set{ByRow: map[rules.RowKey]rules.Rule{
		{Library: "vllm-csrc", Variant: "_C_stable_libtorch[other]"}: byKind("_C_stable_libtorch[other]",
			map[dispatch.ProblemKind]facts.KernelID{dispatch.ProblemCollective: norm.KernelLamportARRMS}),
		{Library: "vllm-csrc", Variant: "triton.elementwise[jit]"}: byKind("triton.elementwise[jit]",
			map[dispatch.ProblemKind]facts.KernelID{dispatch.ProblemReduction: norm.KernelRowNorm, dispatch.ProblemElementwise: motifs.KernelStream,
				dispatch.ProblemCopy: motifs.KernelH2D, dispatch.ProblemCollective: coll.KernelTokenPush}),
		{Library: "vllm-csrc", Variant: "_C.fp32_router_gemm+dsv3_fused_a_gemm"}: byKind("fp32_router_gemm",
			map[dispatch.ProblemKind]facts.KernelID{dispatch.ProblemGEMM: gate.KernelFP32Router}),
		{Library: "vllm-csrc", Variant: "cute_dsl.linear[jit]"}: bf16x3,
		{Library: "flashinfer", Variant: "top_k_top_p_sampling_from_logits"}: byKind("top_k_top_p_sampling_from_logits",
			map[dispatch.ProblemKind]facts.KernelID{dispatch.ProblemReduction: sampling.KernelTopKTopP}),
	}}
}
