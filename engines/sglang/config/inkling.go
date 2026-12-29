// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: Copyright 2023-2024 SGLang Team
// Derived from python/sglang/srt/arg_groups/model_overrides/inkling.py at SGLang v1.0.0+c4af57ff93f3 (c4af57ff93f301846fa1da4c31f8523c08c7510d).
// Derived from python/sglang/srt/arg_groups/cuda_graph_hook.py at SGLang v1.0.0+c4af57ff93f3 (c4af57ff93f301846fa1da4c31f8523c08c7510d).

package config

// InklingArch is Inkling: sliding-window and full attention with a relative bias, short convolutions on every layer's keys,
// values and outputs, and routed experts beside two shared ones. Resolve models its text decoder (SGLang serves it without
// its towers unless --enable-multimodal is stated, configs/model_config.py:836-855).
const InklingArch = "InklingForConditionalGeneration"

func (r *resolver) isInkling() bool { return r.model.Architecture == InklingArch }

// applyInklingPrefillCudaGraphDefault is apply_inkling_prefill_cuda_graph_default (cuda_graph_hook.py:410-434): a full prefill
// graph, unless the user states a prefill backend or none.
func (r *resolver) applyInklingPrefillCudaGraphDefault() {
	if r.isInkling() && r.cfg.CudaGraphBackendPrefill == nil && !r.cfg.DisablePrefillCudaGraph {
		r.declare("_apply_inkling_prefill_cuda_graph_default", "cuda_graph_backend_prefill", backendFull)
	}
}

// inklingOverrides is _inkling_overrides (model_overrides/inkling.py:26-128) for the first Inkling.
func (r *resolver) inklingOverrides() {
	const src = "_inkling_overrides"
	if r.cfg.SwaFullTokensRatio == nil {
		r.declare(src, "swa_full_tokens_ratio", 0.1)
	}
	if r.cfg.MambaFullMemoryRatio == nil {
		r.declare(src, "mamba_full_memory_ratio", 0.1)
	}
	if r.cfg.MambaRadixCacheStrategy == "auto" {
		r.declare(src, "mamba_radix_cache_strategy", "extra_buffer")
	}
	if !r.cfg.DisableRadixCache {
		r.declare(src, "uses_mamba_radix_cache", true)
	}
	if r.cfg.AttentionBackend == nil && r.cfg.PrefillAttentionBackend == nil && r.cfg.DecodeAttentionBackend == nil {
		backend := "triton"
		if c := r.chip.Capability[0]; c == 9 || c == 10 {
			backend = "fa4"
		}
		r.declare(src, "attention_backend", backend)
	}
	if r.cfg.UsesMambaRadixCache {
		if !r.mambaExtraBuffer() {
			r.raise("models/inkling.py:InklingForConditionalGeneration.__init__", "Inkling requires the extra-buffer mamba strategy")
		}
		r.validateMambaExtraBuffer()
	}
}
