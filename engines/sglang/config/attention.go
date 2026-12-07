// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: Copyright 2023-2024 SGLang Team
// Derived from python/sglang/srt/arg_groups/attention_hook.py at SGLang v1.0.0+c4af57ff93f3 (c4af57ff93f301846fa1da4c31f8523c08c7510d).
// Derived from python/sglang/srt/arg_groups/model_override_base.py at SGLang v1.0.0+c4af57ff93f3 (c4af57ff93f301846fa1da4c31f8523c08c7510d).
// Derived from python/sglang/srt/arg_groups/overrides.py at SGLang v1.0.0+c4af57ff93f3 (c4af57ff93f301846fa1da4c31f8523c08c7510d).

package config

// handleAttentionBackendCompatibility is handle_attention_backend_compatibility
// (attention_hook.py:110-278) on CUDA: the default backend, then the page sizes the chosen
// backends require.
func (r *resolver) handleAttentionBackendCompatibility() {
	r.attentionBackendDefault()
	r.mlaBackendPageConstraints()
	r.mlaKVCacheDtypeChecks()
	r.cutedslPrefillBackendFill()
	// The TRTLLM MHA checks need SM90, SM100 or SM120, which every accepted chip is.
	r.fa4PageConstraint()
	// torch_native, flex_attention, Whisper, an fp8_e5m2 cache on fa3, aiter, the Intel backends and
	// XPU decode context parallelism are not reached by an accepted input.
}

// mlaKVCacheDtypeChecks is _mla_kv_cache_dtype_checks (overrides.py:1462-1477), run at its slot in
// handle_attention_backend_compatibility (attention_hook.py:191-195): the TRT-LLM MLA backend runs on
// Blackwell (SM100 or SM12x) only, over an fp8_e4m3, bf16 or auto cache.
func (r *resolver) mlaKVCacheDtypeChecks() {
	const site = "overrides.py:_mla_kv_cache_dtype_checks"
	if !is(r.cfg.AttentionBackend, "trtllm_mla") && !is(r.cfg.DecodeAttentionBackend, "trtllm_mla") {
		return
	}
	if !r.chip.isSM100() && r.chip.Capability[0] != 12 {
		r.raise(site, "TRTLLM MLA backend is only supported on Blackwell GPUs (SM100/SM12x). Please use a different backend.")
	}
	switch r.cfg.KvCacheDtype {
	case "fp8_e4m3", "bf16", "auto":
	default:
		r.raise(site, "TensorRT-LLM MLA backend only supports kv-cache-dtype of fp8_e4m3, bf16, or auto.")
	}
}

// cutedslPrefillBackendFill is _cutedsl_prefill_backend_fill (overrides.py:1490-1517), run at its slot
// in handle_attention_backend_compatibility (attention_hook.py:197-201): CuTe-DSL MLA decodes only, on
// SM100, over an fp8_e4m3, bf16 or auto cache, and an unset prefill backend becomes trtllm_mla.
func (r *resolver) cutedslPrefillBackendFill() {
	const site = "overrides.py:_cutedsl_prefill_backend_fill"
	a, d, p := r.cfg.AttentionBackend, r.cfg.DecodeAttentionBackend, r.cfg.PrefillAttentionBackend
	if !is(a, "cutedsl_mla") && !is(d, "cutedsl_mla") && !is(p, "cutedsl_mla") {
		return
	}
	if is(p, "cutedsl_mla") {
		r.raise(site, "CuteDSL MLA only supports decoding for now")
	}
	if !r.chip.isSM100() {
		r.raise(site, "CuteDSL MLA backend is only supported on Blackwell GPUs (SM100). Please use a different backend.")
	}
	switch r.cfg.KvCacheDtype {
	case "fp8_e4m3", "bf16", "bfloat16", "auto":
	default:
		r.raise(site, "CuteDSL MLA backend only supports kv-cache-dtype of fp8_e4m3, bf16, or auto.")
	}
	if p == nil {
		r.declare("_cutedsl_prefill_backend_fill", "prefill_attention_backend", "trtllm_mla")
	}
}

// attentionBackends is attention_backends_of (model_override_base.py:138-152): the prefill and
// decode backends, each falling back to attention_backend.
func (r *resolver) attentionBackends() (prefill, decode *string) {
	prefill, decode = r.cfg.PrefillAttentionBackend, r.cfg.DecodeAttentionBackend
	if prefill == nil || *prefill == "" {
		prefill = r.cfg.AttentionBackend
	}
	if decode == nil || *decode == "" {
		decode = r.cfg.AttentionBackend
	}
	return prefill, decode
}

// attentionBackendDefault is _attention_backend_default (overrides.py:1126-1140).
func (r *resolver) attentionBackendDefault() {
	const src = "_attention_backend_default"
	p, d := r.cfg.PrefillAttentionBackend, r.cfg.DecodeAttentionBackend
	if p != nil && d != nil && *p == *d {
		r.declare(src, "attention_backend", *p)
		return
	}
	if r.cfg.AttentionBackend == nil {
		r.declare(src, "attention_backend", r.defaultAttentionBackend())
	}
}

// noSpecOrTopkOne is is_no_spec_infer_or_topk_one (utils/common.py:3960-3966).
func (r *resolver) noSpecOrTopkOne() bool {
	k := r.cfg.SpeculativeEagleTopk
	return k == nil || (*k == 1 && (r.cfg.PageSize == nil || *r.cfg.PageSize == 1))
}

// defaultAttentionBackend is get_default_attn_backend (model_override_base.py:277-351) on CUDA.
func (r *resolver) defaultAttentionBackend() string {
	if !r.model.useMLA() {
		switch {
		case r.chip.isHopperWithCUDA123() && r.noSpecOrTopkOne():
			return "fa3"
		case r.chip.isSM100() && r.noSpecOrTopkOne() &&
			(r.cfg.SpeculativeAlgorithm == nil || r.cfg.SpeculativeEagleTopk != nil || upper(*r.cfg.SpeculativeAlgorithm) == "DFLASH"):
			if r.model.HasAsymmetricKV {
				return "fa4"
			}
			return "trtllm_mha"
		default:
			// SGLang's CUDA image installs flashinfer; FlashInfer has no attention sinks.
			if !r.model.HasAttentionSinks {
				return "flashinfer"
			}
			return "triton"
		}
	}
	switch {
	case r.chip.isHopperWithCUDA123():
		return "fa3"
	case r.chip.isSM100():
		return "flashinfer"
	}
	return "triton"
}

// mlaBackendPageConstraints is _mla_backend_page_constraints (overrides.py:1143-1200): each
// backend's page sizes, the adjustments chained on one value.
func (r *resolver) mlaBackendPageConstraints() {
	page := r.cfg.PageSize
	in := func(sizes ...int) bool {
		if page == nil {
			return false
		}
		for _, s := range sizes {
			if *page == s {
				return true
			}
		}
		return false
	}
	a, d, p, sd := r.cfg.AttentionBackend, r.cfg.DecodeAttentionBackend, r.cfg.PrefillAttentionBackend,
		r.cfg.SpeculativeDraftAttentionBackend
	if is(a, "flashmla") || is(d, "flashmla") {
		page = ptr(64)
	}
	if (is(a, "trtllm_mla") || is(d, "trtllm_mla")) && !in(32, 64) {
		page = ptr(64)
	}
	if (is(a, "cutedsl_mla") || is(d, "cutedsl_mla") || is(p, "cutedsl_mla")) && !in(32, 64) {
		page = ptr(64)
	}
	if (is(a, "trtllm_mha") || is(d, "trtllm_mha") || is(p, "trtllm_mha") || is(sd, "trtllm_mha")) && !in(16, 32, 64, 128) {
		page = ptr(64)
	}
	if (is(a, "hpc_ops") || is(d, "hpc_ops") || is(p, "hpc_ops")) && !in(64) {
		page = ptr(64)
	}
	if !equalJSON(page, r.cfg.PageSize) {
		r.declare("_mla_backend_page_constraints", "page_size", page)
	}
}

// fa4PageConstraint is _fa4_page_constraint (overrides.py:1273-1297) for the accepted
// architectures, none of which is DiffusionGemma.
func (r *resolver) fa4PageConstraint() {
	a, d, p := r.cfg.AttentionBackend, r.cfg.DecodeAttentionBackend, r.cfg.PrefillAttentionBackend
	topk := 0
	if r.cfg.SpeculativeEagleTopk != nil {
		topk = *r.cfg.SpeculativeEagleTopk
	}
	if (is(a, "fa4") || is(d, "fa4") || is(p, "fa4")) && !r.model.useMLA() && r.chip.isSM100() && topk <= 1 {
		r.declare("_fa4_page_constraint", "page_size", 128)
	}
}

func is(p *string, v string) bool { return p != nil && *p == v }

func upper(s string) string {
	b := []byte(s)
	for i, c := range b {
		if 'a' <= c && c <= 'z' {
			b[i] = c - 'a' + 'A'
		}
	}
	return string(b)
}
