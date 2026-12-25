// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: Copyright 2023-2024 SGLang Team
// Derived from python/sglang/srt/arg_groups/model_overrides/minimax_m3.py at SGLang v1.0.0+c4af57ff93f3 (c4af57ff93f301846fa1da4c31f8523c08c7510d).

package config

// MiniMax-M3 (MiniMaxM3SparseForConditionalGeneration): dense and block-sparse attention layers over routed
// experts, with a vision tower.

// miniMaxM3Family is the registration of _minimax_m3_overrides (minimax_m3.py:41-44).
var miniMaxM3Family = map[string]bool{"MiniMaxM3SparseForCausalLM": true, "MiniMaxM3SparseForConditionalGeneration": true}

// IsMiniMaxM3 reports whether arch is one of MiniMax-M3's classes.
func IsMiniMaxM3(arch string) bool { return miniMaxM3Family[arch] }

// miniMaxM3Overrides is _minimax_m3_overrides (minimax_m3.py:45-262) on CUDA SM90 and SM100 (no HIP part is
// accepted): the checkpoint's quantization, FA3 on Hopper and FA4 (TRT-LLM MHA with an fp8_e4m3 cache) on
// SM100 with page size 128, DeepGEMM experts for MXFP8 on SM100, the routed TRT-LLM runner for ModelOpt
// mixed precision, and Triton experts for bf16 weights. An mxfp8 block that names NVFP4 packed experts is served
// as minimax_m3_nvfp4 (_resolve_quant_method :22-38), whose settings nvfp4Stack resolves.
func (r *resolver) miniMaxM3Overrides() {
	const src = "_minimax_m3_overrides"
	quant := r.cfg.Quantization
	if quant == nil && r.model.QuantMethod != nil {
		// _quantization_explicitly_unset is false: Resolve accepts no quantization field stated as unset.
		// awq and gptq (LOADER_RESOLVED_QUANT_METHODS) are not methods an accepted checkpoint states.
		q := *r.model.QuantMethod
		if q == "mxfp8" && r.model.MXFP8NamesNVFP4Experts {
			q = miniMaxM3NVFP4
		}
		r.declare(src, "quantization", q)
		quant = &q
	}
	if is(quant, miniMaxM3NVFP4) {
		r.miniMaxM3NVFP4Stack()
		return
	}
	notSet := r.cfg.AttentionBackend == nil && r.cfg.PrefillAttentionBackend == nil && r.cfg.DecodeAttentionBackend == nil
	switch {
	case r.chip.isSM100():
		backend := r.cfg.AttentionBackend
		if notSet {
			// SGLANG_DISABLE_M3_FP8_ATTN_GEMM is an environment variable Resolve does not accept: off.
			b := "fa4"
			if r.cfg.KvCacheDtype == "fp8_e4m3" {
				b = "trtllm_mha"
			}
			r.declare(src, "attention_backend", b)
			backend = &b
		}
		if r.cfg.PageSize == nil && (is(backend, "fa4") || is(backend, "trtllm_mha")) {
			r.declare(src, "page_size", 128)
		}
		switch {
		case r.cfg.MoeRunnerBackend == "auto" && is(quant, "mxfp8"):
			r.declare(src, "moe_runner_backend", "deep_gemm")
		case r.cfg.MoeRunnerBackend == "auto" && is(quant, "modelopt_mixed"):
			r.declare(src, "moe_runner_backend", "flashinfer_trtllm_routed")
		}
	case r.chip.isSM90():
		backend := r.cfg.AttentionBackend
		if notSet {
			b := "fa3"
			r.declare(src, "attention_backend", b)
			backend = &b
		}
		if r.cfg.PageSize == nil && is(backend, "fa3") {
			r.declare(src, "page_size", 128)
		}
	}
	if quant == nil && (r.cfg.MoeRunnerBackend == "auto" || r.cfg.MoeRunnerBackend == "deep_gemm") {
		r.declare(src, "moe_runner_backend", "triton")
	}
}

// miniMaxM3NVFP4 is the quantization SGLang serves MiniMax-M3.1 as: MXFP8 projections over packed NVFP4 experts.
const miniMaxM3NVFP4 = "minimax_m3_nvfp4"

// miniMaxM3NVFP4Stack is the minimax_m3_nvfp4 branch of _minimax_m3_overrides (minimax_m3.py:66-160@c4af57ff) on CUDA,
// with SGLANG_RAGGED_VERIFY_MODE at its default, static. On SM100 the experts run MegaMoE unless the routed TRT-LLM
// runner is named, and the KV cache is packed NVFP4, which the kv_cache_dtype fp8_e4m3 stands for; below it the
// experts run Marlin's kernel and the cache keeps the model's dtype.
func (r *resolver) miniMaxM3NVFP4Stack() {
	const src, site = "_minimax_m3_overrides", "model_overrides/minimax_m3.py:_minimax_m3_overrides"
	blackwell := r.chip.isSM100() || r.chip.isSM120()
	if alg := r.cfg.SpeculativeAlgorithm; alg != nil {
		switch {
		case !DraftsBlock(alg):
			r.raise(site, "M3.1 NVFP4 only supports DSPARK or DFLASH speculation")
		case r.cfg.PpSize != 1:
			r.raise(site, "M3.1 NVFP4 "+*alg+" requires PP=1")
		}
		if d := r.cfg.SpeculativeDraftKvCacheDtype; d == nil || *d == "auto" {
			r.declare(src, "speculative_draft_kv_cache_dtype", "bf16")
		}
		if !blackwell && r.cfg.SpeculativeDraftModelQuantization == nil {
			r.declare(src, "speculative_draft_model_quantization", miniMaxM3NVFP4)
		}
		// DFLASH resolves its backend against the drafter's attention layout.
		if upper(*alg) == "DSPARK" && r.cfg.SpeculativeDraftAttentionBackend == nil {
			b := "fa3"
			if blackwell {
				b = "trtllm_mha"
			}
			r.declare(src, "speculative_draft_attention_backend", b)
		}
	}
	if p := r.cfg.PageSize; p != nil && *p != 128 {
		r.raise(site, "M3.1 NVFP4 requires --page-size 128")
	}
	r.declare(src, "page_size", 128)
	notSet := r.cfg.AttentionBackend == nil && r.cfg.PrefillAttentionBackend == nil && r.cfg.DecodeAttentionBackend == nil
	if !blackwell {
		if r.cfg.MoeRunnerBackend == "auto" {
			r.declare(src, "moe_runner_backend", "marlin")
		}
		if notSet {
			r.declare(src, "attention_backend", "fa3")
		}
		return
	}
	routed := r.cfg.MoeRunnerBackend == "flashinfer_trtllm_routed"
	if b := r.cfg.MoeA2aBackend; b != "none" && b != "megamoe" {
		if routed {
			r.raise(site, "M3.1 NVFP4 flashinfer_trtllm_routed requires --moe-a2a-backend none or megamoe")
		} else {
			r.raise(site, "M3.1 NVFP4 requires --moe-a2a-backend megamoe")
		}
	}
	if !routed {
		r.declare(src, "moe_a2a_backend", "megamoe")
		if r.cfg.MoeRunnerBackend == "auto" {
			r.declare(src, "moe_runner_backend", "deep_gemm")
		}
	}
	switch r.cfg.KvCacheDtype {
	case "auto":
		r.declare(src, "kv_cache_dtype", "fp8_e4m3")
	case "fp8_e4m3":
	default:
		r.raise(site, "M3.1 NVFP4 requires --kv-cache-dtype fp8_e4m3")
	}
	if notSet {
		r.declare(src, "attention_backend", "trtllm_mha")
	}
}
