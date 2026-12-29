// Original to blis-vllm.

package kernelmodel

import (
	"fmt"
	"testing"
)

// v4DP is DeepSeek-V4-Pro on eight data-parallel ranks whose decode steps run in graphs.
func v4DP(t *testing.T, chip, build, engine string) *Model {
	t.Helper()
	return openEP(t, fmt.Sprintf(`kind: Scenario
name: v4dp
engine: {kind: vllm}
model: deepseek-v4-pro
cluster: {hardware: %s, nodes: 1, gpus_per_node: 8}
coefficients: [cost-model-primitives, cost-model-collectives, cost-model-host-overheads, cost-model-attention, cost-model-recurrent, cost-model-memory]
---
kind: Deployment
name: v4dp
pools:
  - role: colocated
    nodes: 1
    parallel: {tp: 1, pp: 1, dp: 8, enable_expert_parallel: true}
    engine: {vllm_build: %s, max_num_seqs: 512, max_num_batched_tokens: 2048, max_model_len: 16384, enable_prefix_caching: false, kv_cache_dtype: fp8, block_size: 256, gpu_memory_utilization: 0.95%s}
pricing: {core: layered}
`, chip, build, engine))
}

// lockstep is the longest rank's time of a decode step in which the ranks hold these requests.
func lockstep(m *Model, held ...int) (most int64) {
	ranks := make([][]ReqShape, len(held))
	for i, n := range held {
		for range n {
			ranks[i] = append(ranks[i], ReqShape{Scheduled: 1, Computed: 1500, PromptLen: 1000})
		}
	}
	for _, d := range m.StepTimesAcrossDPOfStep(ranks, false) {
		most = max(most, d)
	}
	return most
}

// GIVEN DeepSeek-V4-Pro on eight ranks of nine requests or fewer, which vLLM captures no graph of
// WHEN the widest rank holds nine
// THEN the step takes what it takes with sixteen on the widest rank, the next graph's size: every rank runs in that graph and
// sends its rows to the experts; and with eight on every rank, a graph's own size, it takes less.
func TestEveryRankRunsInTheWidestRanksGraph(t *testing.T) {
	m := v4DP(t, "h200", "deepseek-v4-v0.26", ", moe_backend: marlin, compilation_config: {cudagraph_mode: FULL_DECODE_ONLY}")
	nine, sixteen, eight := lockstep(m, 9, 8, 8, 8, 8, 8, 8, 7), lockstep(m, 16, 8, 8, 8, 8, 8, 8, 7), lockstep(m, 8, 8, 8, 8, 8, 8, 8, 8)
	if d := float64(nine)/float64(sixteen) - 1; d < -0.01 || d > 0.01 {
		t.Errorf("a widest rank of nine takes %d us, of sixteen %d", nine, sixteen)
	}
	if float64(nine) < 1.1*float64(eight) {
		t.Errorf("a widest rank of nine takes %d us, eight on every rank %d", nine, eight)
	}
}
