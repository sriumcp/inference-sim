package kernelmodel

import (
	"math"
	"os"
	"path/filepath"
	"testing"

	"github.com/inference-sim/inference-sim/substrate/contracts/kernel"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/layeredtest/r3"
)

const dsv4ScenarioDoc = `kind: Scenario
name: parity
model: deepseek-v4-pro
engine: {kind: vllm}
cluster: {hardware: h200, nodes: 1, gpus_per_node: 8}
coefficients: [cost-model-primitives, cost-model-collectives, cost-model-host-overheads, cost-model-attention, cost-model-recurrent, cost-model-memory]
---
kind: Deployment
name: parity
pricing: {core: layered}
pools:
  - role: colocated
    nodes: 1
    parallel: {tp: 8, pp: 1, dp: 1}
    engine: {max_num_seqs: 512, max_num_batched_tokens: 512, enable_prefix_caching: false, max_model_len: 9472, kv_cache_dtype: fp8,
      compilation_config: {cudagraph_mode: FULL_DECODE_ONLY}}
`

func openDSV4(t *testing.T, doc string) *Model {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "s.yaml"), []byte(doc), 0o644); err != nil {
		t.Fatal(err)
	}
	r := DefaultRepos()
	r.Scenarios = dir
	m, err := Open("s.yaml", r)
	if err != nil {
		t.Fatal(err)
	}
	return m
}

// GIVEN round 3's frozen step prices of DeepSeek-V4-Pro at TP 8 (v0.25.1 branch of the recipe; 31
// batches: decode, prefill, mixed)
// WHEN the engine builds the layered core for the same deployment and prices each batch
// THEN every step is within 1% of round 3's (the roles compose to the recipe's step, side streams
// overlapping within each op as round 3's per-op max).
func TestLayeredDSV4StepMatchesTheRound3Recipe(t *testing.T) {
	fx := r3.LoadFile(t, "r3_dsv4_pro_fixture.json.gz")
	m := openDSV4(t, dsv4ScenarioDoc)
	worst := 0.0
	for _, st := range fx.Configs[0].Steps {
		if oneTokenPrefillBatch(st.Batch) {
			continue // round 3 ran these eagerly; vLLM's dispatcher (and the core) a full decode graph
		}
		var reqs []kernel.ReqShape
		for _, b := range st.Batch {
			prompt := b[1] + b[0]
			if b[0] == 1 && b[1] > 0 {
				prompt = b[1]
			}
			reqs = append(reqs, kernel.ReqShape{Scheduled: b[0], Computed: b[1], PromptLen: prompt})
		}
		got := float64(m.StepTimeOfShapes(reqs)) * 1e-6
		e := got/st.T - 1
		worst = math.Max(worst, math.Abs(e))
		t.Logf("%s B %d %v: got %.1f us want %.1f us (%+.2f%%)", st.Mode, len(st.Batch), st.Batch[:min(2, len(st.Batch))], got*1e6, st.T*1e6, 100*e)
	}
	if worst > 0.01 {
		t.Errorf("worst step error %.2f%%", 100*worst)
	}
}

// BenchmarkLayeredDSV4Step is one steady step of DeepSeek-V4-Pro's layered core (decode and mixed).
func BenchmarkLayeredDSV4Step(b *testing.B) { benchSteps(b, dsv4ScenarioDoc) }

func benchSteps(b *testing.B, doc string) {
	dir := b.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "s.yaml"), []byte(doc), 0o644); err != nil {
		b.Fatal(err)
	}
	r := DefaultRepos()
	r.Scenarios = dir
	m, err := Open("s.yaml", r)
	if err != nil {
		b.Fatal(err)
	}
	for _, c := range []struct {
		name string
		reqs []kernel.ReqShape
	}{
		{"decode64", repeatReq(kernel.ReqShape{Scheduled: 1, Computed: 2000, PromptLen: 1024}, 64)},
		{"mixed", append(repeatReq(kernel.ReqShape{Scheduled: 1, Computed: 2000, PromptLen: 1024}, 32),
			kernel.ReqShape{Scheduled: 480, Computed: 512, PromptLen: 1024})},
	} {
		b.Run(c.name, func(b *testing.B) {
			m.StepTimeOfShapes(c.reqs)
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				m.StepTimeOfShapes(c.reqs)
			}
		})
	}
}

func repeatReq(r kernel.ReqShape, n int) []kernel.ReqShape {
	out := make([]kernel.ReqShape, n)
	for i := range out {
		out[i] = r
	}
	return out
}

// BenchmarkLayeredMiniMaxStep is the same steps on MiniMax-M2.5's (the reference cost).
func BenchmarkLayeredMiniMaxStep(b *testing.B) { benchSteps(b, minimaxScenarioDoc) }
