// Original to blis-sglang. EXPERIMENTAL (substrate/registry/experiments/invariance/DESIGN_R4.md §2, Layer 4).

package dispatch

import (
	"fmt"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/dispatch"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/dispatch/ficutedsl"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/dispatch/rules"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/dispatch/trt"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/facts"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/csa"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/gate"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/gemm"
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
	RowDeepGEMM     = rules.RowKey{Library: "sgl-deep-gemm", Variant: "fp8_gemm_nt[jit]"}
	RowFP4Linear    = rules.RowKey{Library: "flashinfer", Variant: "gemm[jit]"}
	RowTRTLinear    = rules.RowKey{Library: "flashinfer-cubin", Variant: "trtllm_gemm"}
	// RowBlockwise is SGLang's own CUTLASS build of the block-FP8 linear (fp8_gemm_runner_backend cutlass).
	RowBlockwise = rules.RowKey{Library: "sglang-kernel", Variant: "fp8_blockwise_scaled_mm"}
	// RowTritonMM is the Triton GEMM that kernel falls back to.
	RowTritonMM = rules.RowKey{Library: "sglang", Variant: "triton.gemm[jit]"}
	// RowFIAttention is FlashInfer's paged attention on compute capability 9 (attention_backend flashinfer). Over an fp8 cache
	// with a bf16 query it is a FlashAttention 2 kernel (determine_attention_backend, flashinfer/utils.py@v0.6.11.post1), for
	// which there is no public timing: priced as FlashAttention 3's bf16 kernel reading the smaller cache (flashInferAttention).
	// Its masked form, which verifies ran before FlashInfer 0.6.16, is counted from its compiled code (motifs.MaskedVerify).
	RowFIAttention = rules.RowKey{Library: "flashinfer", Variant: "attention[jit]"}
	// RowTritonAttention is SGLang's Triton attention (attention_backend triton) on compute capability 10.
	RowTritonAttention = rules.RowKey{Library: "sglang", Variant: "triton.attention[jit]"}
	// RowTileLang is the hyper-connections' kernels (kernels/ops/layernorm/mhc.py); every problem on it names its kernel.
	RowTileLang = rules.RowKey{Library: "sglang", Variant: "mhc.tilelang[jit]"}
	// RowFlashMLA is FlashMLA on compute capability 9 (dsa_prefill_backend flashmla_sparse); every problem names its kernel.
	RowFlashMLA = rules.RowKey{Library: "sgl-flash-mla", Variant: "flash_mla"}
	// Qwen3.8's hyper-connection products, pooled-index scores and attention over selected tokens; every problem names its kernel.
	RowHCMix        = rules.RowKey{Library: "sglang", Variant: "hc_mix[jit]"}
	RowPooledScores = rules.RowKey{Library: "sglang", Variant: "qsa.tilelang[jit]"}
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

// fewRows is the two bf16 products SGLang writes for steps of at most 16 tokens, told apart by their output: DeepSeek's small gate
// writes fp32 (dsv3_router_gemm, or tiny_gemm.py after it), the latent projection bf16 (dsv3_fused_a_gemm).
func fewRows(q *dispatch.Query, _ dispatch.Env) (dispatch.KernelChoice, error) {
	if q.Desc.Shape.Out == plan.DtypeBF16 {
		return dispatch.NewKernelChoice(facts.Instance{Kernel: gate.KernelFewRows}), nil
	}
	if q.Desc.Shape.Flags&gate.FlagTiny != 0 {
		return tinyGEMM(q), nil
	}
	return dispatch.NewKernelChoice(facts.Instance{Kernel: gate.KernelFP32Router}), nil
}

// deepGEMM is DeepGEMM's configuration with the scales packed by SGLang's own quantization
// (deepgemm_w8a8_block_fp8_linear_with_fallback, layers/quantization/fp8_utils.py:645-697@v0.5.12: scale_ue8m0,
// column-major and TMA-aligned).
func deepGEMM(q *dispatch.Query, env dispatch.Env) (dispatch.KernelChoice, error) {
	c, err := rules.DeepGEMM(q, env)
	if err != nil {
		return c, err
	}
	i := c.Instance()
	i.Algo |= gemm.AlgoPacked
	if q.Row.Version != WideDeepGEMM && q.Row.Version != SerialDeepGEMM {
		i.Algo |= gemm.AlgoLinked // SGLANG_DEEPGEMM_PDL, on by default (layers/deep_gemm_wrapper/entrypoint.py@v0.5.13)
	}
	return dispatch.NewKernelChoice(i), nil
}

// fp4Linear is FlashInfer's linear over NVFP4 or MXFP8 weights, the only GEMMs its row is lowered for. The row's version is the
// FlashInfer release (config.Release.FlashInferLinears). SGLang keeps FlashInfer's tuner from MXFP8
// (model_executor/runner/flashinfer_autotune.py FLASHINFER_AUTOTUNE_WORKAROUND_SKIPS@v0.5.19).
func fp4Linear(q *dispatch.Query, _ dispatch.Env) (dispatch.KernelChoice, error) {
	if q.Desc.Kind != dispatch.ProblemGEMM || q.Desc.Shape.In != plan.DtypeNVFP4 && q.Desc.Shape.In != plan.DtypeFP8 {
		return dispatch.KernelChoice{}, fmt.Errorf("layer 4 (sglang flashinfer gemm): only the NVFP4 and MXFP8 linears are lowered (kind %d, input %q)", q.Desc.Kind, q.Desc.Shape.In)
	}
	b, err := ficutedsl.BuildOf(q.Row.Version)
	if err != nil {
		return dispatch.KernelChoice{}, err
	}
	if q.Desc.Shape.In == plan.DtypeFP8 {
		return dispatch.NewKernelChoice(ficutedsl.Untuned(&q.Desc.Shape, b)), nil
	}
	if q.Desc.Shape.Flags&gemm.FlagFusedActivation != 0 {
		// SGLang's own kernel chooses by the tokens alone (nvfp4_gemm_swiglu_nvfp4_quant.py@v0.5.16).
		i := facts.Instance{Kernel: gemm.KernelFP4Linear, Tile: [3]uint16{128, 128, 2}, Algo: gemm.AlgoLinked}
		if q.Desc.Shape.M > 128 {
			i.Tile = [3]uint16{256, 128, 1}
		}
		return dispatch.NewKernelChoice(i), nil
	}
	return dispatch.NewKernelChoice(ficutedsl.Choice(&q.Desc.Shape, int64(q.Ctx.SMs), b)), nil
}

// The Blackwell configurations of SGLang's block-FP8 CUTLASS kernel (sm100_fp8_blockwise_dispatch_shape,
// sgl-kernel/csrc/gemm/fp8_blockwise_gemm_kernel.cu@v0.5.12): one SM per tile, 64 token rows up to 128 tokens and 128 above, by
// 128 output columns. A row count that is not a multiple of 4 is padded, inside the same tiles.
const (
	blockwiseRows, blockwiseFewRows, blockwiseFew = 128, 64, 128
	blockwiseCols                                 = 128
)

// blockwise is SGLang's rule for that kernel on compute capability 10.
func blockwise(q *dispatch.Query, _ dispatch.Env) (dispatch.KernelChoice, error) {
	s := &q.Desc.Shape
	if q.Desc.Kind != dispatch.ProblemGEMM || s.In != plan.DtypeFP8 {
		return dispatch.KernelChoice{}, fmt.Errorf("layer 4 (sglang fp8_blockwise_scaled_mm): only the block-FP8 linear is lowered (kind %d, input %q)", q.Desc.Kind, s.In)
	}
	rows := uint16(blockwiseRows)
	if s.M <= blockwiseFew {
		rows = blockwiseFewRows
	}
	return dispatch.NewKernelChoice(facts.Instance{Kernel: gemm.KernelFP8Blockwise,
		Tile: [3]uint16{rows, blockwiseCols, gemm.FP8BK}, Algo: gemm.ScaledMMAlgo(1, 1, false)}), nil
}

// tritonFP8 is the block-FP8 GEMM of SGLang's Triton row, the only one lowered there.
func tritonFP8(q *dispatch.Query, _ dispatch.Env) (dispatch.KernelChoice, error) {
	if q.Desc.Kind != dispatch.ProblemGEMM || q.Desc.Shape.In != plan.DtypeFP8 {
		return dispatch.KernelChoice{}, fmt.Errorf("layer 4 (sglang triton.gemm): only the block-FP8 linear is lowered (kind %d, input %q)", q.Desc.Kind, q.Desc.Shape.In)
	}
	return dispatch.NewKernelChoice(facts.Instance{Kernel: gemm.KernelTritonFP8}), nil
}

// tagged answers a problem that names its own kernel (motif/csa Tag: the sparse attention's logits, top-k and attention over
// chosen rows) and passes any other to next, an attention over a sliding window among them, whose window fills the name's bits.
func tagged(next rules.Rule) rules.Rule {
	return func(q *dispatch.Query, env dispatch.Env) (dispatch.KernelChoice, error) {
		windowed := q.Desc.Kind == dispatch.ProblemAttention && q.Desc.Shape.Flags&motifs.FlagWindowed != 0
		if k, ok := csa.KernelOf(q.Desc.Shape.Flags); ok && !windowed {
			return dispatch.NewKernelChoice(facts.Instance{Kernel: k}), nil
		}
		return next(q, env)
	}
}

// untagged refuses a problem that names no kernel, on a row whose kernels are all named.
func untagged(q *dispatch.Query, _ dispatch.Env) (dispatch.KernelChoice, error) {
	return dispatch.KernelChoice{}, fmt.Errorf("layer 4 (sglang): problem kind %d names no kernel, and this row's kernels are all named", q.Desc.Kind)
}

// groupQuantOr answers the block-FP8 linears' activation quantization (bf16 in, fp8 out) with its kernel and any other
// elementwise problem with other.
func groupQuantOr(other rules.Rule) rules.Rule {
	return func(q *dispatch.Query, env dispatch.Env) (dispatch.KernelChoice, error) {
		if s := &q.Desc.Shape; s.In == plan.DtypeBF16 && s.Out == plan.DtypeFP8 {
			return dispatch.NewKernelChoice(facts.Instance{Kernel: gemm.KernelFP8GroupQuant}), nil
		}
		return other(q, env)
	}
}

// latentElementwise is an elementwise launch of the latent attention: the cache write, whose rows have an element size
// (Shape.K), or an auxiliary of the chunked prefill (the gather and the merge of states).
func latentElementwise(q *dispatch.Query, _ dispatch.Env) (dispatch.KernelChoice, error) {
	k := mm.KernelKVStore
	if q.Desc.Shape.K == 0 {
		k = mm.KernelElementwise
	}
	return dispatch.NewKernelChoice(facts.Instance{Kernel: k}), nil
}

// Set is SGLang's rules. nccl is the rule of what pynccl runs at the release's NCCL (2.31.2); the
// engine composes Set ahead of the NCCL and cuBLAS sets and the streaming rule.
func Set(nccl rules.Rule) rules.Set {
	// The compressors, the index's queries and the metadata of compressed sparse attention name their kernels.
	kvStore := tagged(groupQuantOr(mlaGuard(latentElementwise, rules.Fixed(motifs.KernelStream))))
	return rules.Set{ByRow: map[rules.RowKey]rules.Rule{
		RowFA3:             mlaGuard(mlaAttention, fa3GQA),
		RowRecurrent:       mamba2,
		RowDeepGEMM:        tagged(deepGEMM),
		RowFP4Linear:       fp4Linear,
		RowTRTLinear:       trt.Linear,
		RowBlockwise:       blockwise,
		RowTritonMM:        tritonFP8,
		RowTRTAttention:    tagged(trt.Attention),
		RowTRTExperts:      trt.Experts,
		RowFICutlass:       ficutlass,
		RowSymm:            symmetric,
		RowFA4:             fa4,
		RowTritonMoE:       tritonMoE,
		RowTritonAttention: tagged(tritonAttention), // the attention over selected tokens names its kernel
		RowFIAttention:     mlaGuard(plannedMLA, flashInferAttention),
		RowCublas:          cublasRule(),
		RowARFusion:        AllReduce(true, nccl),
		RowHPCOps:          hpcOps,
		RowAten: byKind("at", map[dispatch.ProblemKind]rules.Rule{
			dispatch.ProblemElementwise: rules.Fixed(motifs.KernelStream),
			dispatch.ProblemCopy:        rules.Fixed(motifs.KernelH2D),
			dispatch.ProblemNone:        rules.Fixed(motifs.KernelHost),
			dispatch.ProblemReduction:   rules.Fixed(gate.KernelRowTopK), // torch.topk over a gate's scores
		}),
		RowJIT: byKind("jit.csrc[jit]", map[dispatch.ProblemKind]rules.Rule{
			dispatch.ProblemCollective:  AllReduce(false, nccl),
			dispatch.ProblemGroupedGEMM: marlin,
			dispatch.ProblemGEMM:        fewRows,
			dispatch.ProblemReduction:   tagged(routing),
			dispatch.ProblemAttention:   tagged(untagged), // MiniMax-M3's block-sparse attention, whose problems name their kernels
			dispatch.ProblemScan:        tritonRouting(routing),
			dispatch.ProblemElementwise: kvStore,
			dispatch.ProblemCopy:        rules.Fixed(motifs.KernelH2D),
		}),
		RowTritonEW: byKind("triton.elementwise[jit]", map[dispatch.ProblemKind]rules.Rule{
			dispatch.ProblemReduction:   tagged(rules.Fixed(norm.KernelRowNorm)),
			dispatch.ProblemElementwise: kvStore,
			dispatch.ProblemScan:        tagged(untagged), // a sparse prefill's index lists
			dispatch.ProblemCopy:        rules.Fixed(motifs.KernelH2D),
		}),
		RowTileLang:     tagged(rules.Fixed(motifs.KernelStream)),
		RowFlashMLA:     tagged(rules.Fixed(motifs.KernelStream)),
		RowHCMix:        tagged(rules.Fixed(motifs.KernelStream)),
		RowPooledScores: tagged(rules.Fixed(motifs.KernelStream)),
		RowGroupedDeepGEMM: byKind("m_grouped_fp8_gemm[jit]", map[dispatch.ProblemKind]rules.Rule{
			dispatch.ProblemGroupedGEMM: groupedDeepGEMM,
			dispatch.ProblemElementwise: rules.Fixed(motifs.KernelStream), // the scales' transpose
		}),
		RowSparseTileLang: sparseTileLang,
		RowSampling: byKind("sampling[jit]", map[dispatch.ProblemKind]rules.Rule{
			dispatch.ProblemReduction: rules.Fixed(sampling.KernelTopKTopP),
		}),
	}}
}
