// Original to blis-vllm.

package kernelmodel

import (
	"fmt"
	"testing"
)

// GIVEN gpt-oss-120b on a B200 whose engine is told to keep its KV cache in fp8, and the same engine left at the default
// WHEN a decode step's requests have long contexts instead of short ones
// THEN the fp8 cache, half the bytes, adds clearly less time than the default one.
func TestGptOssReadsTheCacheItIsToldToKeep(t *testing.T) {
	added := func(cache string) int64 {
		m := openEP(t, fmt.Sprintf(`kind: Scenario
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
    parallel: {tp: 1, pp: 1, dp: 1}
    engine: {max_num_seqs: 512, max_num_batched_tokens: 8192, max_model_len: 10240, block_size: 16, enable_prefix_caching: false, gpu_memory_utilization: 0.9%s}
pricing: {core: layered}
`, cache))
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
