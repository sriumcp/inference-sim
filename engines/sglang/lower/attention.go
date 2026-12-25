// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: Copyright 2023-2024 SGLang Team
// Derived from python/sglang/srt/model_executor/model_runner_components/attention_backend_setup.py at SGLang v1.0.0+c4af57ff93f3 (c4af57ff93f301846fa1da4c31f8523c08c7510d).

package lower

import "github.com/inference-sim/inference-sim/engines/sglang/config"

// CheckAttentionBackends applies the CUDA builders' checks (config.CheckAttentionBackendBuild) to the
// backends a selects after ServerArgs resolution. An SSM skips attention. A split backend builds
// decode first, then prefill
// (python/sglang/srt/model_executor/model_runner_components/attention_backend_setup.py:92-102,216-230,278-284@c4af57ff).
func CheckAttentionBackends(a *config.ServerArgs, attentionArch string, major int) error {
	prefill, decode := AttentionBackends(a)
	return config.CheckAttentionBackendBuild(prefill, decode,
		config.Chip{Capability: [2]int{major, 0}}, config.ModelFacts{AttentionArch: attentionArch})
}
