// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: Copyright 2023-2024 SGLang Team
// Derived from python/sglang/srt/arg_groups/serving_hook.py at SGLang v1.0.0+c4af57ff93f3 (c4af57ff93f301846fa1da4c31f8523c08c7510d).

package config

// checkDeepseekV4Settings refuses the settings of DeepSeek-V4's launches where they would change something this package
// does not model.
//
//   - disable_shared_experts_fusion. DeepSeek-V4 fuses its shared expert only under enforce_shared_experts_fusion, which is
//     not accepted: without it the model turns the fusion off itself (models/deepseek_v4.py determine_num_fused_shared_experts
//     @v0.5.17, shared_experts_fusion_disable_reason@c4af57ff), so the setting states what runs already. A model that does
//     fuse by default is another matter, and refused.
//   - deepep_config is read where DeepEP's buffer is made (layers/moe/token_dispatcher/deepep.py DeepEPConfig) and by
//     two-batch overlap (batch_overlap/operations_strategy.py), which is not accepted. Without an all-to-all, and with
//     MegaMoE, the dispatcher is the standard one (fused_moe_triton/layer.py create_moe_dispatcher), and nothing reads it.
//   - enable_w4a4_mxfp4_megamoe is read by MegaMoE alone (layers/moe/mega_moe.py _mega_moe_mma_type).
//   - load_snapshot_publish_interval. The data-parallel controller here reads the ranks' loads as they are when it looks
//     (core/sglang dpgroup.go), which is what publishing after every step gives it.
func checkDeepseekV4Settings(args *ServerArgs, in Input) error {
	v4 := in.Model.Architecture == "DeepseekV4ForCausalLM"
	refuse := func(name string, v any, why string) error {
		return &NotModelled{Name: name, Value: v, Reason: why, Issue: refusalIssue(name, v)}
	}
	if args.DisableSharedExpertsFusion && !v4 {
		return refuse("disable_shared_experts_fusion", true, "Resolve models this field for DeepSeek-V4 only, which fuses no shared expert unless asked to")
	}
	if args.DeepepConfig != nil && args.MoeA2aBackend != "none" && args.MoeA2aBackend != "megamoe" {
		return refuse("deepep_config", *args.DeepepConfig, "Resolve models DeepEP's configuration only where no DeepEP dispatcher reads it (moe_a2a_backend none or megamoe)")
	}
	if args.EnableW4a4Mxfp4Megamoe && (!v4 || args.MoeA2aBackend != "megamoe" || !in.Chip.isSM100()) {
		return refuse("enable_w4a4_mxfp4_megamoe", true, "Resolve models 4-bit activations for DeepSeek-V4's MXFP4 experts on MegaMoE on compute capability 10 only")
	}
	if args.EnableDeepseekV4Fp4Indexer {
		if !v4 {
			return refuse("enable_deepseek_v4_fp4_indexer", true, "only DeepSeek-V4's indexer reads this field")
		}
		// serving_hook.py:370-376@c4af57ff.
		if !in.Chip.isSM100() && !in.Chip.isSM120() {
			return &UpstreamRefusal{Site: "serving_hook.py:handle_environment_variables",
				Message: "--enable-deepseek-v4-fp4-indexer requires SM100, SM120, or gfx95 GPUs with FP4 indexer support."}
		}
	}
	return nil
}
