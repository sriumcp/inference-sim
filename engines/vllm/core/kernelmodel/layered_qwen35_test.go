package kernelmodel

import (
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/inference-sim/inference-sim/substrate/contracts/kernel"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/layeredtest"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/layeredtest/r3"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/op"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/op/forward"
)

// qwen35RoleOps maps Qwen3.5's forward roles to round 3's ops (_arch_qwen_next.py layers_qwen3_5,
// step_extras, head_ops). Round 3 prices the norms with their all-reduces and the whole shared expert
// as single ops, so the linears, the norms, the plain all-reduces and the token streams form one key.
var qwen35RoleOps = map[string][]string{
	plan.RoleLinear + "+" + plan.RoleTokenStream + "+" + plan.RoleAllReduce + "+" + plan.RoleAllReduceNorm: {
		"in_proj_qkvz", "in_proj_ba", "out_proj", "qkv_proj", "o_proj", "shared_expert", "sigmoid_gate_mul",
		"moe_ar_input_norm", "post_mixer_ar_norm", "final_norm"},
	plan.RoleGDNStream: {"gated_norm", "qk_norm_rope_gate", "mamba_align_preprocess"},
	plan.RoleGDNCore:   {"gdn_core"}, plan.RoleKVWrite: {"kv_write"},
	plan.RoleAttention: {"attn_decode", "attn_prefill"},
	plan.RoleRouter:    {"router"}, plan.RoleExperts: {"moe"}, plan.RoleEmbedding: {"embedding"},
	plan.RoleLMHead: {"lm_head"}, plan.RoleLogitsGather: {"logits_all_gather"},
	plan.RoleSampler: {"sampler"}, plan.RolePrepareInputs: {"prepare_inputs"},
}

const qwen35ScenarioDoc = `kind: Scenario
name: parity
model: qwen3.5-397b-a17b-fp8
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
    engine: {max_num_seqs: 256, max_num_batched_tokens: 8192, enable_prefix_caching: true, language_model_only: true,
      override_generation_config: {temperature: 0.6, top_k: 20, top_p: 0.95}}
`

// GIVEN round 3's per-op prices of every fixture step of Qwen3.5-397B-A17B (block FP8) at TP 8 with
// expert parallelism (FlashInfer CUTLASS experts, breakable graphs, prefix caching)
// WHEN the engine's lowered forward is priced role by role through Layers 5-3 at θ
// THEN every role's device and host sums equal round 3's to 1e-9, except the stated deviations:
// the experts' device time within 18% and host within 10% (the evenly loaded rank and FlashInfer
// 0.7.6.post1's pad kernel, as for MiniMax-M2.5 under EP); the core's host within a factor of 10
// (the custom op's Python at each eager break, vllm/model_executor/layers/mamba/gdn_linear_attn.py,
// which round 3 did not count); the gdn streams' device time within 2% (the qk-norm-rope-gate
// rotates the full head: the catalog graph lacks partial_rotary_factor, a graph gap).
func TestLayeredQwen35RolesMatchTheRound3Ops(t *testing.T) {
	round3Cublas(t)
	roleParity(t, r3.LoadFile(t, "r3_qwen35_fp8_ep8_fixture.json.gz"), qwen35ScenarioDoc, qwen35RoleOps,
		map[string]float64{plan.RoleExperts + " G": 0.18, plan.RoleExperts + " H": 0.10,
			plan.RoleGDNCore + " H": 10, plan.RoleGDNStream + " G": 0.02})
}

// GIVEN round 3's frozen step prices of Qwen3.5-397B-A17B at TP 8, expert parallelism 8
// WHEN the engine's layered core prices each batch, round 3's aux-stream ops (the shared expert, and
// in_proj_ba in a graph) taken off at 256 tokens or fewer, where vLLM overlaps them on stream 1
// THEN every FULL step is within [-1%, +6%]; every
// piecewise step of at least 512 tokens and the 8192-token eager step within 1%; and no step below
// round 3's by more than 1% (the rest price the layers' Python at eager breaks, which round 3 omitted).
//
// Why the FULL bound is [-1%, +6%]: every role but the experts equals round 3's (role parity, above),
// so a FULL step's deviation is the experts'. Its cause is code: the pool prices the experts at its
// busiest expert-parallel rank, the balls-in-bins expectation (kernel.Batch.ExpertRankTokens,
// d19b0a462), where round 3 took the busiest of five drawn ranks, two different statistics of the
// same routing. Its width is not derived: +6% is the largest deviation measured on this fixture
// (+5.4% at 64 decoders) with margin, stated after the merge that brought the busiest rank in, and
// -1% the floor below which a FULL step would undercount a role. A change that moves either
// statistic must restate it from the experts role alone.
func TestLayeredQwen35StepMatchesTheRound3Recipe(t *testing.T) {
	t.Setenv("BLIS_CATALOG", layeredtest.UniformCatalog(t)) // round 3 took every expert as equally used
	fx := r3.LoadFile(t, "r3_qwen35_fp8_ep8_fixture.json.gz")
	m := openEP(t, strings.ReplaceAll(qwen35ScenarioDoc, "TP", "8"))
	for _, st := range fx.Configs[0].Steps {
		var reqs []kernel.ReqShape
		tokens := 0
		for _, b := range st.Batch {
			prompt := b[1] + b[0]
			if b[0] == 1 && b[1] > 0 {
				prompt = b[1]
			}
			tokens += b[0]
			reqs = append(reqs, kernel.ReqShape{Scheduled: b[0], Computed: b[1], PromptLen: prompt})
		}
		got := float64(m.StepTimeOfShapes(reqs)) * 1e-6
		want := st.T
		for name, o := range st.Ops {
			aux := strings.HasSuffix(name, "/shared_expert") || (strings.HasSuffix(name, "/in_proj_ba") && st.Mode != "EAGER")
			if aux && len(o.Key) > 0 && o.Key[0] <= 256 {
				want -= o.Rep * o.G
			}
		}
		e := got/want - 1
		t.Logf("%s B %d tokens %d: got %.1f us want %.1f us (%+.2f%%)", st.Mode, len(st.Batch), tokens, got*1e6, want*1e6, 100*e)
		switch {
		case st.Mode == "FULL":
			if e < -0.01 || e > 0.06 {
				t.Errorf("FULL B %d: %+.2f%% outside [-1%%, +6%%]", len(st.Batch), 100*e)
			}
		case (st.Mode == "PIECEWISE" && tokens >= 512) || tokens >= 8192:
			if math.Abs(e) > 0.01 {
				t.Errorf("%s B %d tokens %d: %+.2f%%", st.Mode, len(st.Batch), tokens, 100*e)
			}
		case e < -0.01:
			t.Errorf("%s B %d tokens %d: %+.2f%% below round 3", st.Mode, len(st.Batch), tokens, 100*e)
		}
	}
}

const qwen27Doc = `kind: Scenario
name: q27
model: MODEL
engine: {kind: vllm}
cluster: {hardware: h200, nodes: 1, gpus_per_node: 8}
coefficients: [cost-model-primitives, cost-model-collectives, cost-model-host-overheads, cost-model-attention, cost-model-recurrent, cost-model-memory]
---
kind: Deployment
name: q27
pricing: {core: layered}
pools:
  - role: colocated
    nodes: 1
    parallel: {tp: TP, pp: 1, dp: 1}
    engine: {max_model_len: 8192, max_num_seqs: 256, language_model_only: true, enable_prefix_caching: PC, EXTRA
      override_generation_config: {temperature: 0.6, top_k: 20, top_p: 0.95}}
`

func qwen27(model string, tp int, prefix bool, extra string) string {
	return strings.NewReplacer("MODEL", model, "TP", strconv.Itoa(tp), "PC", strconv.FormatBool(prefix), "EXTRA", extra).Replace(qwen27Doc)
}

// GIVEN Qwen3.8-27B (dense Qwen3.5 architecture: 48 value and 16 key heads of 128, conv width 4) at TP 1
// and 2, with and without prefix caching, with breakable graphs and under enforce_eager
// WHEN its forward is lowered
// THEN each gated-delta-net core carries this rank's heads and channels ((2·16+48)·128 over TP), its
// block size iff prefix caching; a piecewise step replays layers + 1 pieces (each layer breaks once);
// each layer's eager host work starts above the capture ceiling with graphs and at every size
// eager; in_proj_ba runs on stream 1 at 256 tokens or fewer exactly once per GDN layer under capture
// and never eager.
func TestLayeredQwen35LowersTheGatedDeltaNetLayers(t *testing.T) {
	for _, c := range []struct {
		tp            int
		prefix, eager bool
	}{{1, false, false}, {2, false, false}, {1, true, false}, {1, false, true}} {
		extra := ""
		if c.eager {
			extra = "enforce_eager: true,"
		}
		low := openEP(t, qwen27("qwen3.8-27b", c.tp, c.prefix, extra)).Lowered()
		layers := map[int]bool{}
		var cores, ba, eagerHosts int
		for _, l := range low.Plan.Forward {
			if l.Role == plan.RoleEmbedding || l.Role == plan.RoleLMHead {
				continue
			}
			layers[l.Layer] = true
			switch l.Role {
			case plan.RoleGDNCore:
				cores++
				s := l.Shape
				if s.Heads != 48/c.tp || s.KVHeads != 16/c.tp || s.HeadDim != 128 || s.N != (2*16+48)*128/c.tp || s.K != 4 {
					t.Errorf("tp %d: core shape %+v", c.tp, s)
				}
				if (s.Window > 0) != c.prefix {
					t.Errorf("prefix %v: core block %d", c.prefix, s.Window)
				}
			case plan.RoleLinear:
				if l.Stream == 1 {
					ba++
					if l.StreamMaxTokens != 256 {
						t.Errorf("in_proj_ba on stream 1 up to %d tokens, want 256", l.StreamMaxTokens)
					}
				}
			case plan.RoleEagerHost:
				eagerHosts++
				want := 0
				if !c.eager {
					want = 513
				}
				if len(l.EagerHostTerms()) != 1 || l.EagerHostTerms()[0].MinTokens != want {
					t.Errorf("eager %v: eager host terms %+v, want one from %d tokens", c.eager, l.EagerHostTerms(), want)
				}
			}
		}
		if cores == 0 || eagerHosts != len(layers) {
			t.Errorf("%+v: %d cores, %d eager host entries over %d layers", c, cores, eagerHosts, len(layers))
		}
		if want := cores; c.eager {
			if ba != 0 {
				t.Errorf("eager: %d entries on stream 1", ba)
			}
		} else if ba != want {
			t.Errorf("%+v: %d entries on stream 1, want one per GDN layer (%d)", c, ba, want)
		}
		if !c.eager && low.Plan.HostActions.Pieces != len(layers)+1 {
			t.Errorf("%+v: %d pieces, want %d layers + 1", c, low.Plan.HostActions.Pieces, len(layers))
		}
	}
}

// GIVEN Qwen3.8-27B at TP 1, with breakable graphs and under enforce_eager
// WHEN a decode step of each batch size is priced
// THEN the eager step costs more (every layer's Python runs), and both grow with the batch.
func TestLayeredQwen35EagerDecodeCostsMoreThanGraphed(t *testing.T) {
	g := openEP(t, qwen27("qwen3.8-27b", 1, false, ""))
	e := openEP(t, qwen27("qwen3.8-27b", 1, false, "enforce_eager: true,"))
	var lastG, lastE float64
	for _, b := range []int{1, 4, 16, 64, 256} {
		reqs := make([]kernel.ReqShape, b)
		for i := range reqs {
			reqs[i] = kernel.ReqShape{Scheduled: 1, Computed: 2000, PromptLen: 2000}
		}
		tg, te := float64(g.StepTimeOfShapes(reqs)), float64(e.StepTimeOfShapes(reqs))
		if te <= tg || tg < lastG || te < lastE {
			t.Errorf("batch %d: graphed %.0f eager %.0f (previous %.0f, %.0f)", b, tg, te, lastG, lastE)
		}
		lastG, lastE = tg, te
	}
}

// GIVEN Qwen3.6-35B-A3B, a Qwen3.5 MoE in bf16
// WHEN it is opened on the layered core
// THEN it is refused naming Layer 6 (the experts role has no bf16 lowering), not priced as something else.
func TestLayeredQwen35RefusesBF16Experts(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "s.yaml"), []byte(qwen27("qwen3.6-35b-a3b", 1, false, "")), 0o644); err != nil {
		t.Fatal(err)
	}
	r := DefaultRepos()
	r.Scenarios = dir
	if _, err := Open("s.yaml", r); err == nil || !strings.Contains(err.Error(), "block-FP8 weights only") {
		t.Fatalf("err = %v, want the Layer 6 bf16-experts refusal", err)
	}
}

// roleCost is one role's device and host time at a step shape on a plan, priced as roleParity prices it.
func roleCost(t *testing.T, p *plan.PoolPlan, s op.Shape, role string) (g, h float64) {
	t.Helper()
	ls, err := layers(p)
	if err != nil {
		t.Fatal(err)
	}
	o := ls.Ops.(*forward.Lowerer)
	hn := r3.NewHarness(t, o.Rows(), ls.Dispatch)
	hn.Source = ls.Facts
	hn.Ctx.Options = options(p)
	hn.Ctx.Launch = s.Launch
	for i := range p.Forward {
		l := &p.Forward[i]
		if l.Role != role {
			continue
		}
		probs, err := o.Context(l, &s, nil)
		if err != nil {
			t.Fatal(err)
		}
		dg, dh := hn.Price(t, probs)
		g, h = g+dg, h+dh
	}
	return g, h
}

// GIVEN Qwen3.8-27B at TP 1, its lowered plan and the same plan without the cores' eager host terms,
// and one step of 8 decoders launched as a full graph, piecewise and eager
// WHEN the gated-delta-net cores are priced on both plans
// THEN in the full graph the two plans price the same (the core runs inside the graph); piecewise
// and eager the lowered plan's host is larger by the custom op's Python at each eager break
// (vllm/model_executor/layers/mamba/gdn/qwen_gdn_linear_attn.py), by the same amount at both
// launches, and the device time is unchanged.
func TestLayeredQwen35CoreHostRunsOnlyOutsideAFullGraph(t *testing.T) {
	low := openEP(t, qwen27("qwen3.8-27b", 1, false, "")).Lowered()
	with := &low.Plan
	without := *with
	without.Forward = append([]plan.LoweredLayer(nil), with.Forward...)
	for i := range without.Forward {
		if without.Forward[i].Role == plan.RoleGDNCore {
			without.Forward[i].EagerHost = nil
		}
	}
	cost := func(p *plan.PoolPlan, launch plan.Launch) (float64, float64) {
		var s op.Shape
		for range 8 {
			s.Decodes.Add(2001, nil)
		}
		s.Tokens, s.Requests, s.Padded, s.Launch = 8, 8, 8, launch
		return roleCost(t, p, s, plan.RoleGDNCore)
	}
	var extra []float64
	for _, launch := range []plan.Launch{plan.LaunchGraph, plan.LaunchPiecewise, plan.LaunchEager} {
		g1, h1 := cost(with, launch)
		g0, h0 := cost(&without, launch)
		if g1 != g0 {
			t.Errorf("launch %v: device %.4g with the host terms, %.4g without", launch, g1, g0)
		}
		extra = append(extra, h1-h0)
	}
	if extra[0] != 0 || !(extra[1] > 0) || math.Abs(extra[1]-extra[2]) > 1e-12 {
		t.Errorf("the core's eager host adds %.4g in a full graph, %.4g piecewise, %.4g eager", extra[0], extra[1], extra[2])
	}
}
