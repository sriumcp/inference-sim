// Original to blis-sglang. EXPERIMENTAL (DESIGN_R4 §2, Layer 6: a run of an older release).

package config

import (
	"fmt"
	"slices"
	"strings"
	"time"
)

// BuildKey is the engine block's key that names the SGLang release whose layers a pool runs, for a comparison with a run
// of that release. Without it the pool runs the pin. It selects kernels of the layered forward alone: the settings are
// resolved, and the requests scheduled, as the pin does. It is not a ServerArgs field and never reaches their resolution.
const BuildKey = "sglang_build"

// Release is what a release runs (ReleaseOf). Each bool is something the pin does not do.
type Release struct {
	// Name is the name the release was asked for by; empty is the pin.
	Name string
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
	// NoPrefillGraph: a launch that does not ask for prefill graphs has none (enable_piecewise_cuda_graph is False,
	// server_args.py:604@v0.5.9); NoDraftPrefillGraph: nor has one that speculates (_handle_piecewise_cuda_graph's rule 2,
	// :1088@v0.5.10). v0.5.11 drops the rule and captures the graphs, but with no hidden states, and an EAGLE prefill asks for
	// them all, so none runs (PiecewiseCudaGraphRunner.can_run); v0.5.15's breakable graphs hold them.
	NoPrefillGraph, NoDraftPrefillGraph bool
	// MLAPrefillGraph is the most tokens a latent-attention model's prefill graphs capture where no argument says so: 2,048
	// to v0.5.22 (server_args.py:1514-1521@v0.5.12, arg_groups/memory_hook.py:240@v0.5.22), 8,192 from v0.5.23 (:238). A
	// longer prefill runs without a graph, and so multi-head.
	MLAPrefillGraph int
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
	// SerialQuantizer: the 8-bit quantizer is sgl_kernel's, which reads TRTLLM_ENABLE_PDL, unset; v0.5.16 compiles its own, a
	// dependent launch (jit_kernel/per_token_group_quant_8bit.py).
	SerialQuantizer bool
	// SerialFP4Quantizer: the NVFP4 quantizer is SGLang's own (sgl_kernel, then jit_kernel/nvfp4.py scaled_fp4_quant), neither a
	// dependent launch nor a trigger; v0.5.12 takes FlashInfer's, which is both (layers/quantization/fp4_utils.py).
	SerialFP4Quantizer bool
	// SerialLatentDecode: the latent decode is launched with enable_pdl=False (layers/attention/trtllm_mla_backend.py:690@v0.5.16);
	// v0.5.17 makes it a dependent launch behind the cache write (:864).
	SerialLatentDecode bool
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
	// FlashInferLinears is the FlashInfer release whose 4-bit linears a release runs, by the names of ficutedsl.BuildOf: its CUTLASS
	// build up to v0.5.11; v0.5.12 puts the CuTe DSL one first on Blackwell, and FlashInfer changed its tile rule in the versions
	// v0.5.16 and v0.5.18 require (python/pyproject.toml).
	FlashInferLinears string
	// SmallProducts names the bf16 products of few tokens a release runs on kernels of its own on Blackwell
	// (layers/quantization/unquant.py; kernels/dispatch bf16Products): none up to v0.5.15; v0.5.16 has the tiled kernel
	// where --bf16-gemm-backend asks for it, and cuBLAS under auto; v0.5.17 takes it under auto and for more shapes, v0.5.19
	// the split and the direct ones, v0.5.20 more split shapes, v0.5.23 Muse Spark's
	// on a third kernel, and v1.0.0 runs that kernel for every product of up to 16 tokens in a captured pass.
	SmallProducts string
	// CopiesExpertScales: the block scales of the experts' activations are copied to one row a block after the quantizer;
	// v0.5.14's quantizer writes them so (moe_runner/flashinfer_trtllm.py a_sf_t).
	CopiesExpertScales bool
	// CastsRoutingScores and CastsRoutingBias: DeepSeek's routing on FlashInfer's experts takes the scores in fp32, from a bf16
	// gate, and the bias in bf16, from the fp32 one FP8 weights load (moe_runner/flashinfer_trtllm.py). RoutesApart: FlashInfer
	// up to 0.6.7 routes them in two launches.
	CastsRoutingScores, CastsRoutingBias, RoutesApart bool
	// OneShapeFewRows: the kernel for a bf16 latent projection of at most 16 tokens takes DeepSeek-V3's shape alone; v0.5.15 takes
	// any width of whole tiles (models/deepseek_v2.py use_min_latency_fused_a_gemm).
	OneShapeFewRows bool
	// ActivatesApart: an NVFP4 shared expert multiplies its gates and quantizes the result in launches of their own; on Blackwell
	// v0.5.13 does both in the up product (SGLANG_ENABLE_NVFP4_GEMM_SWIGLU_FUSION).
	ActivatesApart bool
	// AddsSharedApart: the shared expert's output joins that of NVFP4 experts on FlashInfer's kernels in a launch of its own; v0.5.18
	// adds it in the experts' last reduction in decode graphs (SGLANG_ENABLE_MOE_DEFERRED_FINALIZE), v0.5.21 up to 192 tokens
	// (SGLANG_MOE_DEFERRED_FINALIZE_MAX_TOKENS; AddsSharedAtAnySize before it).
	AddsSharedApart, AddsSharedAtAnySize bool
	// TunesPowersOfTwo: FlashInfer's autotuner times the experts at powers of two and a step runs the one below its tokens
	// (0.6.8.post1); v0.5.12 takes 0.6.11.post1, with a finer list and the one above. NoRoutedTuning: it leaves the routed
	// entry point out (_should_run_flashinfer_autotune), and NoDraftTuning a drafter's own formats (v0.5.15 adds a run for them,
	// runner/flashinfer_autotune.py for_speculative_draft).
	TunesPowersOfTwo, NoRoutedTuning, NoDraftTuning bool
	// SerialDeepGEMM: DeepGEMM's products wait for the quantization before them to end; v0.5.13 turns its dependent launches on
	// (environ.py SGLANG_DEEPGEMM_PDL).
	SerialDeepGEMM bool
	// SerialTriton: the Triton kernels of Qwen3.5's gated norm and of the sum of its shared and routed experts are launched when
	// the kernel before them ends; v0.5.14 makes them dependent launches (fla/layernorm_gated.py, layers/elementwise.py launch_pdl).
	SerialTriton bool
	// GathersEachGroup: TensorRT-LLM's decode attention over groups by length (SGLANG_TRTLLM_MHA_DECODE_SEQ_LEN_SPLITS) sorts the
	// lengths in every layer, and each group gathers its query, page table and lengths and puts its output back in launches of
	// its own; v1.0.0 sorts once a step, and gathers and puts back once a layer (trtllm_mha_decode_groups.py).
	GathersEachGroup bool
	// OneCTATopK: DeepSeek sparse attention picks a row's 2,048 cache rows in one CTA (fast_topk_transform_fused), whose time
	// grows with the context; v0.5.15 runs DeepSeek-V4's top-k on decodes and verifies, a cluster of CTAs a row, and v0.5.19 on
	// prefills (OneCTAPrefillTopK; layers/attention/dsa/dsa_topk_backend.py topk_transform).
	OneCTATopK, OneCTAPrefillTopK bool
	// ScoresRowsApart: the sparse attention's index scores each row of a verify on its own, reading the keys again for each;
	// on Blackwell v0.5.13 hands DeepGEMM a request's rows together (layers/attention/nsa/nsa_indexer.py use_dg_native).
	// ScoresKeysInPairs: DeepGEMM's Blackwell kernel for it is the first one (impls/sm100_fp8_paged_mqa_logits.cuh); v0.5.16
	// requires sgl-deep-gemm 0.1.4.post1, whose kernel reads longer splits of the keys ahead, for as many rows as fill a tile
	// (impls/sm100_mqa_logits.cuh).
	ScoresRowsApart, ScoresKeysInPairs bool
	// SettlesEagerly: after a verify the worker accepts its tokens, commits them and builds the drafter's next inputs with one
	// eager torch operator after another (speculative/eagle_worker_common.py run_eagle_verify, eagle_worker_v2.py
	// _draft_extend_for_decode); v0.5.22 does so in fused kernels, which the plan states (kernels/ops/speculative/eagle.py
	// prepare_verify_commit_outputs).
	SettlesEagerly bool
	// FewTokenGate is what the DeepSeek family's gate, and from v0.5.22 MiniMax M3's (M3WholeGate: before it), runs at up to 16
	// tokens: DeepSeek's own kernel at the width it is written for (GateOneWidth), from v0.5.20 a product for most widths
	// (GateTiny, kernels/ops/gemm/tiny_gemm.py), and from v1.0.0 that with a form on mma.sync beside it (GateTinyTensor).
	FewTokenGate string
	M3WholeGate  bool

	// M3FinalizesApart: MiniMax M3's experts sum each token's rows, and the shared expert's row is added, in launches of their
	// own; v0.5.23 runs both in the all-reduce behind them where that is one kernel (layer_boundary/fusions/custom_all_reduce_fusion.py).
	M3FinalizesApart bool

	// MuseNormsApart: Muse Spark gathers the way back up from its experts and norms it in two launches; v0.5.23 does both in one
	// (kernels/ops/communication/muse_spark_all_gather_norm_residual.py).
	MuseNormsApart bool

	// SizesPoolsBeforeDraft: the target's worker sizes and allocates the cache as it starts, before the drafter's weights load
	// (Scheduler.init_model_worker, ModelRunner.initialize@v0.5.13); v0.5.14 loads both first (init_memory_pools).
	SizesPoolsBeforeDraft bool
	// TwoBlockScales: NVFP4's block scales stay on the GPU twice, as loaded and as the kernels read them (weight_scale and
	// weight_scale_interleaved, w13_weight_scale and w13_blockscale_swizzled, layers/quantization/modelopt_quant.py@v0.5.11);
	// v0.5.12 frees the first (#25107).
	TwoBlockScales bool
	// IndexKeysEverywhere: DeepSeek's sparse attention keeps index keys for every layer, those that read an earlier layer's choice
	// of rows (index_topk_pattern) included; v0.5.18 gives such a layer none (_should_elide_dsa_index_k, #30531).
	IndexKeysEverywhere bool

	// AllReduceBuild names the custom all-reduce of a release that runs another than the pin's (kernels/dispatch
	// customAR): the wheel's to v0.5.11, then the JIT one with the thresholds of v0.5.12 and of v0.5.16.
	AllReduceBuild string
	// ApartDeepSeekV4: the images of the deepseek_v4 branch, before it was merged into v0.5.12 (lmsysorg/sglang:deepseek-v4-hopper,
	// -blackwell and -b300), launch apart what v0.5.12 fuses: the norm after each hyper-connection, and the norm, rotation and
	// write of the queries, of the latent key and of the index's queries (srt/models/deepseek_v4.py, layers/attention/compressed).
	ApartDeepSeekV4 bool
	// PromptsAsDecodes: DeepSeek-V4 attends every row of a prompt with FlashMLA's sparse decode, over the fp8 cache, and scores
	// it with the paged kernel; v0.5.15 gathers a prompt's keys, dequantized, for FlashMLA's sparse prefill, and those of a long
	// lone prompt's index for DeepGEMM's kernel over keys that lie together (SGLANG_OPT_FLASHMLA_SPARSE_PREFILL,
	// SGLANG_OPT_DSV4_NONPAGED_INDEXER, on from there; layers/attention/deepseek_v4_backend.py, dsv4/indexer.py).
	PromptsAsDecodes bool
	// PacksOutputScales: DeepSeek-V4 quantizes the attention's output with fp32 scales, from a dense copy, and DeepGEMM packs them;
	// v0.5.15's quantizer reads the padded output and writes packed scales in one launch (sglang_per_token_group_quant_fp8_dsv4_wo_a).
	PacksOutputScales bool
	// SplitHyperMix: a hyper-connection's post-mix and the next one's pre-mix are two launches whatever the tokens; v0.5.18 fuses
	// them up to 32 (SGLANG_OPT_FUSE_MHC_POST_PRE).
	SplitHyperMix bool
	// MegaMoEUnstated: a DeepSeek-V4 pool that splits its experts over data-parallel ranks is taken to run DeepGEMM's MegaMoE
	// though it states no all-to-all: SGLang's recipes for these releases turn it on by a variable that their records leave out
	// (SGLANG_OPT_USE_DEEPGEMM_MEGA_MOE), which later releases write into moe_a2a_backend.
	MegaMoEUnstated bool
	// MegaTiles is how the release's sgl-deep-gemm chooses MegaMoE's tiles (get_block_config_for_mega_moe; pyproject.toml pins
	// 0.1.7 at v0.5.19, 0.2.0 at v0.5.20, 0.2.3.post2 at v0.5.23 and 0.2.9 at v1.0.0).
	MegaTiles MegaTiles
	// LengthsOnGPU are the attention backends that take a step's sequence lengths from the GPU, by the names of
	// attention_backend. For any other, the overlap scheduler of a speculating server copies the lengths to the host before
	// it prepares a step, and so waits until the last verify has published them (decide_needs_cpu_seq_lens and
	// FutureMap.resolve_seq_lens_cpu, managers/overlap_utils.py:26-51, 515-567@v0.5.19).
	LengthsOnGPU []string
}

// named are the releases a pool may state, oldest first. A release's images are its own; what no change below tells apart, it
// runs as the pin does.
var named = []string{
	"v0.5.3", "v0.5.4", "v0.5.5", "v0.5.6", "v0.5.7", "v0.5.8", "v0.5.9", "v0.5.10", "v0.5.11", "v0.5.12", "v0.5.13", "v0.5.14",
	"v0.5.15", "v0.5.16", "v0.5.17", "v0.5.18", "v0.5.19", "v0.5.20", "v0.5.21", "v0.5.22", "v0.5.23", "v1.0.0",
}

// The all-reduce builds a release's rows name.
const (
	AllReduceWheel = "sgl-kernel-custom-ar"
	AllReduceV12   = "jit-ar-v0.5.12"
	AllReduceV16   = "jit-ar-v0.5.16"
)

// The kernels for small bf16 products a release's rows name.
const (
	SmallProductsV16  = "bf16-v0.5.16"
	SmallProductsV17  = "bf16-v0.5.17"
	SmallProductsV19  = "bf16-v0.5.19"
	SmallProductsV20  = "bf16-v0.5.20"
	SmallProductsV23  = "bf16-v0.5.23"
	SmallProductsV100 = "bf16-v1.0.0"
)

// The few-token gates (Release.FewTokenGate).
const (
	GateOneWidth   = "dsv3_router_gemm"
	GateTiny       = "tiny_gemm"
	GateTinyTensor = "tiny_gemm+mma"
)

// MegaTiles names a choice of MegaMoE's tiles.
type MegaTiles int

// The choices, by the first sgl-deep-gemm that makes them; the zero value is the pin's.
const (
	MegaTilesV026 MegaTiles = iota
	MegaTilesV020
	MegaTilesV010
)

// change is what the releases from one to another, both included, run where the pin runs something else. No from is the
// first release. since and until are the days main took it and dropped it, for a nightly build (nightly), which stands between
// its release and the next: a nightly of the last release before from that is no older than since runs it, and one of to that is
// no older than until does not. Without a day a nightly runs as its release does.
type change struct {
	from, to     string
	set          func(*Release)
	since, until string
}

// nightly separates a release from the day of main a nightly build is of, YYYYMMDD: v0.5.22+20261021 is main of 21 October 2026,
// whose newest release is v0.5.22.
const nightly = "+"

// changes is every difference between the releases, one line for each span of them; Release's fields say what each is and
// where it was read. A repair that goes with a release is added here and nowhere else.
//
// LengthsOnGPU is the backend classes of layers/attention/ that state needs_cpu_seq_lens = False; before v0.5.13 the
// scheduler waits whatever the backend (AwaitsVerify). The all-reduce is dispatch_custom_allreduce's choice
// (distributed/device_communicators/custom_all_reduce.py; v0.5.12 turns SGLANG_OPT_USE_CUSTOM_ALL_REDUCE_V2 on).
var changes = []change{
	{"", "v0.5.9", func(r *Release) {
		r.SplitDeltaNet, r.IndexedStateCommit, r.NoGemmaFusion, r.NoPrefillGraph = true, true, true, true
	}, "", ""},
	{"", "v0.5.10", func(r *Release) { r.RoutesApart = true }, "", ""},
	{"v0.5.10", "v0.5.12", func(r *Release) { r.NoWholeGLMPrefill = true }, "", ""},
	{"", "v0.5.11", func(r *Release) {
		r.WideDeepGEMM, r.SplitIndexScale, r.TritonDraftExperts, r.ApartDeepSeekV4 = true, true, true, true
		r.AllReduceBuild, r.FlashInferLinears, r.SerialFP4Quantizer = AllReduceWheel, "cutlass", true
	}, "", ""},
	{"v0.5.11", "v0.5.13", func(r *Release) { r.PadsAllHeads = true }, "", ""},
	{"", "v0.5.11", func(r *Release) { r.TwoBlockScales, r.TunesPowersOfTwo = true, true }, "", ""},
	{"", "v0.5.12", func(r *Release) {
		r.SerialDraftWorker, r.AwaitsVerify, r.NoBlackwellFlashInferVerify = true, true, true
		r.LengthsOnGPU = nil
		r.SerialDeepGEMM, r.CastsRoutingScores, r.ActivatesApart = true, true, true
		r.NoRoutedTuning = true
	}, "", ""},
	{"v0.5.12", "v0.5.15", func(r *Release) { r.AllReduceBuild, r.FlashInferLinears = AllReduceV12, "0.6.12" }, "", ""},
	{"", "v0.5.13", func(r *Release) {
		r.UncapturedDraftExtend, r.CopiesExpertScales, r.CastsRoutingBias, r.SerialTriton = true, true, true, true
		r.SizesPoolsBeforeDraft = true
	}, "", ""},
	{"v0.5.13", "v0.5.13", func(r *Release) { r.LengthsOnGPU = []string{"triton", "trtllm_mla"} }, "", ""},
	{"", "v0.5.14", func(r *Release) {
		r.SplitQueryKeyNorm, r.OneCTATopK, r.OneShapeFewRows, r.NoDraftPrefillGraph = true, true, true, true
		r.NoDraftTuning = true
		r.PromptsAsDecodes, r.PacksOutputScales, r.MegaMoEUnstated = true, true, true
	}, "", ""},
	{"v0.5.14", "v0.5.14", func(r *Release) { r.LengthsOnGPU = []string{"triton", "trtllm_mla", "trtllm_mha"} }, "", ""},
	{"", "v0.5.15", func(r *Release) { r.NoFlashInferPrefill, r.SerialQuantizer = true, true }, "", ""},
	{"", "v0.5.12", func(r *Release) { r.ScoresRowsApart = true }, "", ""},
	{"", "v0.5.15", func(r *Release) { r.ScoresKeysInPairs = true }, "", ""},
	{"", "v0.5.21", func(r *Release) { r.SettlesEagerly = true }, "", ""},
	{"", "v0.5.16", func(r *Release) { r.SerialLatentDecode = true }, "", ""},
	{"v0.5.15", "v0.5.15", func(r *Release) { r.LengthsOnGPU = []string{"triton", "trtllm_mla", "trtllm_mha", "dsa"} }, "", ""},
	{"v0.5.16", "v0.5.22", func(r *Release) { r.AllReduceBuild = AllReduceV16 }, "", "20261016"},
	{"v0.5.16", "v0.5.16", func(r *Release) { r.FlashInferLinears = "0.6.14" }, "", ""},
	{"", "v0.5.15", func(r *Release) { r.SmallProducts = "" }, "", ""},
	{"v0.5.16", "v0.5.16", func(r *Release) { r.SmallProducts = SmallProductsV16 }, "", ""},
	{"v0.5.17", "v0.5.18", func(r *Release) { r.SmallProducts = SmallProductsV17 }, "", ""},
	{"v0.5.19", "v0.5.19", func(r *Release) { r.SmallProducts = SmallProductsV19 }, "", "20260908"},
	{"v0.5.17", "v0.5.17", func(r *Release) { r.FlashInferLinears = "0.6.15" }, "", ""},
	{"", "v0.5.17", func(r *Release) { r.SplitHyperMix = true }, "", ""},
	{"", "v0.5.17", func(r *Release) { r.SlowMaskedVerify = true }, "", "20260812"},
	{"", "v0.5.17", func(r *Release) { r.AddsSharedApart = true }, "", "20260805"},
	{"", "v0.5.17", func(r *Release) { r.IndexKeysEverywhere = true }, "", "20260817"},
	{"", "v0.5.19", func(r *Release) { r.MegaTiles = MegaTilesV010 }, "", ""},
	{"v0.5.20", "v0.5.23", func(r *Release) { r.MegaTiles = MegaTilesV020 }, "", ""},
	{"v0.5.18", "v0.5.20", func(r *Release) { r.AddsSharedAtAnySize = true }, "20260805", ""},
	{"", "v0.5.18", func(r *Release) { r.SplitDecodeConv, r.NoHopperFlashInferPrefill = true, true }, "", ""},
	{"", "v0.5.18", func(r *Release) { r.OneCTAPrefillTopK = true }, "", "20260821"},
	{"", "v0.5.21", func(r *Release) { r.SecondTokenizerPass, r.SerialPromptTokenizer = true, true }, "", "20261009"},
	{"", "v0.5.22", func(r *Release) { r.WholePromptTokenizer = true }, "", "20261024"},
	{"", "v0.5.22", func(r *Release) { r.MLAPrefillGraph = 2048 }, "", "20261021"},
	{"", "v0.5.23", func(r *Release) { r.GathersEachGroup = true }, "", "20261105"},
	{"v0.5.20", "v0.5.22", func(r *Release) { r.SmallProducts = SmallProductsV20 }, "20260908", "20261018"},
	{"v0.5.23", "v0.5.23", func(r *Release) { r.SmallProducts = SmallProductsV23 }, "20261018", "20261110"},
	{"", "v0.5.19", func(r *Release) { r.FewTokenGate = GateOneWidth }, "", "20260901"},
	{"v0.5.20", "v0.5.23", func(r *Release) { r.FewTokenGate = GateTiny }, "20260901", "20261105"},
	{"", "v0.5.21", func(r *Release) { r.M3WholeGate = true }, "", "20261008"},
	{"", "v0.5.22", func(r *Release) { r.M3FinalizesApart = true }, "", "20261025"},
	{"", "v0.5.22", func(r *Release) { r.MuseNormsApart = true }, "", "20261020"},
}

// pin is the pinned release.
func pin() Release {
	return Release{
		MLAPrefillGraph: 8192,
		FewTokenGate:    GateTinyTensor,
		SmallProducts:   SmallProductsV100,
		LengthsOnGPU:    []string{"triton", "trtllm_mla", "trtllm_mha", "dsa", "cutedsl_mla", "flashmla", "fa3", "fa4", "hpc_ops", "dsv4"},
	}
}

// SmallProductsUnder is SmallProducts under a --bf16-gemm-backend: v0.5.16 runs its own only where asked by name.
func (r Release) SmallProductsUnder(backend string) string {
	if r.SmallProducts == SmallProductsV16 && backend != "cutedsl" {
		return ""
	}
	return r.SmallProducts
}

// ReadsHostLengths is whether an attention backend makes the release's scheduler wait for each verify's lengths.
func (r Release) ReadsHostLengths(backend string) bool {
	return !slices.Contains(r.LengthsOnGPU, backend)
}

// ReleaseOf is what the named release runs; the empty name is the pin.
func ReleaseOf(name string) (Release, error) {
	r := pin()
	if name == "" {
		return r, nil
	}
	r.Name = name
	release, day, _ := strings.Cut(name, nightly)
	at := slices.Index(named, release)
	if _, err := time.Parse("20060102", day); at < 0 || name != release && err != nil {
		return r, fmt.Errorf("%s %q is not a release this build models beside its pin; known: %s, each also with a day of main after it, as v0.5.22+20261021 (unset runs the pin)", BuildKey, name, strings.Join(named, ", "))
	}
	for _, c := range changes {
		from, to := 0, place(c.to)
		if c.from != "" {
			from = place(c.from)
		}
		early := day != "" && c.since != "" && at == from-1 && day >= c.since
		ended := day != "" && c.until != "" && at == to && day >= c.until
		if (early || at >= from) && at <= to && !ended {
			c.set(&r)
		}
	}
	return r, nil
}

// place is where a release stands among the named ones. A change that names none is a mistake in the table, not a run's.
func place(name string) int {
	at := slices.Index(named, name)
	if at < 0 {
		panic("config: a change names the release " + name + ", which is not among the named ones")
	}
	return at
}
