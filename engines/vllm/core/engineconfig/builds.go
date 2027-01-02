// Original to blis-vllm.

package engineconfig

import (
	"fmt"
	"sort"
	"strings"
)

// Build is a named vLLM build a deployment may run instead of the pin: the pin
// 3b3ffc977c2acdaebfd3b02ac61ad88584266408 plus one open vLLM PR's diff, or with one operator as an older release ran it (git diff <merge-base>
// <head>, applied cleanly). A deployment names it in the engine block's vllm_build; without it the
// pool runs the pin, and every setting the build adds is refused as the pin refuses it. A deployment may also name an older
// release (ReleaseOf), which becomes one of these and that release's defaults (Release.Settings).
type Build struct {
	// PR is the vLLM pull request number, 0 for an older release's behaviour (Head is then that release).
	PR int
	// Head is the PR head commit the build is modelled at.
	Head string
	// Keys are the engine block settings the build takes that the pin refuses (notInVLLM).
	Keys []string
	// Runs is what the build's kernels and layers do that the pin's do not.
	Runs Runs
}

// Runs is what a named build runs where the pin runs something else, one field a difference. The lowering asks these and not
// the build's name, so a build that shares a difference with another states it here. The zero value is the pin.
type Runs struct {
	// AllReduceApart: a residual all-reduce is vLLM's own and the RMS norm a launch after it, not FlashInfer's one call.
	AllReduceApart bool
	// PadsExperts: vLLM pads the hidden states to FlashInfer's experts itself, a launch before them, and their all-reduce carries the
	// padded width, which a slice keeps apart from the RMS norm after it (fused_moe/layer.py forward_native; v0.19.0 pads in the
	// quantizer, quantization/mxfp4.py skip_forward_padding, and v0.20.2 returns the model's width).
	PadsExperts bool
	// ClonesReduced: FlashInfer's fused all-reduce follows a launch that clones its input, which vLLM left functional before v0.13.0
	// (compilation/fix_functionalization.py; #29631).
	ClonesReduced bool
	// AttentionQuantizes: the launch fuses the fp8 quantization of the attention's output into FlashInfer's kernel
	// (pass_config.enable_attn_fusion, compilation/fusion_attn.py).
	AttentionQuantizes bool
	// QKNormApart: MiniMax-M2's q/k norm is two Inductor kernels around vLLM's all-reduce, not the Lamport kernel.
	QKNormApart bool
	// LinearGate: above LinearGateRows tokens an fp32 gate is a full fp32 GEMM (F.linear), not the bf16x3 kernel.
	LinearGate     bool
	LinearGateRows int
	// PacksExpertsInTorch: vLLM selects MiniMax-M2's experts itself and packs the selection for TRT-LLM in torch.
	PacksExpertsInTorch bool
	// CutlassExperts: MiniMax-M2's experts default to FlashInfer's CUTLASS kernel, not Triton's.
	CutlassExperts bool
	// FlashInfer is the release whose NVFP4 and MXFP8 linears a build runs, by the names of ficutedsl.BuildOf: cutlassLinears up to
	// v0.23, which ran its CUTLASS GEMM, and the versions that chose their tiles by an older rule after that.
	FlashInfer string
	// SerialDeepGEMM: DeepGEMM's kernels and the quantizer before them are no dependent launches; v0.24.0 makes them so
	// (utils/deep_gemm.py _apply_pdl, per_token_group_quant.cu).
	SerialDeepGEMM bool
	// ScoresKeysInPairs: the sparse attention's index scores its cached keys with DeepGEMM's first Blackwell kernel
	// (impls/sm100_fp8_paged_mqa_logits.cuh); v0.27.0 takes DeepGEMM e21c821f, whose kernel reads longer splits of the keys
	// ahead (impls/sm100_mqa_logits.cuh; cmake/external_projects/deepgemm.cmake).
	ScoresKeysInPairs bool
	// SerialBlockQuantizer: nor is the block-FP8 quantizer that writes fp32 scales, as Hopper's DeepGEMM reads them; v0.26.0 makes it so.
	SerialBlockQuantizer bool
	// SerialHyperConn: nor are the hyper-connection kernels; v0.23.0 makes them so (kernels/mhc/tilelang_kernels.py ENABLE_PDL).
	SerialHyperConn bool
	// RoutesTwice: the OAI experts make their routing data a second time (v0.20 and v0.21).
	RoutesTwice bool
	// TritonKernels36: the OAI experts are triton_kernels v3.6.0's, with more routing launches and taller tiles (v0.18 to v0.21).
	TritonKernels36 bool
	// UntunedExperts: FlashInfer's autotuner does not run, so its default expert configuration serves. vLLM up to v0.19 switches it
	// off around the MXFP4 experts alone (autotune(False), fused_moe/trtllm_moe.py), v0.21.0 for every kernel.
	UntunedExperts bool
	// TunesPowersOfTwo: the tuner times the experts at powers of two and a step runs the one below its tokens (FlashInfer up to
	// 0.6.9, v0.21.0 and before). TunesToCapture: the MXFP4 experts are tuned up to the capture ceiling, not up to
	// fi_moe_largest_bucket (trtllm_mxfp4_moe.py tune_max_num_tokens, v0.27 and before).
	TunesPowersOfTwo, TunesToCapture bool
	// RoutesPadding: a data-parallel rank's padding rows go through the experts (VLLM_MOE_SKIP_PADDING off, or not there yet).
	RoutesPadding bool
	// MarlinGroupBlocks: with the experts spread over ranks, Marlin picks its block size from every token of the group over the
	// rank's own experts (experts/marlin_moe.py fused_marlin_moe); v0.26.0 scales the tokens to them first (#48144).
	MarlinGroupBlocks bool
	// BalancesBySnapshot: a data-parallel client scores a rank by the coordinator's last counts alone, waiting * 4 + running, which
	// are up to 100 ms old, and not by its own requests in flight (core_client.py get_core_engine_for_request; v0.27.0 counts them).
	BalancesBySnapshot bool
	// FixedScanStart: that client also starts every scan at the same rank, which takes every tie; v0.25.0 moves on each time.
	FixedScanStart bool
	// CastsRoutingBias: DeepSeek's routing takes the bias in bf16 on every step (trtllm_nvfp4_moe.py, v0.20 to v0.22).
	CastsRoutingBias bool
	// CastsINT4Routing: FlashInfer's INT4 experts take the scores in fp32 from a bf16 gate (flashinfer_mxint4_moe.py, v0.21 and v0.22).
	CastsINT4Routing bool
	// RoutesApart: FlashInfer up to 0.6.7 routes DeepSeek's way in two launches (v0.19 and before).
	RoutesApart bool
	// NoSmallRouter: a gate of DeepSeek's width runs torch's product at every size (before gate_linear.py, v0.17.0).
	NoSmallRouter bool
	// ScalesExperts: MiniMax-M3's routed experts' output is multiplied by routed_scaling_factor in a launch of its own before the
	// shared expert's is added (fused_moe/runner/moe_runner.py _maybe_apply_routed_scale_to_output); from #47408 of 2026-07-07
	// the routing scales its weights instead.
	ScalesExperts bool
	// EncodeWork is how many encodes of a compiled tokenizer the model's own takes per token, where the release's transformers
	// library makes it more than the one the lowering counts; 0 is one. A micro-benchmark on one core states it.
	EncodeWork float64
}

// cutlassLinears names FlashInfer's CUTLASS linears (ficutedsl.Cutlass).
const cutlassLinears = "cutlass"

// Named builds.
const (
	// BuildDraftKVPool is `vllm-project/vllm#72024`: --draft-kv-pool.
	BuildDraftKVPool = "pr-72024"
	// BuildMegaMoESP is `vllm-project/vllm#71223`: Ergo's MegaMoE with the sequence-parallel
	// residual and the fused GEMM + reduce-scatter of attention's wo.
	BuildMegaMoESP = "pr-71223"
	// BuildMiniMaxM2v022 and BuildMiniMaxM2v025 are the pin with the MiniMax-M2 layer of older releases, to compare a
	// run of those releases like for like. Up to v0.25.0 the fp32 gate is a full fp32 GEMM (F.linear), above 32 tokens
	// from v0.23.0 (fused_moe/router/gate_linear.py:157-169 at v0.25.0) and at every count before
	// (models/minimax_m2.py:116-135 at v0.22.1); the bf16x3 kernel came in v0.26.0. Up to v0.22.1 the q/k norm is also
	// two Inductor kernels around vLLM's all-reduce (forward_qk, layers/mamba/linear_attn.py:102 at v0.22.0): the
	// Lamport kernel existed behind pass_config.fuse_minimax_qk_norm, which no optimization level set
	// (vllm/config/vllm.py); from v0.23.0 the model calls it (minimax_rms_norm/rms_norm_tp.py).
	BuildMiniMaxM2v022 = "minimax-m2-v0.22"
	// BuildMiniMaxM2v021 is BuildMiniMaxM2v022 whose FlashInfer experts are not tuned, as v0.21.0 leaves them (BuildFlashInfer068).
	BuildMiniMaxM2v021 = "minimax-m2-v0.21"
	BuildMiniMaxM2v025 = "minimax-m2-v0.25"
	// BuildMiniMaxM2v023 is BuildMiniMaxM2v025 on FlashInfer's CUTLASS linears, as v0.23 ran.
	BuildMiniMaxM2v023 = "minimax-m2-v0.23"
	// BuildCutlassLinears is the pin with the linears of v0.23 and before (_POSSIBLE_NVFP4_KERNELS, kernels/linear/__init__.py).
	BuildCutlassLinears = "cutlass-linears"
	// BuildLinears0612 to BuildLinears0615 are the pin with the NVFP4 and MXFP8 linears of the FlashInfer that v0.24.0, v0.25.0, v0.26.0
	// and the nightlies between v0.26.0 and v0.27.0 require (requirements/cuda.txt; v0.27.0 requires 0.6.16).
	BuildLinears0612 = "linears-flashinfer-0.6.12"
	BuildLinears0613 = "linears-flashinfer-0.6.13"
	BuildLinears0614 = "linears-flashinfer-0.6.14"
	BuildLinears0615 = "linears-flashinfer-0.6.15"
	// BuildLinears0616 is v0.27's: the pin's tile rule behind vLLM's quantizer of the releases before v0.28.0.
	BuildLinears0616 = "linears-flashinfer-0.6.16"
	// BuildTritonKernels36 is the pin with the gpt-oss experts of v0.18.0 to v0.19.1, and BuildTritonKernels36v021 of v0.20.0 to v0.21.0, which built triton_kernels
	// v3.6.0 (cmake/external_projects/triton_kernels.cmake DEFAULT_TRITON_KERNELS_TAG); v0.22.0 went back to v3.5.1,
	// the pin's. Both versions compile one matmul_ogs loop; v3.6.0 routes in more launches and picks taller tiles.
	BuildTritonKernels36     = "triton-kernels-v3.6.0"
	BuildTritonKernels36v021 = "triton-kernels-v3.6.0-rebuild"
	// BuildMiniMaxM3v024 is the pin with MiniMax-M3's layer of v0.24.0 (and the nightly 93d8f834 of 2026-06-30): the
	// indexer's decode is three Triton kernels, and the experts' all-reduce is apart from the next normalization
	// (vllm/models/minimax_m3/nvidia/indexer_msa.py, model.py).
	BuildMiniMaxM3v024 = "minimax-m3-v0.24"
	// BuildMiniMaxM3June11 and BuildMiniMaxM3June18 are the pin with MiniMax-M3's layer of the preview images
	// vllm/vllm-openai:minimax-m3 (built 2026-06-11, vllm 0.1.dev17492+g454b47db8) and minimax-m3-0618-x86_64-cu130 (0.17.2rc1.dev2746+g20bafcab5; the
	// image vllm-minimax-m3-perf of 2026-06-25, 0.23.1rc1.dev231+g8b00f4123, has the same layer), read from the Python the images hold.
	// Their MXFP8 linears run FlashInfer's CUTLASS GEMM on compute capability 10: the CuTe DSL one came later. In the first, the
	// experts run Marlin on every GPU, since the TRT-LLM class refuses M3's activation (experts/trtllm_fp8_moe.py
	// _supports_activation); the index scores of a prefill are a Triton kernel (common/indexer.py select_indexer_impl_cls); and the experts' all-reduce is apart from the next normalization, as in
	// v0.24.0. In the second it is fused with it.
	BuildMiniMaxM3June11 = "minimax-m3-0611"
	BuildMiniMaxM3June18 = "minimax-m3-0618"
	// BuildFlashInfer068 is the pin with FlashInfer's MXFP4 experts on compute capability 10 as v0.17.0 to v0.19.1 and v0.21.0 ran
	// them, not tuned (Runs.UntunedExperts): the default configuration serves.
	BuildFlashInfer068 = "flashinfer-0.6.8"
	// BuildTunesPowers and BuildTunesToCapture are the pin with FlashInfer's experts tuned as v0.20.0 to v0.20.2 and v0.22.0 to
	// v0.27.0 tune them (Runs.TunesPowersOfTwo, Runs.TunesToCapture).
	BuildTunesPowers    = "flashinfer-tunes-powers"
	BuildTunesToCapture = "flashinfer-tunes-to-capture"
	// BuildGptOssV016, BuildKimiK2v016 and BuildMiniMaxM2v016 are the pin with the layers of v0.16.0 and before, whose optimization levels leave
	// fuse_allreduce_rms off (vllm/config/vllm.py OPTIMIZATION_LEVEL_02; v0.17.0 turns it on for tensor parallelism on
	// Hopper and Blackwell): vLLM's own all-reduce, then the RMS norm. gpt-oss's experts are not tuned. MiniMax-M2's also has BuildMiniMaxM2v022's layer.
	BuildGptOssV016 = "gpt-oss-v0.16"
	// BuildGptOssV016Fused, BuildGptOssV012Fused, BuildLlamaV012Fused and BuildKimiK2v016Fused are those releases' layers where the launch
	// states the fusion itself (pass_config.fuse_allreduce_rms, enable_fi_allreduce_fusion before v0.13.0).
	BuildGptOssV016Fused = "gpt-oss-v0.16-fused"
	BuildGptOssV012Fused = "gpt-oss-v0.12-fused"
	BuildLlamaV012Fused  = "llama-v0.12-fused"
	BuildKimiK2v016Fused = "kimi-k2-v0.16-fused"
	BuildKimiK2v016      = "kimi-k2-v0.16"
	// BuildKimiK2v022 is the pin with the transformers library v0.20.0 to v0.22.1 shipped (5.6 to 5.10), whose Python
	// encode, which Kimi's own tokenizer falls into for vLLM's call, takes longer than that of 5.12 and after.
	BuildKimiK2v022 = "kimi-k2-v0.22"
	// BuildKimiK2v021 is BuildKimiK2v022 whose FlashInfer experts are not tuned (BuildFlashInfer068).
	BuildKimiK2v021 = "kimi-k2-v0.21"
	// BuildKimiK2v020 is BuildKimiK2v022 whose gate writes fp32 scores (deepseek_v2.py set_out_dtype), and BuildKimiK2v019 the
	// releases from v0.17.0, on FlashInfer 0.6.4 to 0.6.6.
	BuildKimiK2v020    = "kimi-k2-v0.20"
	BuildKimiK2v019    = "kimi-k2-v0.19"
	BuildMiniMaxM2v016 = "minimax-m2-v0.16"
	// BuildLlamaV016 is the pin with Llama's layer of v0.16.0 and before, whose all-reduce is apart from the norm for the same reason.
	BuildLlamaV016 = "llama-v0.16"
	// BuildMiniMaxM2v022QK is BuildMiniMaxM2v022 launched with pass_config.fuse_minimax_qk_norm: the q/k norm is the Lamport kernel.
	BuildMiniMaxM2v022QK = "minimax-m2-v0.22-qk"
	// BuildMiniMaxM2v020 is BuildMiniMaxM2v022 with the TRT-LLM experts of v0.20.2 and before, whose monolithic class refuses
	// MiniMax-M2's routing (_supports_routing_method): vLLM selects the experts itself and packs the selection in torch.
	BuildMiniMaxM2v020 = "minimax-m2-v0.20"
	// BuildDeepSeekV4v021 is the pin with DeepSeek-V4's layer of v0.21.0: that pack for the experts (one Triton kernel from
	// v0.22.0), and the attention and FFN RMS norms apart from the hyper-connection kernels. BuildDeepSeekV4v020 is v0.20.0's:
	// also no fused post-and-pre mix, and the attention's input projections one after another.
	BuildDeepSeekV4v021 = "deepseek-v4-v0.21"
	BuildDeepSeekV4v020 = "deepseek-v4-v0.20"
	// BuildDeepSeekV4v026 is the pin with the padding of v0.22.0 to v0.26.0: a data-parallel rank's padding rows go through the
	// experts. vllm/envs.py has no VLLM_MOE_SKIP_PADDING before v0.25.0, leaves it off in v0.25.0 and v0.26.0, and turns it on
	// from v0.27.0.
	BuildDeepSeekV4v026 = "deepseek-v4-v0.26"
	// BuildDeepSeekV4v025 is BuildDeepSeekV4v026 with Marlin's block size of v0.25 and before (Runs.MarlinGroupBlocks).
	BuildDeepSeekV4v025 = "deepseek-v4-v0.25"
	// BuildDeepSeekV4v022 is BuildDeepSeekV4v026 without the dependent launches of v0.24.0 and after, which v0.23.0 has among the
	// hyper-connection kernels alone (BuildDeepSeekV4v023).
	BuildDeepSeekV4v022 = "deepseek-v4-v0.22"
	BuildDeepSeekV4v023 = "deepseek-v4-v0.23"
)

var builds = map[string]Build{
	BuildDraftKVPool: {PR: 72024, Head: "6cec31a283237fa7de954aa80f7b370e25aa4c15",
		Keys: []string{"draft_kv_pool", "draft_kv_pool_cache_fraction"}},
	BuildMegaMoESP:           {PR: 71223, Head: "42df5c5d3588efcce8cd643aa311da26443c223f"},
	BuildMiniMaxM2v022:       {Head: "0decac0d96c42b49572498019f0a0e3600f50398", Runs: Runs{BalancesBySnapshot: true, FixedScanStart: true, RoutesPadding: true, QKNormApart: true, LinearGate: true, FlashInfer: cutlassLinears, SerialDeepGEMM: true, SerialBlockQuantizer: true}},
	BuildMiniMaxM2v021:       {Head: "ad7125a431e176d4161099480a66f0169609a690", Runs: Runs{BalancesBySnapshot: true, FixedScanStart: true, RoutesPadding: true, UntunedExperts: true, QKNormApart: true, LinearGate: true, FlashInfer: cutlassLinears, SerialDeepGEMM: true, SerialBlockQuantizer: true}},
	BuildMiniMaxM2v025:       {Head: "702f4814fe54fabff350d43cb753ae3e47c0c276", Runs: Runs{BalancesBySnapshot: true, RoutesPadding: true, LinearGate: true, LinearGateRows: 32, FlashInfer: "0.6.13", SerialBlockQuantizer: true}},
	BuildMiniMaxM2v023:       {Head: "v0.23.0", Runs: Runs{BalancesBySnapshot: true, FixedScanStart: true, RoutesPadding: true, LinearGate: true, LinearGateRows: 32, FlashInfer: cutlassLinears, SerialDeepGEMM: true, SerialBlockQuantizer: true}},
	BuildLinears0612:         {Head: "v0.24.0", Runs: Runs{BalancesBySnapshot: true, FixedScanStart: true, FlashInfer: "0.6.12"}},
	BuildLinears0613:         {Head: "v0.25.0", Runs: Runs{BalancesBySnapshot: true, FlashInfer: "0.6.13"}},
	BuildLinears0614:         {Head: "v0.26.0", Runs: Runs{BalancesBySnapshot: true, FlashInfer: "0.6.14"}},
	BuildLinears0615:         {Head: "4080263bb2", Runs: Runs{BalancesBySnapshot: true, FlashInfer: "0.6.15"}},
	BuildLinears0616:         {Head: "v0.27.0", Runs: Runs{FlashInfer: "0.6.16"}},
	BuildCutlassLinears:      {Head: "v0.23.0", Runs: Runs{BalancesBySnapshot: true, FixedScanStart: true, FlashInfer: cutlassLinears, SerialDeepGEMM: true, SerialBlockQuantizer: true}},
	BuildTritonKernels36:     {Head: "2a69949bdadf0e8942b7a1619b229cb475beef20", Runs: Runs{BalancesBySnapshot: true, FixedScanStart: true, TritonKernels36: true}},
	BuildTritonKernels36v021: {Head: "ad7125a431e176d4161099480a66f0169609a690", Runs: Runs{BalancesBySnapshot: true, FixedScanStart: true, TritonKernels36: true, RoutesTwice: true}},
	BuildMiniMaxM3v024:       {Head: "93d8f834dd8acf33eb0e2a75b2711b628cb6e226", Runs: Runs{BalancesBySnapshot: true, FixedScanStart: true, RoutesPadding: true, ScalesExperts: true, FlashInfer: "0.6.13"}},
	BuildMiniMaxM3June11:     {Head: "454b47db8", Runs: Runs{BalancesBySnapshot: true, FixedScanStart: true, RoutesPadding: true, ScalesExperts: true, FlashInfer: cutlassLinears, SerialDeepGEMM: true, SerialBlockQuantizer: true}},
	BuildMiniMaxM3June18:     {Head: "8b00f4123", Runs: Runs{BalancesBySnapshot: true, FixedScanStart: true, RoutesPadding: true, ScalesExperts: true, FlashInfer: cutlassLinears, SerialDeepGEMM: true, SerialBlockQuantizer: true}},
	BuildGptOssV016:          {Head: "89a77b10846fd96273cce78d86d2556ea582d26e", Runs: Runs{BalancesBySnapshot: true, FixedScanStart: true, UntunedExperts: true, AllReduceApart: true, PadsExperts: true, SerialDeepGEMM: true, SerialBlockQuantizer: true}},
	BuildGptOssV016Fused:     {Head: "89a77b10846fd96273cce78d86d2556ea582d26e", Runs: Runs{BalancesBySnapshot: true, FixedScanStart: true, UntunedExperts: true, PadsExperts: true, SerialDeepGEMM: true, SerialBlockQuantizer: true}},
	BuildGptOssV012Fused:     {Head: "89a77b10846fd96273cce78d86d2556ea582d26e", Runs: Runs{BalancesBySnapshot: true, FixedScanStart: true, UntunedExperts: true, PadsExperts: true, ClonesReduced: true, SerialDeepGEMM: true, SerialBlockQuantizer: true}},
	BuildLlamaV016:           {Head: "89a77b10846fd96273cce78d86d2556ea582d26e", Runs: Runs{BalancesBySnapshot: true, FixedScanStart: true, AllReduceApart: true, FlashInfer: cutlassLinears, NoSmallRouter: true, SerialDeepGEMM: true, SerialBlockQuantizer: true}},
	BuildLlamaV012Fused:      {Head: "89a77b10846fd96273cce78d86d2556ea582d26e", Runs: Runs{BalancesBySnapshot: true, FixedScanStart: true, ClonesReduced: true, AttentionQuantizes: true, FlashInfer: cutlassLinears, NoSmallRouter: true, SerialDeepGEMM: true, SerialBlockQuantizer: true}},
	BuildKimiK2v016:          {Head: "89a77b10846fd96273cce78d86d2556ea582d26e", Runs: Runs{BalancesBySnapshot: true, FixedScanStart: true, TunesPowersOfTwo: true, TunesToCapture: true, AllReduceApart: true, FlashInfer: cutlassLinears, NoSmallRouter: true, SerialDeepGEMM: true, SerialBlockQuantizer: true}},
	BuildKimiK2v016Fused:     {Head: "89a77b10846fd96273cce78d86d2556ea582d26e", Runs: Runs{BalancesBySnapshot: true, FixedScanStart: true, TunesPowersOfTwo: true, TunesToCapture: true, FlashInfer: cutlassLinears, NoSmallRouter: true, SerialDeepGEMM: true, SerialBlockQuantizer: true}},
	BuildKimiK2v022:          {Head: "0decac0d96c42b49572498019f0a0e3600f50398", Runs: Runs{BalancesBySnapshot: true, FixedScanStart: true, EncodeWork: 1.8, FlashInfer: cutlassLinears, CastsRoutingBias: true, CastsINT4Routing: true, SerialDeepGEMM: true, SerialBlockQuantizer: true}},
	BuildKimiK2v021:          {Head: "ad7125a431e176d4161099480a66f0169609a690", Runs: Runs{BalancesBySnapshot: true, FixedScanStart: true, UntunedExperts: true, EncodeWork: 1.8, FlashInfer: cutlassLinears, CastsRoutingBias: true, CastsINT4Routing: true, SerialDeepGEMM: true, SerialBlockQuantizer: true}},
	BuildKimiK2v020:          {Head: "88d34c6409e9fb3c7b8ca0c04756f061d2099eb1", Runs: Runs{BalancesBySnapshot: true, FixedScanStart: true, TunesPowersOfTwo: true, TunesToCapture: true, EncodeWork: 1.8, FlashInfer: cutlassLinears, CastsRoutingBias: true, SerialDeepGEMM: true, SerialBlockQuantizer: true}},
	BuildKimiK2v019:          {Head: "2a69949bdadf0e8942b7a1619b229cb475beef20", Runs: Runs{BalancesBySnapshot: true, FixedScanStart: true, TunesPowersOfTwo: true, TunesToCapture: true, FlashInfer: cutlassLinears, RoutesApart: true, SerialDeepGEMM: true, SerialBlockQuantizer: true}},
	BuildMiniMaxM2v016:       {Head: "89a77b10846fd96273cce78d86d2556ea582d26e", Runs: Runs{BalancesBySnapshot: true, FixedScanStart: true, TunesPowersOfTwo: true, TunesToCapture: true, AllReduceApart: true, QKNormApart: true, LinearGate: true, CutlassExperts: true, FlashInfer: cutlassLinears, SerialDeepGEMM: true, SerialBlockQuantizer: true}},
	BuildMiniMaxM2v022QK:     {Head: "0decac0d96c42b49572498019f0a0e3600f50398", Runs: Runs{BalancesBySnapshot: true, FixedScanStart: true, RoutesPadding: true, LinearGate: true, FlashInfer: cutlassLinears, SerialDeepGEMM: true, SerialBlockQuantizer: true}},
	BuildMiniMaxM2v020:       {Head: "bc150f50299199599673614f80d12a196f377655", Runs: Runs{BalancesBySnapshot: true, FixedScanStart: true, RoutesPadding: true, TunesPowersOfTwo: true, TunesToCapture: true, QKNormApart: true, LinearGate: true, PacksExpertsInTorch: true, FlashInfer: cutlassLinears, SerialDeepGEMM: true, SerialBlockQuantizer: true}},
	BuildDeepSeekV4v021:      {Head: "ad7125a431e176d4161099480a66f0169609a690", Runs: Runs{ScoresKeysInPairs: true, BalancesBySnapshot: true, FixedScanStart: true, MarlinGroupBlocks: true, UntunedExperts: true, SerialDeepGEMM: true, SerialBlockQuantizer: true, SerialHyperConn: true}},
	BuildDeepSeekV4v020:      {Head: "88d34c6409e9fb3c7b8ca0c04756f061d2099eb1", Runs: Runs{ScoresKeysInPairs: true, BalancesBySnapshot: true, FixedScanStart: true, MarlinGroupBlocks: true, TunesPowersOfTwo: true, TunesToCapture: true, SerialDeepGEMM: true, SerialBlockQuantizer: true, SerialHyperConn: true}},
	BuildDeepSeekV4v026:      {Head: "568afb3a13806beb53bb2e6bd518269357b237c0", Runs: Runs{ScoresKeysInPairs: true, BalancesBySnapshot: true, TunesToCapture: true, RoutesPadding: true, SerialBlockQuantizer: true}},
	BuildDeepSeekV4v022:      {Head: "0decac0d96c42b49572498019f0a0e3600f50398", Runs: Runs{ScoresKeysInPairs: true, BalancesBySnapshot: true, FixedScanStart: true, MarlinGroupBlocks: true, TunesToCapture: true, RoutesPadding: true, SerialDeepGEMM: true, SerialBlockQuantizer: true, SerialHyperConn: true}},
	BuildDeepSeekV4v023:      {Head: "v0.23.0", Runs: Runs{ScoresKeysInPairs: true, BalancesBySnapshot: true, FixedScanStart: true, MarlinGroupBlocks: true, TunesToCapture: true, RoutesPadding: true, SerialDeepGEMM: true, SerialBlockQuantizer: true}},
	BuildFlashInfer068:       {Head: "ad7125a431e176d4161099480a66f0169609a690", Runs: Runs{BalancesBySnapshot: true, FixedScanStart: true, UntunedExperts: true}},
	BuildTunesPowers:         {Head: "88d34c6409e9fb3c7b8ca0c04756f061d2099eb1", Runs: Runs{BalancesBySnapshot: true, FixedScanStart: true, TunesPowersOfTwo: true, TunesToCapture: true}},
	BuildTunesToCapture:      {Head: "0decac0d96c42b49572498019f0a0e3600f50398", Runs: Runs{BalancesBySnapshot: true, FixedScanStart: true, TunesToCapture: true}},
	BuildDeepSeekV4v025:      {Head: "v0.25.1", Runs: Runs{ScoresKeysInPairs: true, BalancesBySnapshot: true, MarlinGroupBlocks: true, TunesToCapture: true, RoutesPadding: true, SerialBlockQuantizer: true}},
}

// RunsPinMegaMoE is whether the named build launches DeepGEMM's MegaMoE as the pin does.
func RunsPinMegaMoE(name string) bool {
	return name == "" || name == BuildDeepSeekV4v022 || name == BuildDeepSeekV4v023 || name == BuildDeepSeekV4v025 || name == BuildDeepSeekV4v026
}

// RunsOf is what the named build runs where the pin runs something else; the pin and an unknown name differ in nothing.
func RunsOf(name string) Runs { return builds[name].Runs }

// LookupBuild is the named build, false for an unknown name. The empty name is the pin.
func LookupBuild(name string) (Build, bool) {
	b, ok := builds[name]
	return b, ok
}

// takesKey is whether the named build takes a setting the pin refuses.
func takesKey(build, key string) bool {
	for _, k := range builds[build].Keys {
		if k == key {
			return true
		}
	}
	return false
}

func checkBuild(name string) error {
	if name == "" {
		return nil
	}
	if _, ok := builds[name]; ok {
		return nil
	}
	if _, named, err := ReleaseOf(name); named {
		return err
	}
	known := make([]string, 0, len(builds))
	for k := range builds {
		known = append(known, k)
	}
	sort.Strings(known)
	return fmt.Errorf("vllm_build %q is not a named vLLM build; known: %s, and the releases v0.%d to v0.%d as v0.N.P (unset runs the pin)", name, strings.Join(known, ", "), firstRelease, lastRelease)
}
