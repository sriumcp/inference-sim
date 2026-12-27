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
	// QKNormApart: MiniMax-M2's q/k norm is two Inductor kernels around vLLM's all-reduce, not the Lamport kernel.
	QKNormApart bool
	// LinearGate: above LinearGateRows tokens an fp32 gate is a full fp32 GEMM (F.linear), not the bf16x3 kernel.
	LinearGate     bool
	LinearGateRows int
	// PacksExpertsInTorch: vLLM selects MiniMax-M2's experts itself and packs the selection for TRT-LLM in torch.
	PacksExpertsInTorch bool
	// CutlassExperts: MiniMax-M2's experts default to FlashInfer's CUTLASS kernel, not Triton's.
	CutlassExperts bool
	// CutlassLinears: the NVFP4 and MXFP8 linears run FlashInfer's CUTLASS GEMM, not its CuTe DSL one.
	CutlassLinears bool
	// TritonKernels36 is the triton_kernels v3.6.0 of the OAI experts, in place of v3.5.1; RoutesTwice adds the routing data
	// that v0.20 and v0.21 make a second time.
	TritonKernels36, RoutesTwice bool
	// UntunedStepRate: FlashInfer's tuned expert configurations run no faster than its default one.
	UntunedStepRate bool
	// RoutesPadding: a data-parallel rank's padding rows go through the experts.
	RoutesPadding bool
}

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
	BuildMiniMaxM2v025 = "minimax-m2-v0.25"
	// BuildTritonKernels36 is the pin with the gpt-oss experts of v0.18.0 to v0.19.1, and BuildTritonKernels36v021 of v0.20.0 to v0.21.0, which built triton_kernels
	// v3.6.0 (cmake/external_projects/triton_kernels.cmake DEFAULT_TRITON_KERNELS_TAG); v0.22.0 went back to v3.5.1,
	// the pin's. It matters where matmul_ogs runs: compute capability 9 without VLLM_MXFP4_USE_MARLIN.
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
	// BuildFlashInfer068 is the pin with FlashInfer's MXFP4 experts on compute capability 10 as v0.21.0 ran them, its start-up
	// tuning off by default (enable_flashinfer_autotune; on in v0.20.2 and v0.22.0): their tuned configurations run no faster
	// than the default.
	BuildFlashInfer068 = "flashinfer-0.6.8"
	// BuildGptOssV016, BuildKimiK2v016 and BuildMiniMaxM2v016 are the pin with the layers of v0.16.0 and before, whose optimization levels leave
	// fuse_allreduce_rms off (vllm/config/vllm.py OPTIMIZATION_LEVEL_02; v0.17.0 turns it on for tensor parallelism on
	// Hopper and Blackwell): vLLM's own all-reduce, then the RMS norm. MiniMax-M2's also has BuildMiniMaxM2v022's layer.
	BuildGptOssV016    = "gpt-oss-v0.16"
	BuildKimiK2v016    = "kimi-k2-v0.16"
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
)

var builds = map[string]Build{
	BuildDraftKVPool: {PR: 72024, Head: "6cec31a283237fa7de954aa80f7b370e25aa4c15",
		Keys: []string{"draft_kv_pool", "draft_kv_pool_cache_fraction"}},
	BuildMegaMoESP:           {PR: 71223, Head: "42df5c5d3588efcce8cd643aa311da26443c223f"},
	BuildMiniMaxM2v022:       {Head: "0decac0d96c42b49572498019f0a0e3600f50398", Runs: Runs{QKNormApart: true, LinearGate: true}},
	BuildMiniMaxM2v025:       {Head: "702f4814fe54fabff350d43cb753ae3e47c0c276", Runs: Runs{LinearGate: true, LinearGateRows: 32}},
	BuildTritonKernels36:     {Head: "2a69949bdadf0e8942b7a1619b229cb475beef20", Runs: Runs{TritonKernels36: true}},
	BuildTritonKernels36v021: {Head: "ad7125a431e176d4161099480a66f0169609a690", Runs: Runs{TritonKernels36: true, RoutesTwice: true}},
	BuildMiniMaxM3v024:       {Head: "93d8f834dd8acf33eb0e2a75b2711b628cb6e226"},
	BuildMiniMaxM3June11:     {Head: "454b47db8", Runs: Runs{CutlassLinears: true}},
	BuildMiniMaxM3June18:     {Head: "8b00f4123", Runs: Runs{CutlassLinears: true}},
	BuildGptOssV016:          {Head: "89a77b10846fd96273cce78d86d2556ea582d26e", Runs: Runs{AllReduceApart: true}},
	BuildLlamaV016:           {Head: "89a77b10846fd96273cce78d86d2556ea582d26e", Runs: Runs{AllReduceApart: true}},
	BuildKimiK2v016:          {Head: "89a77b10846fd96273cce78d86d2556ea582d26e", Runs: Runs{AllReduceApart: true}},
	BuildMiniMaxM2v016:       {Head: "89a77b10846fd96273cce78d86d2556ea582d26e", Runs: Runs{AllReduceApart: true, QKNormApart: true, LinearGate: true, CutlassExperts: true}},
	BuildMiniMaxM2v022QK:     {Head: "0decac0d96c42b49572498019f0a0e3600f50398", Runs: Runs{LinearGate: true}},
	BuildMiniMaxM2v020:       {Head: "bc150f50299199599673614f80d12a196f377655", Runs: Runs{QKNormApart: true, LinearGate: true, PacksExpertsInTorch: true}},
	BuildDeepSeekV4v021:      {Head: "ad7125a431e176d4161099480a66f0169609a690"},
	BuildDeepSeekV4v020:      {Head: "88d34c6409e9fb3c7b8ca0c04756f061d2099eb1"},
	BuildDeepSeekV4v026:      {Head: "568afb3a13806beb53bb2e6bd518269357b237c0", Runs: Runs{RoutesPadding: true}},
	BuildFlashInfer068:       {Head: "ad7125a431e176d4161099480a66f0169609a690", Runs: Runs{UntunedStepRate: true}},
}

// RunsPinMegaMoE is whether the named build launches DeepGEMM's MegaMoE as the pin does.
func RunsPinMegaMoE(name string) bool { return name == "" || name == BuildDeepSeekV4v026 }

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
