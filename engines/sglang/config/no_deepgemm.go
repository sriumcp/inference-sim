// Original to blis-sglang.

package config

import "fmt"

// CheckNoDeepGEMM is whether a resolved a runs the same kernels with DeepGEMM off (SGLANG_ENABLE_JIT_DEEPGEMM=0) as BLIS lowers
// for it. It does where every product DeepGEMM could take names another kernel: the routed experts FlashInfer's, and the block-FP8
// linears FlashInfer's (fp8_gemm_runner_backend flashinfer_trtllm, which is what auto falls to on Blackwell without DeepGEMM,
// layers/quantization/fp8_utils.py _dispatch_auto_backend@c4af57ff). Only Mistral-Large-3's class is read for the rest.
func CheckNoDeepGEMM(a *ServerArgs, m ModelFacts) error {
	if m.Architecture == "PixtralForConditionalGeneration" && a.MoeRunnerBackend == "flashinfer_trtllm" && a.MoeA2aBackend == "none" &&
		a.Fp8GemmRunnerBackend == "flashinfer_trtllm" {
		return nil
	}
	return fmt.Errorf("environment variable SGLANG_ENABLE_JIT_DEEPGEMM=0 is not modelled for %s with moe_runner_backend %s and fp8_gemm_runner_backend %s: "+
		"it turns DeepGEMM's kernels off (state flashinfer_trtllm for both on Blackwell) (inference-sim/inference-sim#2460)", m.Architecture, a.MoeRunnerBackend, a.Fp8GemmRunnerBackend)
}
