// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: Copyright 2023-2024 SGLang Team
// Derived from python/sglang/srt/arg_groups/model_overrides/glm5_next.py at SGLang v1.0.0+c4af57ff93f3 (c4af57ff93f301846fa1da4c31f8523c08c7510d).
// Derived from python/sglang/srt/arg_groups/glm5_next_hook.py at SGLang v1.0.0+c4af57ff93f3 (c4af57ff93f301846fa1da4c31f8523c08c7510d).

package config

// glm5NextArch is GLM-5.3-Flash's class: Kimi delta attention and sparse MLA layers behind a vision tower.
const glm5NextArch = "Glm5NextForConditionalGeneration"

// glm5NextOverrides is _glm5_next_overrides (model_overrides/glm5_next.py:12-35), which sizes the state pool for
// sessions that return, then apply_glm5_next_spec_backend_defaults (glm5_next_hook.py:16-39). The registry collects
// it after the DeepSeek family's (deepseek_v2.py), whose page of 64 times index_kpool holds.
func (r *resolver) glm5NextOverrides() {
	const src = "_glm5_next_overrides"
	if r.cfg.MambaFullMemoryRatio == nil {
		r.declare(src, "mamba_full_memory_ratio", 0.25)
	}
	if r.cfg.MambaRadixCacheStrategy == "auto" && r.supportsMambaCacheExtraBuffer() && r.cfg.DisaggregationMode == "null" &&
		!r.cfg.DisableOverlapSchedule && r.cfg.PpSize == 1 {
		r.declare(src, "mamba_radix_cache_strategy", "extra_buffer_lazy")
	}
	if r.cfg.SpeculativeAlgorithm != nil && r.cfg.LinearAttnVerifyBackend == nil &&
		(r.chip.isSM100() || r.chip.Capability[0] == 9 && r.cfg.EnableLinearReplayssmSpec) {
		r.declare("apply_glm5_next_spec_backend_defaults", "linear_attn_verify_backend", "nv_cutedsl")
	}
}
