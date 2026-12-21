// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: Copyright 2023-2024 SGLang Team
// Derived from python/sglang/srt/arg_groups/model_overrides/glm4_moe.py at SGLang v1.0.0+c4af57ff93f3 (c4af57ff93f301846fa1da4c31f8523c08c7510d).

package config

// GLM-4.5/4.6 (Glm4MoeForCausalLM): grouped-query attention over routed experts and a shared expert.

func (r *resolver) isGlm4Moe() bool { return r.model.Architecture == "Glm4MoeForCausalLM" }

// glm4MoeOverrides is _glm4_moe_overrides (glm4_moe.py:16-49): on SM100 the checkpoint's
// quantization becomes the quantization when none is stated (a loader-resolved method, awq or gptq,
// is not declared, quant_utils.py:8), and an unquantized or ModelOpt FP4 model with no all-to-all
// backend and the runner on auto takes FlashInfer's TRT-LLM MoE runner; on every chip TF32 matmul
// for the fp32 gate GEMM.
func (r *resolver) glm4MoeOverrides() {
	const src = "_glm4_moe_overrides"
	if r.chip.isSM100() {
		quantization := r.cfg.Quantization
		if quantization == nil && r.model.QuantMethod != nil {
			// _quantization_explicitly_unset is false: Resolve accepts no quantization field that the
			// user states as unset.
			if m := *r.model.QuantMethod; m != "awq" && m != "gptq" {
				r.declare(src, "quantization", m)
			}
			quantization = r.model.QuantMethod
		}
		if (quantization == nil || *quantization == "modelopt_fp4") && r.cfg.MoeA2aBackend == "none" && r.cfg.MoeRunnerBackend == "auto" {
			r.declare(src, "moe_runner_backend", "flashinfer_trtllm")
		}
	}
	r.declare(src, "enable_tf32_matmul", true)
}
