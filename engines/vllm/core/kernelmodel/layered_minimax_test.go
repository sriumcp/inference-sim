package kernelmodel

import (
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/layeredtest"
	"math"
	"os"
	"path/filepath"
	"testing"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/contracts/kernel"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/layeredtest/r3"
	mm "github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/moe"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/op"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/op/forward"
)

// minimaxRoleOps maps MiniMax-M2's forward roles to round 3's ops (layers_minimax_m2, head_ops).
var minimaxRoleOps = map[string][]string{
	plan.RoleLinear: {"qkv_proj", "o_proj"}, plan.RoleQKNorm: {"qk_norm"}, plan.RoleKVWrite: {"kv_write"},
	plan.RoleAttention: {"attn_decode", "attn_prefill"}, plan.RoleGateFP32: {"router"}, plan.RoleExperts: {"moe"},
	plan.RoleAllReduceNorm: {"ar_norm"}, plan.RoleEmbedding: {"embedding"}, plan.RoleFinalNorm: {"final_norm"},
	plan.RoleLMHead: {"lm_head"}, plan.RoleLogitsGather: {"logits_all_gather"}, plan.RoleSampler: {"sampler"},
	plan.RolePrepareInputs: {"prepare_inputs"},
}

// GIVEN round 3's per-op prices of every fixture step of MiniMax-M2.5 at TP 4 (expert parallelism
// 1: the Triton experts; FlashInfer swap-AB / DeepGEMM block-FP8 linears; the fp32 gate; the
// Lamport q/k norm; FlashInfer's fused top-k/top-p sampler at a temperature other than 1)
// WHEN the engine's lowered forward is priced role by role through Layers 5-3 at θ
// THEN every role's device and host sums equal round 3's to 1e-9, except the stated deviations:
// the experts' device time (routing at its expectation, round 3 a five-draw mean; naive block
// assignment's torch.full, which round 3 did not price, fused_moe.py:1798-1808@3b3ffc97), the gate's
// (round 3 charged the fp32 weight's read to the split-K reduction too). The rotary is not
// compared: the catalog graph has no rotary_dim (round 3 read 64 from config.json), so the
// layered core rotates the full head dim.
func TestLayeredMiniMaxRolesMatchTheRound3Ops(t *testing.T) {
	round3Cublas(t)
	roleParity(t, r3.LoadFile(t, "r3_minimax_m25_fixture.json.gz"), minimaxScenarioDoc, minimaxRoleOps,
		map[string]float64{plan.RoleExperts + " G": 0.07, plan.RoleKVWrite + " H": eagerAttentionBar, plan.RoleGateFP32 + " G": 0.10})
}

const minimaxScenarioDoc = `kind: Scenario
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
    parallel: {tp: 4, pp: 1, dp: 1}
    engine: {max_num_seqs: 1024, max_num_batched_tokens: 8192, max_cudagraph_capture_size: 512, enable_prefix_caching: false, max_model_len: 131072, moe_backend: triton, block_size: 64,
      override_generation_config: {temperature: 0.7, top_k: 40, top_p: 0.95}}
`

// GIVEN round 3's frozen step prices of MiniMax-M2.5 at TP 4 (31 batches: decode, prefill, mixed)
// WHEN the engine builds the layered core for the same deployment, without the eager steps' custom-op
// Python round 3 never priced (TestMiniMaxEagerStepPaysTheCustomOpsPython), and prices each batch
// THEN a step outside a full graph is within 4.5% of round 3's and a full-graph decode within 12%: the roles above compose to the
// recipe's step, the gap being the Triton experts and the all-reduce, both counted from their code since.
func TestLayeredMiniMaxStepMatchesTheRound3Recipe(t *testing.T) {
	t.Setenv("BLIS_CATALOG", layeredtest.UniformCatalog(t))
	t.Setenv("BLIS_REGISTRY", layeredtest.Round3Registry(t)) // a θ without the optional host terms
	fx := r3.LoadFile(t, "r3_minimax_m25_fixture.json.gz")
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "s.yaml"), []byte(minimaxScenarioDoc), 0o644); err != nil {
		t.Fatal(err)
	}
	r := DefaultRepos()
	r.Scenarios = dir
	m, err := Open("s.yaml", r)
	if err != nil {
		t.Fatal(err)
	}
	low := m.Lowered()
	recipe := withoutEagerHost(low.Plan) // round 3 predates the eager custom ops' Python
	round3Host(&recipe)                  // and counts two pieces a layer, 12 glue frames and the FA pair
	core, err := m.layered.core(&recipe)
	if err != nil {
		t.Fatal(err)
	}
	worst := map[bool]float64{}
	for _, st := range fx.Configs[0].Steps {
		if oneTokenPrefillBatch(st.Batch) {
			continue // round 3 ran these piecewise; vLLM's dispatcher (and the core) a full graph
		}
		var reqs []kernel.ReqShape
		for _, b := range st.Batch {
			prompt := b[1] + b[0]
			if b[0] == 1 && b[1] > 0 {
				prompt = b[1]
			}
			reqs = append(reqs, kernel.ReqShape{Scheduled: b[0], Computed: b[1], PromptLen: prompt})
		}
		got := core.StepTime(kernel.Batch{Reqs: reqs}).Overlap.Seconds()
		e := got/st.T - 1
		worst[st.Mode == "FULL"] = math.Max(worst[st.Mode == "FULL"], math.Abs(e))
		t.Logf("%s B %d: got %.1f us want %.1f us (%+.2f%%)", st.Mode, len(st.Batch), got*1e6, st.T*1e6, 100*e)
	}
	if worst[true] > 0.12 || worst[false] > 0.045 {
		t.Errorf("worst step error %.2f%% in a full graph, %.2f%% outside", 100*worst[true], 100*worst[false])
	}
}

func oneTokenPrefillBatch(b [][2]int) bool {
	for _, r := range b {
		if r[0] != 1 || r[1] != 0 {
			return false
		}
	}
	return len(b) > 0
}

// GIVEN MiniMax-M2.5's lowered forward (sigmoid scores with a correction bias, minimax_m2.py:84-99)
// WHEN the experts entry is lowered and dispatched
// THEN the routing runs topk_sigmoid, never the softmax kernel (round 3's fused_topk_bias).
func TestLayeredMiniMaxRoutesBySigmoid(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "s.yaml"), []byte(minimaxScenarioDoc), 0o644); err != nil {
		t.Fatal(err)
	}
	r := DefaultRepos()
	r.Scenarios = dir
	m, err := Open("s.yaml", r)
	if err != nil {
		t.Fatal(err)
	}
	low := m.Lowered()
	p := &low.Plan
	ls, err := layers(p)
	if err != nil {
		t.Fatal(err)
	}
	o := ls.Ops.(*forward.Lowerer)
	h := r3.NewHarness(t, o.Rows(), ls.Dispatch)
	h.Source = ls.Facts
	var s op.Shape
	s.Tokens, s.Requests, s.Padded, s.Launch = 8, 8, 8, plan.LaunchGraph
	h.Ctx.Launch = s.Launch
	for i := range p.Forward {
		l := &p.Forward[i]
		if l.Role != plan.RoleExperts {
			continue
		}
		probs, err := o.Counts(l, &s.Counts, nil)
		if err != nil {
			t.Fatal(err)
		}
		var sig, soft int
		for _, d := range h.Detail(t, probs) {
			switch d.Instance.Kernel {
			case mm.KernelTopkSigmoid:
				sig++
			case mm.KernelTopkSoftmax:
				soft++
			}
		}
		if sig != 1 || soft != 0 {
			t.Fatalf("layer %d: %d sigmoid and %d softmax routing launches", l.Layer, sig, soft)
		}
		return
	}
	t.Fatal("no experts entry")
}
