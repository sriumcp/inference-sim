package kernelmodel

import (
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/contracts/kernel"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/layeredtest/r3"
	mm "github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/moe"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/op"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/op/forward"
)

// kimiRoleOps maps Kimi-K2.5's forward roles to round 3's ops (layers_kimi_k25, head_ops).
var kimiRoleOps = map[string][]string{
	plan.RoleLinear: {"fused_qkv_a_proj", "q_b_proj", "o_proj"}, plan.RoleMLANorms: {"qkv_a_norms"},
	plan.RoleRotary: {"rope"}, plan.RoleMLAKVWrite: {"kv_write"}, plan.RoleMLAAttention: {"mla_decode", "mla_prefill"},
	plan.RoleRouter: {"router"}, plan.RoleExperts: {"moe"}, plan.RoleGatedMLP: {"shared_expert", "mlp"},
	plan.RoleAllReduceNorm: {"ar_norm"}, plan.RoleEmbedding: {"embedding"}, plan.RoleFinalNorm: {"final_norm"},
	plan.RoleLMHead: {"lm_head"}, plan.RoleLogitsGather: {"logits_all_gather"}, plan.RoleSampler: {"sampler"},
	plan.RolePrepareInputs: {"prepare_inputs"},
}

const kimiScenarioDoc = `kind: Scenario
name: parity
model: kimi-k2.5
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
    parallel: {tp: TP, pp: 1, dp: 1}
    engine: {max_num_seqs: 1024, max_num_batched_tokens: 8192, max_cudagraph_capture_size: 512, enable_prefix_caching: true, block_size: 64}
`

// GIVEN round 3's per-op prices of every fixture step of Kimi-K2.5 at TP 8 (MLA on FLASH_ATTN_MLA with
// its 512-token reorder split; int4 group-32 experts on Humming priced as Marlin; the grouped top-k;
// the bf16 shared expert on the side stream at most 256 tokens)
// WHEN the engine's lowered forward is priced role by role through Layers 5-3 at θ
// THEN every role's device and host sums equal round 3's to 1e-9, except the experts' device time
// (routing at its expectation, round 3 a five-draw mean) and the latent KV write's host share: outside
// a full graph the attention split ops' Python work rides on it (plan.HostActions.EagerAttention, the
// FA3 path's counts), which round 3's Kimi recipe did not charge (kv_store has no host ops).
func TestLayeredKimiRolesMatchTheRound3Ops(t *testing.T) {
	Round3MarlinIssue(t)
	round3Cublas(t)
	round3Attributions(t)
	roleParity(t, r3.LoadFile(t, "r3_kimi_k25_fixture.json.gz"), kimiScenarioDoc, kimiRoleOps,
		map[string]float64{plan.RoleExperts + " G": 0.05, plan.RoleMLAKVWrite + " H": 100})
}

// GIVEN round 3's frozen step prices of Kimi-K2.5 at TP 8 (decode, prefill, mixed)
// WHEN the engine builds the layered core for the same deployment and prices each batch
// THEN every step is within 3% of round 3's, once round 3's serial shared expert is taken off at the
// steps where vLLM runs it on the auxiliary stream (at most 256 tokens, shared_experts.py:74-139@3b3ffc97):
// round 3 marked it stream 1 but priced streams apart only within one op (stepmodel.price_launches_ref),
// so its step summed it; the composer overlaps it with the routed experts of the same layer. A step past the capture ceiling
// may be longer than round 3's: its recipe left out the Python such a step runs (kimiEagerHost).
func TestLayeredKimiStepMatchesTheRound3Recipe(t *testing.T) {
	Round3MarlinIssue(t)
	round3Attributions(t)
	fx := r3.LoadFile(t, "r3_kimi_k25_fixture.json.gz")
	dir := t.TempDir()
	doc := []byte(strings.ReplaceAll(kimiScenarioDoc, "TP", "8"))
	if err := os.WriteFile(filepath.Join(dir, "s.yaml"), doc, 0o644); err != nil {
		t.Fatal(err)
	}
	r := DefaultRepos()
	r.Scenarios = dir
	m, err := Open("s.yaml", r)
	if err != nil {
		t.Fatal(err)
	}
	worst := 0.0
	for _, st := range fx.Configs[0].Steps {
		if oneTokenPrefillBatch(st.Batch) {
			continue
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
		want := st.T
		if se, ok := st.Ops["L:attn_moe/shared_expert"]; ok && len(se.Key) > 0 && se.Key[0] <= 256 && st.T == st.G {
			want -= se.Rep * se.G
		}
		e := got/want - 1
		if st.Mode == "EAGER" {
			e = min(e, 0)
		}
		worst = math.Max(worst, math.Abs(e))
		t.Logf("%s B %d: got %.1f us want %.1f us (%+.2f%%)", st.Mode, len(st.Batch), got*1e6, want*1e6, 100*e)
	}
	if worst > 0.03 {
		t.Errorf("worst step error %.2f%%", 100*worst)
	}
}

// GIVEN Kimi-K2.5 (DeepseekV2 grouped top-k routing, int4 group-32 experts) on the layered core
// WHEN a routed-expert entry is lowered for a decode step
// THEN its routing runs the grouped top-k kernel, never a plain softmax top-k, and its expert gemms
// read int4 weights with group-32 scales.
func TestLayeredKimiRoutesByGroupedTopk(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "s.yaml"), []byte(strings.ReplaceAll(kimiScenarioDoc, "tp: TP", "tp: 8")), 0o644); err != nil {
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
		var grouped, soft, int4 int
		for _, d := range h.Detail(t, probs) {
			switch d.Instance.Kernel {
			case mm.KernelGroupedTopk:
				grouped++
			case mm.KernelTopkSoftmax:
				soft++
			}
		}
		for _, pr := range probs {
			if pr.Desc.Shape.Flags&mm.FlagScaleG32 != 0 {
				int4++
			}
		}
		if grouped != 1 || soft != 0 || int4 == 0 {
			t.Fatalf("layer %d: %d grouped and %d softmax routing launches, %d int4 group-32 problems", l.Layer, grouped, soft, int4)
		}
		return
	}
	t.Fatal("no experts entry")
}

// BenchmarkLayeredKimiSteadyDecode is ns per steady decode step of Kimi-K2.5 TP8 on the layered
// core for 64 vs 512 running requests and 1k vs 8k context: neither may grow with requests or
// context (DESIGN_R4's O(1) steady step).
func BenchmarkLayeredKimiSteadyDecode(b *testing.B) {
	dir := b.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "s.yaml"), []byte(strings.ReplaceAll(kimiScenarioDoc, "tp: TP", "tp: 8")), 0o644); err != nil {
		b.Fatal(err)
	}
	r := DefaultRepos()
	r.Scenarios = dir
	m, err := Open("s.yaml", r)
	if err != nil {
		b.Fatal(err)
	}
	k := m.Kernel()
	db, _ := k.(interface {
		DecodeBounds() ([]kernel.DecodeBound, bool)
	})
	var bounds []kernel.DecodeBound
	if db != nil {
		bounds, _ = db.DecodeBounds()
	}
	for _, n := range []int{64, 512} {
		for _, ctx := range []int{1024, 8192} {
			b.Run(fmt.Sprintf("requests=%d/context=%d", n, ctx), func(b *testing.B) {
				var batch kernel.Batch
				for range n {
					batch.Decodes.Add(ctx, bounds)
				}
				k.StepTime(batch)
				b.ReportAllocs()
				b.ResetTimer()
				for range b.N {
					k.StepTime(batch)
				}
			})
		}
	}
}
