package kernelmodel

import (
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/layeredtest"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/inference-sim/inference-sim/substrate/contracts/kernel"
	"github.com/inference-sim/inference-sim/substrate/contracts/spec/routing"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/layeredtest/r3"
)

const minimaxEPScenarioDoc = `kind: Scenario
name: parity
model: minimax-m2.5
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
    parallel: {tp: TP, pp: 1, dp: 1, enable_expert_parallel: true}
    engine: {max_num_seqs: 1024, max_num_batched_tokens: 8192, max_cudagraph_capture_size: 512, enable_prefix_caching: false, max_model_len: 131072, block_size: 64,
      override_generation_config: {temperature: 0.7, top_k: 40, top_p: 0.95}}
`

// GIVEN round 3's per-op prices of every fixture step of MiniMax-M2.5 at TP 8 with expert parallelism 8 (FlashInfer
// CUTLASS block-scale experts, ep_size 8, no all-to-all at DP 1)
// WHEN the engine's lowered forward is priced role by role through Layers 5-3 at θ
// THEN every role but the experts and the gate equals round 3's to 1e-9. Stated deviations: the gate's as at TP 4;
// the experts' device time within 18% (the evenly loaded rank, kernel.Batch.ExpertRankTokens 0, where round 3 took
// the busiest of five drawn ranks: -17.5% at 8 tokens, within 2% from 64 up, TestLayeredMiniMaxEPStepMatchesTheRound3Recipe;
// and bf16 expanded and activated rows, where round 3 wrote 1 byte), their host within 10% (FlashInfer
// 0.7.6.post1's empty-rank pad kernel, one launch per layer round 3's 0.6.13 lacked).
func TestLayeredMiniMaxEPRolesMatchTheRound3Ops(t *testing.T) {
	round3Cublas(t)
	roleParity(t, r3.LoadFile(t, "r3_minimax_m25_ep8_fixture.json.gz"), minimaxEPScenarioDoc, minimaxRoleOps,
		map[string]float64{plan.RoleExperts + " G": 0.18, plan.RoleExperts + " H": 0.10, plan.RoleKVWrite + " H": eagerAttentionBar, plan.RoleGateFP32 + " G": 0.10})
}

func openEP(t *testing.T, doc string) *Model {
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

// GIVEN round 3's frozen step prices of MiniMax-M2.5 at TP 8, expert parallelism 8 (31 batches)
// WHEN the engine's layered core prices each batch with the evenly loaded rank, without the eager steps'
// custom-op Python round 3 never priced (TestMiniMaxEagerStepPaysTheCustomOpsPython) (the bare core, no drawn load:
// TestTheBusiestExpertRankReachesTheLayeredCore covers the busiest rank the pool prices)
// THEN every step with one decoder or at least 64 tokens, and every prefill and mixed step, is within 2% of round
// 3's; the decode steps of 2 to 32 decoders sit below round 3's by its busiest-rank routing statistic (logged, at
// most 11% below, never above).
func TestLayeredMiniMaxEPStepMatchesTheRound3Recipe(t *testing.T) {
	t.Setenv("BLIS_CATALOG", layeredtest.UniformCatalog(t))
	t.Setenv("BLIS_REGISTRY", layeredtest.Round3Registry(t)) // a θ without the optional host terms
	fx := r3.LoadFile(t, "r3_minimax_m25_ep8_fixture.json.gz")
	m := openEP(t, strings.ReplaceAll(minimaxEPScenarioDoc, "TP", "8"))
	low := m.Lowered()
	recipe := withoutEagerHost(low.Plan) // round 3 predates the eager custom ops' Python
	round3Host(&recipe)                  // and counts two pieces a layer, 12 glue frames and the FA pair
	even, err := m.layered.core(&recipe)
	if err != nil {
		t.Fatal(err)
	}
	for _, st := range fx.Configs[0].Steps {
		if oneTokenPrefillBatch(st.Batch) {
			continue // round 3 ran these piecewise; vLLM's dispatcher (and the core) a full graph
		}
		var reqs []kernel.ReqShape
		decode := true
		for _, b := range st.Batch {
			prompt := b[1] + b[0]
			if b[0] == 1 && b[1] > 0 {
				prompt = b[1]
			} else {
				decode = false
			}
			reqs = append(reqs, kernel.ReqShape{Scheduled: b[0], Computed: b[1], PromptLen: prompt})
		}
		got := even.StepTime(kernel.Batch{Reqs: reqs}).Overlap.Seconds()
		e := got/st.T - 1
		t.Logf("%s B %d: got %.1f us want %.1f us (%+.2f%%)", st.Mode, len(st.Batch), got*1e6, st.T*1e6, 100*e)
		if decode && len(st.Batch) > 1 && len(st.Batch) < 64 {
			if e > 0.005 || e < -0.11 {
				t.Errorf("%s B %d: %+.2f%% outside [-11%%, +0.5%%]", st.Mode, len(st.Batch), 100*e)
			}
			continue
		}
		if math.Abs(e) > 0.02 {
			t.Errorf("%s B %d: %+.2f%%", st.Mode, len(st.Batch), 100*e)
		}
	}
}

// GIVEN MiniMax-M2.5 at TP 8 with expert parallelism (Hopper block-FP8: FlashInfer CUTLASS under EP,
// fused_moe/oracle/fp8.py:128-138@3b3ffc97; no expert sharded, fused_moe/config.py FusedMoEParallelConfig.make)
// WHEN the layered forward is lowered, with moe_backend unset and with moe_backend triton, and at DP 2
// THEN every experts entry names flashinfer cutlass_fused_moe with the full 1536 intermediate and width 8; triton
// under EP and EP across DP ranks (all-to-all) are refused naming Layer 6.
func TestLayeredMiniMaxEPLowersFlashInferCutlass(t *testing.T) {
	m := openEP(t, strings.ReplaceAll(minimaxEPScenarioDoc, "TP", "8"))
	low := m.Lowered()
	n := 0
	for _, l := range low.Plan.Forward {
		if l.Role != plan.RoleExperts {
			continue
		}
		n++
		if l.KernelImpl.Library != "flashinfer" || l.KernelImpl.Variant != "cutlass_fused_moe" || l.Shape.N != 1536 || l.Shape.KVHeads != 8 {
			t.Fatalf("experts entry %+v", l)
		}
	}
	if n != 62 {
		t.Errorf("%d experts entries, want 62", n)
	}
	for _, c := range []struct{ from, to string }{
		{"block_size: 64,", "block_size: 64, moe_backend: triton,"},
		{"tp: TP, pp: 1, dp: 1", "tp: 4, pp: 1, dp: 2"},
	} {
		doc := strings.ReplaceAll(strings.Replace(minimaxEPScenarioDoc, c.from, c.to, 1), "TP", "8")
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "s.yaml"), []byte(doc), 0o644); err != nil {
			t.Fatal(err)
		}
		r := DefaultRepos()
		r.Scenarios = dir
		if _, err := Open("s.yaml", r); err == nil || !strings.Contains(err.Error(), "layer 6") {
			t.Errorf("%s: err %v, want a layer 6 refusal", c.to, err)
		}
	}
}

// GIVEN MiniMax-M2.5 TP8-EP8 on the layered core (FlashInfer CUTLASS experts, top-8 of 256 experts, 32 per rank)
// WHEN the pool prices steps, the busiest rank coming from today's routing resolution (DESIGN_R4 §2.8.8: one
// busiest rank, two cores), against the bare layered core given the batch's drawn load directly
// THEN under a stated token imbalance x (the CLI layer) the pool's step equals the bare core's at ExpertRankTokens =
// x·T·k/ep exactly (differential: the same knob reaches both cores), and at x 1 the evenly loaded core's; under the
// balls-in-bins default every decode step costs at least the evenly loaded one and a 4- to 32-decoder step more
// (monotone: the busiest rank holds at least the mean); and a load the batch states is priced as stated, not
// replaced.
func TestTheBusiestExpertRankReachesTheLayeredCore(t *testing.T) {
	doc := strings.ReplaceAll(minimaxEPScenarioDoc, "TP", "8")
	const k, ep = 8, 8
	open := func(o RoutingOverrides) (*Model, func(kernel.Batch) float64) {
		SetRoutingOverrides(o)
		t.Cleanup(func() { SetRoutingOverrides(RoutingOverrides{}) })
		m := openEP(t, doc)
		SetRoutingOverrides(RoutingOverrides{})
		low := m.Lowered()
		bare, err := m.layered.core(&low.Plan)
		if err != nil {
			t.Fatal(err)
		}
		return m, func(b kernel.Batch) float64 { return bare.StepTime(b).Overlap.Seconds() }
	}
	pool := func(m *Model, b kernel.Batch) float64 { return m.Kernel().StepTime(b).Overlap.Seconds() }
	for _, x := range []float64{1, 2} {
		m, bare := open(RoutingOverrides{CLI: &routing.Value{TokenImbalance: x, Source: "test"}})
		for _, n := range []int{1, 4, 16, 64} {
			b := kernel.Batch{Reqs: uniformDecodes(n, 2000)}
			want := b
			if x != 1 {
				want.ExpertRankTokens = int(x * float64(n*k/ep))
			}
			if got, w := pool(m, b), bare(want); got != w {
				t.Errorf("imbalance %g, %d decoders: the pool prices %.3f us, the bare core at %d rows %.3f us", x, n, got*1e6, want.ExpertRankTokens, w*1e6)
			}
		}
	}
	m, bare := open(RoutingOverrides{})
	for _, n := range []int{1, 4, 8, 32, 64, 256} {
		b := kernel.Batch{Reqs: uniformDecodes(n, 2000)}
		busy, even := pool(m, b), bare(b)
		if busy < even || (n >= 4 && n <= 32 && busy <= even) {
			t.Errorf("%d decoders: busiest rank %.3f us, evenly loaded %.3f us", n, busy*1e6, even*1e6)
		}
		stated := b
		stated.ExpertRankTokens = 3 * n
		if got, w := pool(m, stated), bare(stated); got != w {
			t.Errorf("%d decoders: a stated load of %d rows priced %.3f us by the pool, %.3f us by the core", n, 3*n, got*1e6, w*1e6)
		}
	}
}

// GIVEN MiniMax-M2.5 at TP 8 with its experts sliced by tensor parallelism, whose shard no longer
// fills the FP8 scale blocks (not lowered) WHEN its pool is opened THEN it is refused there,
// naming the experts, not at the run's first step; on the standard core it opens.
func TestADeploymentWhoseStepsCannotBePricedIsRefusedAtOpen(t *testing.T) {
	doc := strings.NewReplacer("TP", "8", "enable_expert_parallel: true", "enable_expert_parallel: false").Replace(minimaxEPScenarioDoc)
	open := func(doc string) error {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "s.yaml"), []byte(doc), 0o644); err != nil {
			t.Fatal(err)
		}
		r := DefaultRepos()
		r.Scenarios = dir
		_, err := Open("s.yaml", r)
		return err
	}
	if err := open(doc); err == nil || !strings.Contains(err.Error(), "experts entry") {
		t.Errorf("got %v, want a refusal naming the experts entry", err)
	}
	if err := open(strings.Replace(doc, "core: layered", "core: standard", 1)); err != nil {
		t.Errorf("the standard core refuses it: %v", err)
	}
}
