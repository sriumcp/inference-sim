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
    engine: {max_num_seqs: 512, max_num_batched_tokens: 8192, enable_prefix_caching: false, max_model_len: 4096, kv_cache_dtype: CACHEBUILD}
`

func llamaStep(t *testing.T, core, model, hw, tp, build string, b kernel.Batch) float64 {
	t.Helper()
	return llamaCacheStep(t, core, model, hw, tp, build, "fp8", b)
}

func llamaCacheStep(t *testing.T, core, model, hw, tp, build, cache string, b kernel.Batch) float64 {
	t.Helper()
	if build != "" {
		build = ", vllm_build: " + build
	}
	doc := strings.NewReplacer("MODEL", model, "HW", hw, "CORE", core, "TP", tp, "BUILD", build, "CACHE", cache).Replace(llamaScenarioDoc)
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
			if floor := c.bytes / 2 / c.bw * 1e9; two < floor {
				t.Errorf("%s on %s, %s: %.0f ns, below the %.0f ns its weights take to read", c.model, c.hw, name, two, floor)
			}
			if four >= two || four <= two/2 {
				t.Errorf("%s on %s, %s: %.0f ns on two GPUs, %.0f ns on four", c.model, c.hw, name, two, four)
			}
		}
	}
	if a, b := llamaStep(t, "layered", fp8, "b200", "1", "", decode), llamaStep(t, "layered", fp4, "b200", "1", "", decode); b >= a {
		t.Errorf("one B200 decodes 4-bit weights in %.0f ns, 8-bit weights in %.0f ns", b, a)
	}
	// A long prefill runs FlashInfer's untuned 64 x 64 tile on a B200, which every tile loads through L2 alone, and vLLM's larger
	// tiles, shared by two SMs, on an H200: the B200 may lose its lead, not run at half the speed.
	for name, c := range map[string]struct {
		b    kernel.Batch
		most float64
	}{"decode": {decode, 1}, "prefill": {prefill, 1.5}} {
		if hopper, blackwell := llamaStep(t, "layered", fp8, "h200", "1", "llama-v0.16", c.b), llamaStep(t, "layered", fp8, "b200", "1", "llama-v0.16", c.b); blackwell >= c.most*hopper {
			t.Errorf("%s of 8-bit weights: %.0f ns on a B200, %.0f ns on an H200", name, blackwell, hopper)
		}
	}
}

// GIVEN Llama 3.3 70B FP8 on an H100 and an H200, its KV cache in fp8 or in bf16
// WHEN the layered core prices a decode of 16 requests at growing contexts
// THEN a token of context costs at least the time its cached bytes take to read at the chip's stated bandwidth, and more
// in bf16 than in fp8.
func TestLlamaPaysForItsCachesBytes(t *testing.T) {
	const requests, bytesAToken = 16, 80 * 2 * 8 * 128 // one byte of 80 layers, keys and values, 8 heads of 128
	for hw, bandwidth := range map[string]float64{"h100": 3.35e12, "h200": 4.8e12} {
		step := func(cache string, context int) float64 {
			return llamaCacheStep(t, "layered", "llama-3.3-70b-instruct-fp8", hw, "1", "llama-v0.16", cache, kernel.Batch{Reqs: uniformDecodes(requests, context)})
		}
		for context := 1000; context < 4000; context += 1000 {
			fp8, bf16 := step("fp8", context+1000)-step("fp8", context), step("auto", context+1000)-step("auto", context)
			if floor := requests * 1000 * bytesAToken / bandwidth * 1e9; fp8 < floor || bf16 < 2*floor {
				t.Errorf("%s: 1,000 tokens past %d cost %.0f ns in fp8 and %.0f in bf16; an fp8 cache's bytes alone take %.0f", hw, context, fp8, bf16, floor)
			}
			if bf16 <= fp8 {
				t.Errorf("%s: 1,000 tokens past %d cost %.0f ns in bf16, %.0f in fp8", hw, context, bf16, fp8)
			}
		}
	}
}
