package kernelmodel

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/inference-sim/inference-sim/substrate/contracts/kernel"
)

// MiniMax-M3 runs uncompiled, so a step that carries a prefill above vLLM's capture ceiling pays
// Python dispatch for every op, and one at or below it pays it for each eager region of its
// breakable capture. NVIDIA's AISimulate iterations of M3 on b200 (vLLM 0.28.0, tp 4, concurrency 15)
// show 140 ms for every such step from 600 to 4,096 tokens, and 60 ms at or below 512 tokens; a decode
// step is 9 ms. The priced steps are checked against those measurements with a tolerance that
// excludes the older prices of 55 and 25 ms.
func TestM3PrefillStepsPayTheirPythonDispatchOnB200(t *testing.T) {
	y := "kind: Scenario\nname: q\nengine: {kind: vllm}\nmodel: minimax-m3-nvfp4\n" +
		"coefficients: [cost-model-primitives, cost-model-collectives, cost-model-host-overheads, cost-model-attention, cost-model-recurrent, cost-model-memory]\n" +
		"cluster:\n  hardware: b200\n  nodes: 1\n  gpus_per_node: 8\n---\nkind: Deployment\nname: q\npools:\n" +
		"  - role: colocated\n    nodes: 1\n    parallel: {tp: 4, pp: 1, dp: 1}\n    engine:\n" +
		"      block_size: 128\n      max_num_batched_tokens: 16384\n      max_num_seqs: 64\n      max_model_len: 1048576\n" +
		"      max_cudagraph_capture_size: 512\n      language_model_only: true\n      enable_prefix_caching: false\n"
	r := repos()
	r.Scenarios = t.TempDir()
	if err := os.WriteFile(filepath.Join(r.Scenarios, "q.yaml"), []byte(y), 0o644); err != nil {
		t.Fatal(err)
	}
	m, err := Open("q.yaml", r)
	if err != nil {
		t.Fatal(err)
	}
	step := func(prefill int) time.Duration {
		reqs := []kernel.ReqShape{{Scheduled: prefill, Computed: 100000, PromptLen: 100000 + prefill + 1024}}
		for i := 0; i < 3; i++ {
			reqs = append(reqs, kernel.ReqShape{Scheduled: 1, Computed: 150000, PromptLen: 150000})
		}
		return m.Kernel().StepTime(kernel.Batch{Reqs: reqs, DecodeThreshold: m.decodeThreshold, SMBudget: m.smBudget}).NoOverlap
	}
	if got := step(1024); got < 115*time.Millisecond || got > 170*time.Millisecond {
		t.Errorf("a 1,024-token prefill step with 3 decodes above the capture ceiling is priced %v, measured 140 ms", got)
	}
	if got := step(256); got < 45*time.Millisecond || got > 90*time.Millisecond {
		t.Errorf("a 256-token prefill step with 3 decodes within the capture ceiling is priced %v, measured about 60 ms", got)
	}
}
