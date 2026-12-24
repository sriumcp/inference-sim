// Original to blis-sglang. EXPERIMENTAL (substrate/registry/experiments/invariance/DESIGN_R4.md §2, Layer 4).

package dispatch

import (
	"fmt"

	"github.com/inference-sim/inference-sim/substrate/kernel/layered/dispatch"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/dispatch/rules"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/dispatch/trt"
	mm "github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/mla"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/motifs"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/norm"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/sampling"
)

// The rows SGLang's rules answer (engines/sglang/kernel_impls_layered.json).
var (
	RowFA3      = rules.RowKey{Library: "sgl-flash-attn3", Variant: "flash_attn_varlen_func"}
	RowCublas   = rules.RowKey{Library: "cublas", Variant: "cublasLtMatmul[precompiled]"}
	RowTritonEW = rules.RowKey{Library: "sglang", Variant: "triton.elementwise[jit]"}
	// FlashInfer's TRT-LLM generated kernels on compute capability 10 (attention_backend trtllm_mha, moe_runner_backend
	// flashinfer_trtllm).
	RowTRTAttention = rules.RowKey{Library: "flashinfer-cubin", Variant: "trtllm_fmha"}
	RowTRTExperts   = rules.RowKey{Library: "flashinfer-cubin", Variant: "trtllm_fused_moe"}
	RowSampling     = rules.RowKey{Library: "flashinfer", Variant: "sampling[jit]"}
)

// byKind is a row whose problem kind names its rule.
func byKind(row string, m map[dispatch.ProblemKind]rules.Rule) rules.Rule {
	return func(q *dispatch.Query, env dispatch.Env) (dispatch.KernelChoice, error) {
		r, ok := m[q.Desc.Kind]
		if !ok {
			return dispatch.KernelChoice{}, fmt.Errorf("layer 4 (sglang %s): problem kind %d has no kernel on this row", row, q.Desc.Kind)
		}
		return r(q, env)
	}
}

// Set is SGLang's rules. nccl is the rule of what pynccl runs at the release's NCCL (2.31.2); the
// engine composes Set ahead of the NCCL and cuBLAS sets and the streaming rule.
func Set(nccl rules.Rule) rules.Set {
	kvStore := mlaGuard(rules.Fixed(mm.KernelKVStore), rules.Fixed(motifs.KernelStream))
	return rules.Set{ByRow: map[rules.RowKey]rules.Rule{
		RowFA3:          mlaGuard(mlaAttention, fa3GQA),
		RowRecurrent:    mamba2,
		RowTRTAttention: trt.Attention,
		RowTRTExperts:   trt.Experts,
		RowFICutlass:    ficutlass,
		RowCublas:       cublasRule(),
		RowARFusion:     AllReduce(true, nccl),
		RowJIT: byKind("jit.csrc[jit]", map[dispatch.ProblemKind]rules.Rule{
			dispatch.ProblemCollective:  AllReduce(false, nccl),
			dispatch.ProblemGroupedGEMM: marlin,
			dispatch.ProblemReduction:   routing,
			dispatch.ProblemScan:        routing,
			dispatch.ProblemElementwise: kvStore,
			dispatch.ProblemCopy:        rules.Fixed(motifs.KernelH2D),
		}),
		RowTritonEW: byKind("triton.elementwise[jit]", map[dispatch.ProblemKind]rules.Rule{
			dispatch.ProblemReduction:   rules.Fixed(norm.KernelRowNorm),
			dispatch.ProblemElementwise: kvStore,
			dispatch.ProblemCopy:        rules.Fixed(motifs.KernelH2D),
		}),
		RowSampling: byKind("sampling[jit]", map[dispatch.ProblemKind]rules.Rule{
			dispatch.ProblemReduction: rules.Fixed(sampling.KernelTopKTopP),
		}),
	}}
}
