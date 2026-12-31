// Original to blis-vllm.

package engineconfig

import (
	"fmt"
	"regexp"
	"slices"
	"strconv"
)

// Release is a vLLM release older than the pin, by its minor number (every one of them is 0.x).
type Release struct{ Minor int }

// The releases a pool may name: the first with a public run this engine was compared with, and the last before the pin's.
const firstRelease, lastRelease = 10, 34

var releaseName = regexp.MustCompile(`^v0\.(\d+)\.\d+$`)

// ReleaseOf is the release a vllm_build names ("v0.16.0"), false for any other name. A release outside the ones this engine
// models is an error, never the pin under another name.
func ReleaseOf(name string) (Release, bool, error) {
	m := releaseName.FindStringSubmatch(name)
	if m == nil {
		return Release{}, false, nil
	}
	minor, err := strconv.Atoi(m[1])
	if err != nil || minor < firstRelease || minor > lastRelease {
		return Release{}, true, fmt.Errorf("vllm_build %q: this build models the releases v0.%d to v0.%d beside its pin (unset runs the pin)",
			name, firstRelease, lastRelease)
	}
	return Release{Minor: minor}, true, nil
}

// ReleaseUse is what a release's differences depend on: the model, the GPU and the launch.
type ReleaseUse struct {
	Architecture string
	// Experts is the routed experts' weight format (lowering.ReleaseUse), "" without experts.
	Experts string
	// Capability is the GPU's compute capability family: 9 on Hopper, 10 on Blackwell servers.
	Capability int
	ReleaseLaunch
}

// ReleaseLaunch is what the launch states that a release's defaults depend on.
type ReleaseLaunch struct {
	// Marlin: the launch set VLLM_MXFP4_USE_MARLIN=1.
	Marlin bool
	// MaxNumSeqs, MaxNumBatchedTokens and DraftTokens are the launch's, 0 where it states none.
	MaxNumSeqs, MaxNumBatchedTokens, DraftTokens int
	// ExpertParallel: the experts are spread over the data-parallel ranks.
	ExpertParallel bool
}

// ReleaseSetting is one engine block setting that makes the pin run as a release does.
type ReleaseSetting struct {
	// Difference names what differs; Key and Value are the setting.
	Difference, Key string
	Value           any
	// Source is where the difference was read.
	Source string
}

// layeredReleases are the architectures whose layers were read release by release (Build). Any other runs the pin's layers
// with the release's defaults.
var layeredReleases = []string{"GptOssForCausalLM", "MiniMaxM2ForCausalLM", "MiniMaxM3SparseForConditionalGeneration",
	"KimiK25ForConditionalGeneration", "DeepseekV4ForCausalLM", "LlamaForCausalLM"}

// ReadsLayers is whether an architecture's layers were read release by release.
func ReadsLayers(architecture string) bool { return slices.Contains(layeredReleases, architecture) }

const (
	hopper    = 9
	blackwell = 10
)

// Settings is every setting that makes the pin run as release r does for u. It is the one place a release becomes a build
// and defaults: `blis run`, `blis replay` and `blis score` all take it from here. A setting the launch states itself wins
// over one of these.
func (r Release) Settings(u ReleaseUse) []ReleaseSetting {
	var out []ReleaseSetting
	add := func(s ReleaseSetting, ok bool) {
		if ok {
			out = append(out, s)
		}
	}
	add(r.layers(u))
	add(r.experts(u))
	add(r.capture(u))
	if r.Minor < 34 {
		out = append(out, ReleaseSetting{"kv_cache_sizing", "enable_extensible_kv_cache", false,
			"vLLM before 860da3dafd (#56492): the KV cache is sized from the engine's profile"})
	}
	if r.Minor <= 34 && u.ExpertParallel {
		out = append(out, ReleaseSetting{"all_to_all", "all2all_backend", "allgather_reducescatter",
			"vllm/config/parallel.py: the default before cf0a516f95"})
	}
	if r.Minor <= 13 {
		out = append(out, ReleaseSetting{"scheduling", "async_scheduling", false,
			"vllm/config/scheduler.py: v0.13.0 is the last release that is synchronous by default"})
	}
	return out
}

// layers is the named build with the release's layers.
func (r Release) layers(u ReleaseUse) (ReleaseSetting, bool) {
	build := func(difference, name, source string) (ReleaseSetting, bool) {
		return ReleaseSetting{difference, "vllm_build", name, source}, name != ""
	}
	const fuse = "vLLM source by release: vllm/config/vllm.py OPTIMIZATION_LEVEL_02 fuse_allreduce_rms (False at v0.16.0, enable_allreduce_rms_fusion at v0.17.0)"
	const cutlass = "vLLM source by release: vllm/model_executor/kernels/linear/__init__.py _POSSIBLE_NVFP4_KERNELS (FlashInfer's CUTLASS kernel first up to v0.23, its CuTe DSL one from v0.24.0)"
	const requires = "vLLM source by release: requirements/cuda.txt flashinfer-python (0.6.12 at v0.24.0, 0.6.13 at v0.25.0, 0.6.14 at v0.26.0, 0.6.16.post3 at v0.27.0)"
	const tuner = "vLLM source by release: requirements/cuda.txt flashinfer-python (0.6.8.post1 at v0.20.2, 0.6.11.post2 at v0.22.1), fused_moe/experts/trtllm_mxfp4_moe.py tune_max_num_tokens"
	name, linears := "", ""
	if u.Capability == blackwell {
		linears = map[int]string{24: BuildLinears0612, 25: BuildLinears0613, 26: BuildLinears0614, 27: BuildLinears0616}[r.Minor]
	}
	switch u.Architecture {
	case "MiniMaxM2ForCausalLM":
		switch {
		case r.Minor <= 16:
			name = BuildMiniMaxM2v016
		case r.Minor <= 20:
			name = BuildMiniMaxM2v020
		case r.Minor == 21:
			name = BuildMiniMaxM2v021
		case r.Minor <= 22:
			name = BuildMiniMaxM2v022
		case r.Minor <= 23:
			name = BuildMiniMaxM2v023
		case r.Minor <= 25:
			name = BuildMiniMaxM2v025
		}
		return build("minimax_m2_layer", name, "vLLM source by release: minimax_m2.py (v0.22.1), minimax_rms_norm/rms_norm_tp.py (v0.23.0), fused_moe/router/gate_linear.py (v0.25.0, v0.26.0)")
	case "MiniMaxM3SparseForConditionalGeneration":
		if r.Minor == 24 {
			name = BuildMiniMaxM3v024
		} else if linears != "" {
			return build("linears", linears, requires)
		}
		return build("minimax_m3_layer", name, "vLLM source at 93d8f834dd and 4080263bb2: vllm/models/minimax_m3/nvidia/indexer_msa.py, model.py")
	case "DeepseekV4ForCausalLM":
		switch {
		case r.Minor < 21:
			name = BuildDeepSeekV4v020
		case r.Minor == 21:
			name = BuildDeepSeekV4v021
		case r.Minor == 22:
			name = BuildDeepSeekV4v022
		case r.Minor == 23:
			name = BuildDeepSeekV4v023
		case r.Minor <= 25:
			name = BuildDeepSeekV4v025
		case r.Minor == 26:
			name = BuildDeepSeekV4v026
		}
		return build("deepseek_v4_layer", name, "vLLM source by release: model_executor/models/deepseek_v4.py, layers/mhc.py, layers/deepseek_v4_attention.py, layers/fused_moe/utils.py (v0.20.0, v0.21.0, v0.22.0); envs.py VLLM_MOE_SKIP_PADDING (v0.22.0, v0.25.0, v0.26.0, v0.27.0)")
	case "KimiK25ForConditionalGeneration":
		if r.Minor >= 20 && r.Minor <= 22 {
			switch r.Minor {
			case 20:
				name = BuildKimiK2v020
			case 21:
				name = BuildKimiK2v021
			default:
				name = BuildKimiK2v022
			}
			return build("tokenizer_library", name, "PyPI: transformers 5.6.0 to 5.10.4 were current when v0.20.0 to v0.22.1 shipped; tokenization_kimi.py encode hands a call with keyword arguments to transformers' own")
		}
		if r.Minor <= 16 {
			name = BuildKimiK2v016
		} else if r.Minor <= 23 && u.Capability == blackwell {
			if r.Minor <= 19 {
				return build("linears", BuildKimiK2v019, cutlass)
			}
			return build("linears", BuildCutlassLinears, cutlass)
		} else if linears != "" {
			return build("linears", linears, requires)
		}
		return build("allreduce_norm_fusion", name, fuse)
	case "LlamaForCausalLM":
		if r.Minor <= 16 {
			name = BuildLlamaV016
		} else if r.Minor <= 23 && u.Capability == blackwell {
			return build("linears", BuildCutlassLinears, cutlass)
		} else if linears != "" {
			return build("linears", linears, requires)
		}
		return build("allreduce_norm_fusion", name, fuse)
	case "GptOssForCausalLM":
		switch {
		case r.Minor <= 16:
			return build("allreduce_norm_fusion", BuildGptOssV016, fuse)
		case r.Minor <= 19 && u.Capability == blackwell:
			return build("flashinfer_experts", BuildFlashInfer068, "vLLM source by release: the MXFP4 experts call FlashInfer under autotune(False) (fused_moe/trtllm_moe.py v0.16.0 to v0.18.0, fused_moe/experts/trtllm_mxfp4_moe.py v0.19.0); v0.20.0 passes _is_fi_autotuning")
		case r.Minor == 21 && u.Capability == blackwell:
			return build("flashinfer_experts", BuildFlashInfer068, "InferenceX server logs: v0.21.0 \"Skipping FlashInfer autotune because it is disabled\"; v0.20.2 and v0.22.0 run it")
		case r.Minor == 20 && u.Capability == blackwell:
			return build("flashinfer_experts", BuildTunesPowers, tuner)
		case r.Minor >= 22 && r.Minor <= 27 && u.Capability == blackwell:
			return build("flashinfer_experts", BuildTunesToCapture, tuner)
		case r.Minor >= 18 && r.Minor <= 21 && u.Capability == hopper && !u.Marlin:
			name = BuildTritonKernels36
			if r.Minor >= 20 {
				name = BuildTritonKernels36v021
			}
			return build("triton_kernels", name, "vLLM source by release: cmake/external_projects/triton_kernels.cmake DEFAULT_TRITON_KERNELS_TAG, v3.6.0 from v0.18.0 to v0.21.0, v3.5.1 before and after")
		}
	}
	return ReleaseSetting{}, false
}

// experts is the experts' backend where the release selects another than the pin does.
//
// Gated-SiLU int4 experts: on compute capability 10 the class named for Marlin ran FlashInfer's TRT-LLM kernel from v0.16 to
// v0.22; the v0.23 oracle's FlashInfer entry refused SiLU, leaving Marlin, until v0.25 accepted it. Elsewhere Marlin runs in all
// of them, and Humming comes ahead of Marlin only in releases after v0.25, as it does for DeepSeek-V4's MXFP4 experts on Hopper.
// v0.17.0 ran MiniMax-M2's block-FP8 experts on Triton on Blackwell. Up to v0.11.2 a build held no triton_kernels (setup.py
// packs it from v0.12.0), so gpt-oss's experts ran Marlin on Hopper with no setting.
func (r Release) experts(u ReleaseUse) (ReleaseSetting, bool) {
	const key = "moe_backend"
	switch {
	case u.Architecture == "KimiK25ForConditionalGeneration" && u.Experts == "int4" && r.Minor <= 25:
		backend := "marlin"
		if r.Minor > 15 && r.Minor != 23 && r.Minor != 24 && u.Capability == blackwell {
			backend = "flashinfer_trtllm"
		}
		return ReleaseSetting{"int4_experts", key, backend, "vLLM source by release: vllm/model_executor/layers/quantization/compressed_tensors/compressed_tensors_moe/compressed_tensors_moe_wna16_marlin.py use_flashinfer_mxint4_moe (v0.21.0, v0.22.0), vllm/model_executor/layers/fused_moe/experts/trtllm_mxint4_moe.py _supports_activation (v0.23.0, v0.24.0, v0.25.0)"}, true
	case u.Architecture == "GptOssForCausalLM" && u.Capability == hopper && r.Minor <= 11:
		return ReleaseSetting{"release_experts", key, "marlin", "vLLM source by release: vllm/model_executor/layers/quantization/mxfp4.py get_mxfp4_backend and setup.py, which packs triton_kernels from v0.12.0 (read at v0.11.0, v0.11.2, v0.12.0)"}, true
	case u.Architecture == "DeepseekV4ForCausalLM" && u.Experts == "mxfp4" && u.Capability == hopper && r.Minor <= 25:
		return ReleaseSetting{"release_experts", key, "marlin", loggedExperts}, true
	case u.Architecture == "MiniMaxM2ForCausalLM" && u.Experts == "fp8_block" && u.Capability >= blackwell && r.Minor == 17:
		return ReleaseSetting{"release_experts", key, "triton", loggedExperts}, true
	}
	return ReleaseSetting{}, false
}

const loggedExperts = "InferenceX server logs: [mxfp4.py] \"Using 'MARLIN' Mxfp4 MoE backend\" (v0.21.0, v0.25.1), [fp8.py] \"Using TRITON Fp8 MoE backend\" (v0.17.0)"

// capture is the largest recorded graph of a launch that states none, where the release resolves another than the pin: on
// Blackwell, min(max_num_seqs * decode width * 2, 512) tokens up to v0.27 and 1,024 up to v0.33, in place of the pin's
// 8,192-token prefill grid. A pass above it replays no graph.
func (r Release) capture(u ReleaseUse) (ReleaseSetting, bool) {
	if r.Minor > 33 || u.Capability < blackwell {
		return ReleaseSetting{}, false
	}
	size := 512
	if r.Minor > 27 {
		size = 1024
	}
	if u.MaxNumSeqs > 0 {
		size = min(size, 2*u.MaxNumSeqs*(1+u.DraftTokens))
	}
	if u.MaxNumBatchedTokens > 0 {
		size = min(size, u.MaxNumBatchedTokens)
	}
	return ReleaseSetting{"default_capture", "max_cudagraph_capture_size", size, "vLLM source by release: vllm/config/vllm.py _set_cudagraph_sizes (v0.16.0, v0.27.0, v0.28.0, v0.29.0); InferenceX server logs name the size"}, true
}

// ReleaseRendererWorkers is the default renderer_num_workers of every release before the pin's: 4 from v0.35.0 (93bb688f48,
// #69041), 1 before it (vllm/config/model.py `renderer_num_workers: int = 1` at v0.20.2:304, v0.21.0:309, v0.22.0:332,
// v0.25.1:333).
const ReleaseRendererWorkers = 1
