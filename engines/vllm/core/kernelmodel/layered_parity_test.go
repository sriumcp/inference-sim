package kernelmodel_test

import (
	"fmt"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/dispatch/cublas"
	"math"
	"os"
	"path/filepath"
	"testing"

	"github.com/inference-sim/inference-sim/engines/vllm/core/kernelmodel"
	"github.com/inference-sim/inference-sim/substrate/contracts/kernel"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/layeredtest"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/layeredtest/r3"
	motifmoe "github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/moe"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/motifs"
)

// layeredScenario is gpt-oss-120b on H200 at tp under the layered core, with the engine settings
// round 3's fixture was lowered at (max_num_seqs 1024, max_num_batched_tokens 8192, capture to
// 1024, the default MoE backend, asynchronous scheduling).
func layeredScenario(tp int) string {
	return fmt.Sprintf(`kind: Scenario
name: parity
model: gpt-oss-120b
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
    parallel: {tp: %d, pp: 1, dp: 1}
    engine: {max_num_seqs: 1024, max_num_batched_tokens: 8192, max_cudagraph_capture_size: 1024, enable_prefix_caching: false, max_model_len: 131072}
`, tp)
}

// GIVEN round 3's frozen step prices of gpt-oss-120b at TP 1-8 (31 batches each: decode, prefill
// and mixed; the pin recipe composed max(G, H + chain, update))
// WHEN the vLLM engine builds the layered core for the same deployment and prices each batch on round
// 3's host counts (round3Host: the pin has one piece a layer plus one and 10 glue frames)
// THEN the step time is within 3.5% of round 3's on every batch: the layers compose to the recipe's
// step, the remaining gap being the MoE routing's expected value (round 3 averaged five random
// draws) and the all-reduce, whose waits have been counted since.
func TestLayeredStepMatchesTheRound3Recipe(t *testing.T) {
	if s := cublas.NvjetSmallM; s { // round 3's cuBLAS rule at every M (DECODE_GAP §16)
		cublas.NvjetSmallM = false
		t.Cleanup(func() { cublas.NvjetSmallM = s })
	}
	if s := motifs.TokenWindow; s { // round 3's block-aligned FA3 window walk
		motifs.TokenWindow = false
		t.Cleanup(func() { motifs.TokenWindow = s })
	}
	// round 3's Marlin form and θ (PREREG3 amendment M): no lockstep path, h200-r11a
	l := motifmoe.MarlinLockstep
	motifmoe.MarlinLockstep = false
	t.Cleanup(func() { motifmoe.MarlinLockstep = l })
	// round 3's guessed matmul_ogs, before its form was measured (02d9b939)
	m3 := motifmoe.TritonMeasured
	motifmoe.TritonMeasured = false
	t.Cleanup(func() { motifmoe.TritonMeasured = m3 })
	kernelmodel.Round3MarlinIssue(t)
	t.Setenv("BLIS_REGISTRY", layeredtest.Round3Registry(t))
	t.Setenv("BLIS_CATALOG", layeredtest.UniformCatalog(t))
	fx := r3.Load(t)
	worst := 0.0
	for _, cfg := range fx.Configs {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "s.yaml"), []byte(layeredScenario(cfg.TP)), 0o644); err != nil {
			t.Fatal(err)
		}
		r := kernelmodel.DefaultRepos()
		r.Scenarios = dir
		m, err := kernelmodel.Open("s.yaml", r)
		if err != nil {
			t.Fatalf("tp %d: %v", cfg.TP, err)
		}
		for _, st := range cfg.Steps {
			if oneTokenPrefills(st.Batch) {
				// Round 3's geometry ran a step of one-token prompts piecewise (a decode needed a
				// context); vLLM's dispatcher keys a full graph on uniform query lengths alone, and
				// so does the core (kernel.Batch.UniformDecode): a known round-3 deviation, skipped.
				continue
			}
			var reqs []kernel.ReqShape
			for _, b := range st.Batch {
				// round 3's classifier: a decode schedules one token on a computed context
				prompt := b[1] + b[0]
				if b[0] == 1 && b[1] > 0 {
					prompt = b[1]
				}
				reqs = append(reqs, kernel.ReqShape{Scheduled: b[0], Computed: b[1], PromptLen: prompt})
			}
			got := kernelmodel.StepTimeOnRound3Host(t, m, reqs) // on round 3's host counts (round3Host)
			e := got/st.T - 1
			worst = math.Max(worst, math.Abs(e))
			t.Logf("tp %d %s B %d: got %.1f us want %.1f us (%+.2f%%) G %.1f H %.1f", cfg.TP, st.Mode, len(st.Batch), got*1e6, st.T*1e6, 100*e, st.G*1e6, st.H*1e6)
		}
	}
	if worst > 0.035 {
		t.Errorf("worst step error %.2f%%", 100*worst)
	}
	t.Logf("worst step error %.2f%%", 100*worst)
}

func oneTokenPrefills(b [][2]int) bool {
	for _, r := range b {
		if r[0] != 1 || r[1] != 0 {
			return false
		}
	}
	return len(b) > 0
}
