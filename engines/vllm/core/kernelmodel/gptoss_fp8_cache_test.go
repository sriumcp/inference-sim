// Original to blis-vllm.

package kernelmodel

import (
	"fmt"
	"testing"
)

func gptOssDoc(gpus int, extra string) string {
	return fmt.Sprintf(`kind: Scenario
name: oss
engine: {kind: vllm}
model: gpt-oss-120b
cluster: {hardware: b200, nodes: 1, gpus_per_node: 8}
coefficients: [cost-model-primitives, cost-model-collectives, cost-model-host-overheads, cost-model-attention, cost-model-recurrent, cost-model-memory]
---
kind: Deployment
name: oss
pools:
  - role: colocated
    nodes: 1
    parallel: {tp: %d, pp: 1, dp: 1}
    engine: {max_num_seqs: 512, max_num_batched_tokens: 8192, max_model_len: 10240, max_cudagraph_capture_size: 1024, block_size: 16, enable_prefix_caching: false, gpu_memory_utilization: 0.9%s}
pricing: {core: layered}
`, gpus, extra)
}

// GIVEN gpt-oss-120b on B200s, whose graphs vLLM captures up to a ceiling
// WHEN a prompt below the ceiling and one far above it are processed on one GPU and on eight
// THEN the Python that runs each layer above the ceiling lengthens only the long prompt's step, and it shows on eight GPUs, whose shares of the
// layer end sooner than the Python does, far more than on one.
func TestGptOssPaysForPythonOnlyOnLongPrompts(t *testing.T) {
	added := func(gpus, tokens int) int64 {
		m := openEP(t, gptOssDoc(gpus, ""))
		low := m.Lowered()
		stripped := withoutEagerHost(low.Plan)
		bare, err := m.layered.core(&stripped)
		if err != nil {
			t.Fatal(err)
		}
		full, err := m.layered.core(&low.Plan)
		if err != nil {
			t.Fatal(err)
		}
		b := prefillBatch(tokens)
		return int64(full.StepTime(b).Overlap - bare.StepTime(b).Overlap)
	}
	for _, gpus := range []int{1, 8} {
		if d := added(gpus, 400); d != 0 {
			t.Errorf("%d GPUs: the Python adds %d ns to a prompt of 400 tokens, which a captured graph runs", gpus, d)
		}
	}
	one, eight := added(1, 8000), added(8, 8000)
	if eight < 5e6 || eight < 4*one {
		t.Errorf("a prompt of 8,000 tokens gains %d ns on eight GPUs and %d on one", eight, one)
	}
}

// GIVEN gpt-oss-120b on a B200 whose engine is told to keep its KV cache in fp8, and the same engine left at the default
// WHEN a decode step's requests have long contexts instead of short ones
// THEN the fp8 cache, half the bytes, adds clearly less time than the default one.
func TestGptOssReadsTheCacheItIsToldToKeep(t *testing.T) {
	added := func(cache string) int64 {
		m := openEP(t, gptOssDoc(1, cache))
		step := func(context int) int64 {
			var batch []ReqShape
			for range 64 {
				batch = append(batch, ReqShape{Scheduled: 1, Computed: context, PromptLen: context - 100})
			}
			return m.StepTimeOfShapes(batch)
		}
		return step(8000) - step(1000)
	}
	stated, standard := added(", kv_cache_dtype: fp8"), added("")
	if r := float64(stated) / float64(standard); r < 0.4 || r > 0.8 {
		t.Errorf("7,000 more tokens of context add %d us to a step of 64 with an fp8 cache and %d with the default one: %.2f of it", stated, standard, r)
	}
}
