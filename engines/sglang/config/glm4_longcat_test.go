// Original to blis-sglang.

package config

import "testing"

// GIVEN GLM-4.6 (Glm4MoeForCausalLM) on SM90 and SM100, bf16 or with a checkpoint method, the runner
// and all-to-all backend stated or not
// WHEN _glm4_moe_overrides runs (model_overrides/glm4_moe.py:16-49@c4af57ff)
// THEN TF32 matmul is on everywhere; only on SM100 does the checkpoint's method become the quantization
// (a loader-resolved awq or gptq is not declared) and an unquantized or ModelOpt FP4 model with no
// all-to-all backend and the runner on auto take FlashInfer's TRT-LLM runner.
func TestGlm4MoeOverridesFollowSGLangsModelOverride(t *testing.T) {
	for _, tc := range []struct {
		name       string
		major      int
		method     *string
		a2a        string
		runner     string
		wantQuant  string
		wantRunner bool
	}{
		{"sm90 bf16", 9, nil, "none", "auto", "", false},
		{"sm100 bf16", 10, nil, "none", "auto", "", true},
		{"sm100 modelopt fp4", 10, ptr("modelopt_fp4"), "none", "auto", "modelopt_fp4", true},
		{"sm100 fp8", 10, ptr("fp8"), "none", "auto", "fp8", false},
		{"sm100 awq is loader-resolved", 10, ptr("awq"), "none", "auto", "", false},
		{"sm100 bf16 under deepep", 10, nil, "deepep", "auto", "", false},
		{"sm100 bf16 runner stated", 10, nil, "none", "triton", "", false},
	} {
		r := &resolver{cfg: Defaults(), by: map[string]string{}, cgLocked: map[[2]string]bool{},
			model: ModelFacts{Architecture: "Glm4MoeForCausalLM", QuantMethod: tc.method}, chip: Chip{Capability: [2]int{tc.major, 0}}}
		r.cfg.MoeA2aBackend, r.cfg.MoeRunnerBackend = tc.a2a, tc.runner
		r.glm4MoeOverrides()
		if m := r.cfg.EnableTf32Matmul; m == nil || !*m {
			t.Errorf("%s: TF32 matmul off", tc.name)
		}
		if got := r.cfg.Quantization; (got == nil) != (tc.wantQuant == "") || got != nil && *got != tc.wantQuant {
			t.Errorf("%s: quantization %v, want %q", tc.name, got, tc.wantQuant)
		}
		if got := r.cfg.MoeRunnerBackend == "flashinfer_trtllm"; got != tc.wantRunner {
			t.Errorf("%s: runner %s, want TRT-LLM %v", tc.name, r.cfg.MoeRunnerBackend, tc.wantRunner)
		}
	}
}

// GIVEN LongCat-Flash (LongcatFlashForCausalLM, the architecture SGLang reads LongcatFlashNgramForCausalLM
// as) and DeepSeek-V3 on SM100 with an fp8 checkpoint whose scales are ue8m0 or not
// WHEN _deepseek_moe_quant_resolution runs (overrides.py:943-1024@c4af57ff)
// THEN LongCat never takes the TRT-LLM MoE runner (its top-k spans the zero experts) and takes the TRT-LLM
// fp8 GEMM runner exactly when its scales are not ue8m0 and the GEMM runner is on auto; DeepSeek-V3 takes
// the MoE runner and never the GEMM runner; nothing changes on SM90.
func TestLongcatFp8TakesTheTrtllmGemmRunnerAndNeverTheMoERunner(t *testing.T) {
	for _, tc := range []struct {
		arch       string
		major      int
		scale      *string
		gemm       string
		wantMoE    bool
		wantGemmRT bool
	}{
		{"LongcatFlashForCausalLM", 10, nil, "auto", false, true},
		{"LongcatFlashForCausalLM", 10, ptr("ue8m0"), "auto", false, false},
		{"LongcatFlashForCausalLM", 10, nil, "deep_gemm", false, false},
		{"LongcatFlashForCausalLM", 9, nil, "auto", false, false},
		{"DeepseekV3ForCausalLM", 10, nil, "auto", true, false},
	} {
		r := &resolver{cfg: Defaults(), by: map[string]string{}, cgLocked: map[[2]string]bool{},
			model: ModelFacts{Architecture: tc.arch, QuantMethod: ptr("fp8"), QuantScaleFmt: tc.scale}, chip: Chip{Capability: [2]int{tc.major, 0}}}
		r.cfg.Fp8GemmRunnerBackend = tc.gemm
		r.deepseekMoeQuantResolution()
		if got := r.cfg.MoeRunnerBackend == "flashinfer_trtllm"; got != tc.wantMoE {
			t.Errorf("%s sm%d0 scale %v: MoE runner %s, want TRT-LLM %v", tc.arch, tc.major, tc.scale, r.cfg.MoeRunnerBackend, tc.wantMoE)
		}
		if got := r.cfg.Fp8GemmRunnerBackend == "flashinfer_trtllm"; got != tc.wantGemmRT {
			t.Errorf("%s sm%d0 scale %v gemm %s: GEMM runner %s, want TRT-LLM %v", tc.arch, tc.major, tc.scale, tc.gemm, r.cfg.Fp8GemmRunnerBackend, tc.wantGemmRT)
		}
	}
}
