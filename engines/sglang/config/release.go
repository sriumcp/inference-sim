// Original to blis-sglang. EXPERIMENTAL (DESIGN_R4 §2, Layer 6: a run of an older release).

package config

import (
	"fmt"
	"slices"
	"sort"
	"strings"
)

// BuildKey is the engine block's key that names the SGLang release whose layers a pool runs, for a comparison with a run
// of that release. Without it the pool runs the pin. It selects kernels of the layered forward alone: the settings are
// resolved, and the requests scheduled, as the pin does. It is not a ServerArgs field and never reaches their resolution.
const BuildKey = "sglang_build"

// Release is what a named release runs where the pin runs something else. The zero value is the pin.
type Release struct {
	// SplitDeltaNet: Qwen3.5's gated delta net projects query-key-value, z, b and a one by one, with no fused split,
	// and its attention gates the output with a chunk, a sigmoid and a product; the pin projects them in two and fuses
	// the rest (models/qwen3_5.py:252-299, 606-640@v0.5.9; _forward_input_proj@v0.5.10).
	SplitDeltaNet bool
	// IndexedStateCommit: a verify's accepted recurrent states are copied into the live ones with PyTorch's advanced indexing,
	// a gather and a put that address every element on their own; v0.5.10 fuses them into one Triton kernel a buffer
	// (update_mamba_state_after_mtp_verify, layers/attention/hybrid_linear_attn_backend.py:1695-1759@v0.5.9, :931@v0.5.10).
	IndexedStateCommit bool
	// NoGemmaFusion: GemmaRMSNorm has no forward_with_allreduce_fusion, so every all-reduce of a model normalized with
	// it stands apart from the norm (layers/layernorm.py:402@v0.5.9, :584@v0.5.10).
	NoGemmaFusion bool
	// SlowMaskedVerify: a speculative verify passes its whole mask to FlashInfer (custom_mask, model_runner's EAGLE verify),
	// whose kernel for it reads one mask byte a score; FlashInfer 0.6.16 (SGLang v0.5.18) rewrote that kernel.
	SlowMaskedVerify bool
	// WideDeepGEMM: on Blackwell the block-FP8 linears run the DeepGEMM bundled in the sglang-kernel wheel, whose tiles have at
	// least 128 rows (deep_gemm/include/deep_gemm/impls/sm100_fp8_gemm_1d1d.cuh, "Invalid block M"). SGLang v0.5.12 requires
	// sgl-deep-gemm 0.1.0 instead, which has tiles of 32 rows for steps of at most 32 tokens.
	WideDeepGEMM bool
	// SplitIndexScale: the sparse-attention indexer scales its head weights in two launches, an eager product with the
	// queries' scale and one with the softmax scale (layers/attention/nsa/nsa_indexer.py:1138@v0.5.11); v0.5.12 compiles them
	// into one (_apply_q_scale_and_softmax_scale).
	SplitIndexScale bool
	// NoWholeGLMPrefill: on Blackwell a GLM-5 prefill reads the chosen cache rows however short its requests are
	// (SGLANG_NSA_PREFILL_DENSE_ATTN_KV_LEN_THRESHOLD set to 0, server_args.py:1516@v0.5.10, :1796@v0.5.12); v0.5.13 sets the
	// threshold to the model's index_topk there as elsewhere (server_args.py:1857@v0.5.13).
	NoWholeGLMPrefill bool
	// SplitQueryKeyNorm: Qwen3.5's attention normalizes the query, normalizes the key, then rotates both and splits the gate,
	// in three launches; v0.5.15 does it in one (fused_qk_gemma_rmsnorm_rope_gate, models/qwen3_5.py forward_prepare_cuda_fused).
	SplitQueryKeyNorm bool
	// SplitDecodeConv: a gated delta net's decode splits its projections and then runs the convolution, in two launches;
	// v0.5.19 does both in one (fused_qkvzba_causal_conv1d_update_contiguous, SGLANG_ENABLE_GDN_DECODE_FUSED_PROJ_CONV).
	SplitDecodeConv bool
	// NoFlashInferPrefill: a gated delta net's prefill never defaults to FlashInfer's chunked delta rule; v0.5.16 defaults
	// to it on Blackwell for chunks of at most 8192 tokens (maybe_set_default_flashinfer_gdn_prefill, linear/gdn_backend.py).
	NoFlashInferPrefill bool
	// NoHopperFlashInferPrefill: that default is Blackwell's alone; v0.5.19 adds Hopper's, for an fp32 state and chunks of at
	// most 32768 tokens (flashinfer_gdn_prefill_default).
	NoHopperFlashInferPrefill bool
	// NoBlackwellFlashInferVerify: FlashInfer's walk over a verify's tokens runs on Hopper alone, and Blackwell's verifies stay
	// on Triton whatever the decode runs; v0.5.13 adds Blackwell's (supports_target_verify, linear/kernels/gdn_flashinfer.py).
	NoBlackwellFlashInferVerify bool
	// AwaitsVerify: the overlap scheduler of a speculating server blocks on the GPU before it prepares the next pass, until
	// the last verify has finished (ScheduleBatch.maybe_wait_verify_done, managers/schedule_batch.py:2175-2270@v0.5.10,
	// :2400-2495@v0.5.12); from v0.5.13 it waits for some attention backends alone (ReadsHostLengths).
	AwaitsVerify bool
	// UncapturedDraftExtend: FlashInfer's attention has no CUDA graph for the pass that extends the drafter over a verify's
	// tokens (supports_cuda_draft_extend_graph, speculative/eagle_worker_v2.py:296@v0.5.10, :313@v0.5.12, :369@v0.5.13), and
	// its eager plan copies the lengths from the GPU, which waits for the verify; v0.5.14 captures the pass (:427-439) and
	// no longer copies (fast_prefill_plan, layers/attention/flashinfer_backend.py:178).
	UncapturedDraftExtend bool
	// SerialDraftWorker: without the overlap scheduler a drafting server runs EAGLEWorker, whose host works between the passes
	// of one step and walks every request's accepted tokens (speculative/eagle_worker.py:278-337, spec_info.py:59@v0.5.9);
	// v0.5.13 drops that worker and runs EAGLEWorkerV2 with and without overlap.
	SerialDraftWorker bool
	// WholePromptTokenizer: the frontend tokenizes the whole prompt of every request, a conversation's earlier messages
	// included. v0.5.23 caches each message's tokens (parallel_prompt_encode.py).
	WholePromptTokenizer bool
	// SerialPromptTokenizer: one thread tokenizes a long prompt from end to end; v0.5.22 cuts it into pieces that the
	// tokenizer's threads encode at once (entrypoints/openai/parallel_prompt_encode.py; frontend.EncodesInPieces).
	SerialPromptTokenizer bool
	// SecondTokenizerPass: a chat request to a multimodal model is tokenized by the chat endpoint, which then sends the text,
	// so the tokenizer manager tokenizes the whole prompt again (_build_prompt_kwargs, entrypoints/openai/serving_chat.py:1127-1155,
	// managers/tokenizer_manager.py:1098@v0.5.21); v0.5.22 sends the token ids of a text-only prompt (_can_reuse_text_only_prompt_ids).
	SecondTokenizerPass bool
	// TritonDraftExperts: a drafter whose target runs its experts on FlashInfer's TRT-LLM kernels gets the runner "auto"
	// (server_args.py _handle_speculative_decoding, "avoid using trtllm_moe for speculative decoding", v0.5.8 to v0.5.11),
	// which is Triton's without an all-to-all (layers/quantization/fp8.py create_moe_runner); v0.5.12 gives it the target's.
	TritonDraftExperts bool
	// PadsAllHeads: DeepSeek-V4's attention pads a rank's query heads to FlashMLA's 128 whenever the heads are split over
	// ranks (layers/attention/deepseek_v4_backend.py@v0.5.12); v0.5.14 pads 64 or fewer to 64.
	PadsAllHeads bool
	// CutlassFP4Linears: the 4-bit linears run FlashInfer's CUTLASS build; v0.5.12 puts the CuTe DSL one first on Blackwell
	// (layers/quantization/fp4_utils.py, backend "auto").
	CutlassFP4Linears bool
	// OneCTATopK: DeepSeek sparse attention picks a row's 2,048 cache rows in one CTA (fast_topk_transform_fused), whose time
	// grows with the context; v0.5.15 runs DeepSeek-V4's top-k on decodes and verifies, a cluster of CTAs a row, and v0.5.19 on
	// prefills (OneCTAPrefillTopK; layers/attention/dsa/dsa_topk_backend.py topk_transform).
	OneCTATopK, OneCTAPrefillTopK bool
	// AllReduceBuild names the custom all-reduce of a release that runs another than the pin's (kernels/dispatch
	// customAR): the wheel's to v0.5.11, then the JIT one with the thresholds of v0.5.12 and of v0.5.16.
	AllReduceBuild string
	// LaunchShare is the time the device takes to start one launch under the release's image, as a share of the kernel
	// timings' (plan.HostPlan.LaunchShare). It is fitted, not read from source (launchShare).
	LaunchShare float64
	// LengthsOnGPU are the attention backends that take a step's sequence lengths from the GPU, by the names of
	// attention_backend. For any other, the overlap scheduler of a speculating server copies the lengths to the host before
	// it prepares a step, and so waits until the last verify has published them (decide_needs_cpu_seq_lens and
	// FutureMap.resolve_seq_lens_cpu, managers/overlap_utils.py:26-51, 515-567@v0.5.19).
	LengthsOnGPU []string
}

// releases are the named releases. v0.5.3 to v0.5.7 state what v0.5.8 does: their images hold the same CUDA 12.9 and sgl-kernel
// wheels older than its own (docker/Dockerfile, python/pyproject.toml), and each later repair is absent from them.
var releases = map[string]Release{
	"v0.5.3":  beforeV15(Release{CutlassFP4Linears: true, SerialDraftWorker: true, AwaitsVerify: true, UncapturedDraftExtend: true, NoBlackwellFlashInferVerify: true, SplitDeltaNet: true, IndexedStateCommit: true, NoGemmaFusion: true, WideDeepGEMM: true, SplitIndexScale: true, TritonDraftExperts: true}),
	"v0.5.5":  beforeV15(Release{CutlassFP4Linears: true, SerialDraftWorker: true, AwaitsVerify: true, UncapturedDraftExtend: true, NoBlackwellFlashInferVerify: true, SplitDeltaNet: true, IndexedStateCommit: true, NoGemmaFusion: true, WideDeepGEMM: true, SplitIndexScale: true, TritonDraftExperts: true}),
	"v0.5.6":  beforeV15(Release{CutlassFP4Linears: true, SerialDraftWorker: true, AwaitsVerify: true, UncapturedDraftExtend: true, NoBlackwellFlashInferVerify: true, SplitDeltaNet: true, IndexedStateCommit: true, NoGemmaFusion: true, WideDeepGEMM: true, SplitIndexScale: true, TritonDraftExperts: true}),
	"v0.5.7":  beforeV15(Release{CutlassFP4Linears: true, SerialDraftWorker: true, AwaitsVerify: true, UncapturedDraftExtend: true, NoBlackwellFlashInferVerify: true, SplitDeltaNet: true, IndexedStateCommit: true, NoGemmaFusion: true, WideDeepGEMM: true, SplitIndexScale: true, TritonDraftExperts: true}),
	"v0.5.8":  beforeV15(Release{CutlassFP4Linears: true, SerialDraftWorker: true, AwaitsVerify: true, UncapturedDraftExtend: true, NoBlackwellFlashInferVerify: true, SplitDeltaNet: true, IndexedStateCommit: true, NoGemmaFusion: true, WideDeepGEMM: true, SplitIndexScale: true, TritonDraftExperts: true}),
	"v0.5.9":  beforeV15(Release{CutlassFP4Linears: true, SerialDraftWorker: true, AwaitsVerify: true, UncapturedDraftExtend: true, NoBlackwellFlashInferVerify: true, SplitDeltaNet: true, IndexedStateCommit: true, NoGemmaFusion: true, WideDeepGEMM: true, SplitIndexScale: true, TritonDraftExperts: true}),
	"v0.5.10": beforeV15(Release{CutlassFP4Linears: true, SerialDraftWorker: true, AwaitsVerify: true, UncapturedDraftExtend: true, NoBlackwellFlashInferVerify: true, WideDeepGEMM: true, SplitIndexScale: true, TritonDraftExperts: true, NoWholeGLMPrefill: true}),
	"v0.5.11": beforeV15(Release{CutlassFP4Linears: true, PadsAllHeads: true, SerialDraftWorker: true, AwaitsVerify: true, UncapturedDraftExtend: true, NoBlackwellFlashInferVerify: true, WideDeepGEMM: true, SplitIndexScale: true, TritonDraftExperts: true, NoWholeGLMPrefill: true}),
	"v0.5.12": beforeV15(Release{PadsAllHeads: true, SerialDraftWorker: true, AwaitsVerify: true, UncapturedDraftExtend: true, NoBlackwellFlashInferVerify: true, NoWholeGLMPrefill: true}),
	"v0.5.13": beforeV15(Release{PadsAllHeads: true, UncapturedDraftExtend: true}),
	"v0.5.14": beforeV15(Release{}),
	"v0.5.15": beforeV19(Release{SlowMaskedVerify: true, NoFlashInferPrefill: true}),
	"v0.5.16": beforeV19(Release{SlowMaskedVerify: true}),
	"v0.5.17": beforeV19(Release{SlowMaskedVerify: true}),
	"v0.5.18": beforeV19(Release{}),
	"v0.5.19": {WholePromptTokenizer: true, SecondTokenizerPass: true, SerialPromptTokenizer: true},
	"v0.5.20": {WholePromptTokenizer: true, SecondTokenizerPass: true, SerialPromptTokenizer: true},
	"v0.5.21": {WholePromptTokenizer: true, SecondTokenizerPass: true, SerialPromptTokenizer: true},
	"v0.5.22": {WholePromptTokenizer: true},
}

// The all-reduce builds a release's rows name.
const (
	AllReduceWheel = "sgl-kernel-custom-ar"
	AllReduceV12   = "jit-ar-v0.5.12"
	AllReduceV16   = "jit-ar-v0.5.16"
)

// allReduceBuilds is each release's all-reduce where it is not the pin's (dispatch_custom_allreduce,
// distributed/device_communicators/custom_all_reduce.py; v0.5.12 turns SGLANG_OPT_USE_CUSTOM_ALL_REDUCE_V2 on).
var allReduceBuilds = map[string]string{
	"v0.5.3": AllReduceWheel, "v0.5.5": AllReduceWheel, "v0.5.6": AllReduceWheel, "v0.5.7": AllReduceWheel,
	"v0.5.8": AllReduceWheel, "v0.5.9": AllReduceWheel, "v0.5.10": AllReduceWheel, "v0.5.11": AllReduceWheel,
	"v0.5.12": AllReduceV12, "v0.5.13": AllReduceV12, "v0.5.14": AllReduceV12, "v0.5.15": AllReduceV12,
	"v0.5.16": AllReduceV16, "v0.5.17": AllReduceV16, "v0.5.18": AllReduceV16, "v0.5.19": AllReduceV16,
	"v0.5.20": AllReduceV16, "v0.5.21": AllReduceV16, "v0.5.22": AllReduceV16,
}

// launchShare is each release's launch time as a share of the kernel timings', which were taken on images of CUDA 13.0 and
// PyTorch 2.11. The images to v0.5.10 hold CUDA 12.9 and PyTorch 2.9. A SMALL REFIT: one number for each of four groups of
// releases, the median that closes the time per token of 161 light runs of Qwen3.5 (at most 8 clients, no speculation);
// DeepSeek-R1's and GLM-5's runs took no part (e2e/PREREG4.md, amendment ZZ).
func launchShare(name string) float64 {
	switch name {
	case "v0.5.3", "v0.5.5", "v0.5.6", "v0.5.7", "v0.5.8", "v0.5.9", "v0.5.10":
		return 1.27
	case "v0.5.11", "v0.5.12", "v0.5.13":
		return 1
	case "v0.5.14", "v0.5.15":
		return 0.89
	}
	return 0.68
}

// lengthsOnGPU is each release's list: the backend classes of layers/attention/ that state needs_cpu_seq_lens = False.
// Before v0.5.13 the scheduler waits whatever the backend (Release.AwaitsVerify).
func lengthsOnGPU(name string) []string {
	switch name {
	case "v0.5.3", "v0.5.5", "v0.5.6", "v0.5.7", "v0.5.8", "v0.5.9", "v0.5.10", "v0.5.11", "v0.5.12":
		return nil
	case "v0.5.13":
		return []string{"triton", "trtllm_mla"}
	case "v0.5.14":
		return []string{"triton", "trtllm_mla", "trtllm_mha"}
	case "v0.5.15":
		return []string{"triton", "trtllm_mla", "trtllm_mha", "dsa"}
	}
	return []string{"triton", "trtllm_mla", "trtllm_mha", "dsa", "cutedsl_mla", "flashmla", "fa3", "fa4", "hpc_ops", "dsv4"}
}

// ReadsHostLengths is whether an attention backend makes the release's scheduler wait for each verify's lengths.
func (r Release) ReadsHostLengths(backend string) bool {
	return !slices.Contains(r.LengthsOnGPU, backend)
}

// beforeV19 is r with what v0.5.19, v0.5.22 and v0.5.23 changed, and beforeV15 with what v0.5.15 to v0.5.18 changed too.
func beforeV19(r Release) Release {
	r.SplitDecodeConv, r.NoHopperFlashInferPrefill, r.WholePromptTokenizer, r.SecondTokenizerPass = true, true, true, true
	r.OneCTAPrefillTopK, r.SerialPromptTokenizer = true, true
	return r
}

func beforeV15(r Release) Release {
	r.SplitQueryKeyNorm, r.NoFlashInferPrefill, r.SlowMaskedVerify, r.OneCTATopK = true, true, true, true
	return beforeV19(r)
}

// ReleaseOf is the named release's differences.
func ReleaseOf(name string) (Release, error) {
	if name == "" {
		return Release{LaunchShare: launchShare(name), LengthsOnGPU: lengthsOnGPU(name)}, nil
	}
	r, ok := releases[name]
	r.AllReduceBuild, r.LaunchShare, r.LengthsOnGPU = allReduceBuilds[name], launchShare(name), lengthsOnGPU(name)
	if !ok {
		known := make([]string, 0, len(releases))
		for k := range releases {
			known = append(known, k)
		}
		sort.Strings(known)
		return r, fmt.Errorf("%s %q is not a release this build models beside its pin; known: %s (unset runs the pin)", BuildKey, name, strings.Join(known, ", "))
	}
	return r, nil
}
