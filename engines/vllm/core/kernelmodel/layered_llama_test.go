package kernelmodel

import (
	"strings"
	"testing"

	"github.com/inference-sim/inference-sim/substrate/contracts/kernel"
)

const llamaScenarioDoc = `kind: Scenario
name: llama
model: MODEL
engine: {kind: vllm}
cluster: {hardware: HW, nodes: 1, gpus_per_node: 8}
coefficients: [cost-model-primitives, cost-model-collectives, cost-model-host-overheads, cost-model-attention, cost-model-recurrent, cost-model-memory]
---
kind: Deployment
name: llama
pricing: {core: CORE}
pools:
  - role: colocated
    nodes: 1
    parallel: {tp: TP, pp: 1, dp: 1}
    engine: {max_num_seqs: 512, max_num_batched_tokens: 8192, enable_prefix_caching: false, max_model_len: 4096, kv_cache_dtype: fp8BUILD}
`

func llamaStep(t *testing.T, core, model, hw, tp, build string, b kernel.Batch) float64 {
	t.Helper()
	if build != "" {
		build = ", vllm_build: " + build
	}
	doc := strings.NewReplacer("MODEL", model, "HW", hw, "CORE", core, "TP", tp, "BUILD", build).Replace(llamaScenarioDoc)
	return float64(openDoc(t, doc, core == "layered").Kernel().StepTime(b).Overlap)
}

// GIVEN Llama 3.3 70B with ModelOpt FP8 weights on H100, H200 and B200, and with NVFP4 weights on B200
// WHEN the layered core prices a decode of 32 requests and an 8,192-token prefill
// THEN neither step is faster than reading the weights once at the chip's stated memory bandwidth allows, two GPUs are faster than one but
// less than twice as fast, on B200 the weights of half the size decode faster, and a B200 keeps up with an H200 on the same weights.
func TestLayeredLlamaStepsKeepTheMachinesLimits(t *testing.T) {
	decode, prefill := kernel.Batch{Reqs: uniformDecodes(32, 1500)}, kernel.Batch{Reqs: []kernel.ReqShape{{Scheduled: 4096, PromptLen: 4096}, {Scheduled: 4096, PromptLen: 4096}}}
	const fp8, fp4 = "llama-3.3-70b-instruct-fp8", "llama-3.3-70b-instruct-fp4"
	const parameters = 70e9 // one byte each in FP8
	for _, c := range []struct {
		model, hw string
		bytes, bw float64 // bytes a second
	}{{fp8, "h100", parameters, 3.35e12}, {fp8, "h200", parameters, 4.8e12}, {fp8, "b200", parameters, 8e12}, {fp4, "b200", parameters / 2, 8e12}} {
		for name, b := range map[string]kernel.Batch{"decode": decode, "prefill": prefill} {
			two := llamaStep(t, "layered", c.model, c.hw, "2", "llama-v0.16", b)
			four := llamaStep(t, "layered", c.model, c.hw, "4", "llama-v0.16", b)
			if floor := c.bytes / 2 / c.bw * 1e6; two < floor {
				t.Errorf("%s on %s, %s: %.0f us, below the %.0f us its weights take to read", c.model, c.hw, name, two, floor)
			}
			if four >= two || four <= two/2 {
				t.Errorf("%s on %s, %s: %.0f us on two GPUs, %.0f us on four", c.model, c.hw, name, two, four)
			}
		}
	}
	if a, b := llamaStep(t, "layered", fp8, "b200", "1", "", decode), llamaStep(t, "layered", fp4, "b200", "1", "", decode); b >= a {
		t.Errorf("one B200 decodes 4-bit weights in %.0f us, 8-bit weights in %.0f us", b, a)
	}
	// A long prefill runs FlashInfer's untuned 64 x 64 tile on a B200, which every tile loads through L2 alone, and vLLM's larger
	// tiles, shared by two SMs, on an H200: the B200 may lose its lead, not run at half the speed.
	for name, c := range map[string]struct {
		b    kernel.Batch
		most float64
	}{"decode": {decode, 1}, "prefill": {prefill, 1.5}} {
		if hopper, blackwell := llamaStep(t, "layered", fp8, "h200", "1", "llama-v0.16", c.b), llamaStep(t, "layered", fp8, "b200", "1", "llama-v0.16", c.b); blackwell >= c.most*hopper {
			t.Errorf("%s of 8-bit weights: %.0f us on a B200, %.0f us on an H200", name, blackwell, hopper)
		}
	}
}
