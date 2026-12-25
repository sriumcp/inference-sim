// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: Copyright 2023-2024 SGLang Team
// Derived from python/sglang/srt/arg_groups/mega_moe_hook.py at SGLang v1.0.0+c4af57ff93f3 (c4af57ff93f301846fa1da4c31f8523c08c7510d).

package config

import (
	"fmt"
	"strings"
)

// megaMoENoFallback is MEGA_MOE_NO_FALLBACK_ARCHS (mega_moe_hook.py:49-62) among the architectures BLIS serves.
var megaMoENoFallback = map[string]bool{"DeepseekV4ForCausalLM": true, "Qwen3MoeForCausalLM": true, "Qwen3_5MoeForConditionalGeneration": true}

// CheckMegaMoEBudget is validate_mega_moe_token_budget_for_model on a resolved a (mega_moe_hook.py:64-330@c4af57ff): the
// tokens MegaMoE holds room for on a rank, perRank (SGLANG_OPT_DEEPGEMM_MEGA_MOE_NUM_MAX_TOKENS_PER_RANK), must cover the
// largest decode or verify graph and a prefill chunk. A server that falls short is refused as SGLang refuses it.
func CheckMegaMoEBudget(a *ServerArgs, m ModelFacts, perRank int) error {
	if a.MoeA2aBackend != "megamoe" {
		return nil
	}
	nvfp4 := is(a.Quantization, "modelopt_fp4") || is(a.Quantization, miniMaxM3NVFP4) || m.QuantAlgo != nil && strings.Contains(*m.QuantAlgo, "FP4")
	if !megaMoENoFallback[m.Architecture] && !nvfp4 {
		return nil
	}
	const variable = "SGLANG_OPT_DEEPGEMM_MEGA_MOE_NUM_MAX_TOKENS_PER_RANK"
	refuse := func(format string, v ...any) error {
		return &UpstreamRefusal{Site: "sglang/srt/arg_groups/mega_moe_hook.py:validate_mega_moe_token_budget",
			Message: m.Architecture + " with MegaMoE requires " + fmt.Sprintf(format, v...)}
	}
	dp := max(a.AttnDpSize, 1)
	align := max(a.TpSize/dp, 1)
	ceil := func(n int) int { return (n + align - 1) / align * align }
	if a.DisaggregationMode != "prefill" {
		requests := 0
		if c := a.CudaGraphConfig; c != nil && c.Decode.MaxBs != nil {
			requests = *c.Decode.MaxBs
		}
		if a.MaxRunningRequests != nil {
			requests = min(requests, ceil(*a.MaxRunningRequests/dp))
		}
		tokens := requests
		if a.SpeculativeAlgorithm != nil && a.SpeculativeNumDraftTokens != nil {
			tokens *= *a.SpeculativeNumDraftTokens
		}
		if perRank < tokens {
			return refuse("%s to cover the largest decode / verify forward on one rank, %d tokens; it is %d", variable, tokens, perRank)
		}
	}
	if a.DisaggregationMode == "decode" {
		return nil
	}
	if a.ChunkedPrefillSize == nil || *a.ChunkedPrefillSize <= 0 {
		return refuse("chunked prefill to be enabled")
	}
	if tokens := ceil(*a.ChunkedPrefillSize); perRank < tokens {
		return refuse("%s to cover each rank's effective prefill token budget, %d tokens; it is %d", variable, tokens, perRank)
	}
	return nil
}
