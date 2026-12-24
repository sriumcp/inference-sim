// Original to blis-sglang.

package lower

import (
	"strconv"
	"strings"
	"testing"

	"github.com/inference-sim/inference-sim/engines/sglang/config"
	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/contracts/spec/deployment"
	"github.com/inference-sim/inference-sim/substrate/contracts/spec/model"
)

// SGLang c4af57ff serves Nemotron-3-Super (NemotronHForCausalLM) in bf16 and NVFP4 on the B200 and the H200
// (the oracle's cases nemotron3super-*); BLIS refused it, first as an architecture not lowered, then by its MoE
// runner and its Mamba2 state. Each checkpoint now resolves to the runner SGLang picks (TRT-LLM on SM100,
// FlashInfer CUTLASS for bf16 and Marlin for NVFP4 on SM90) and lowers to a plan whose routed experts and
// recurrent state are priced.
func TestNemotronSuperLowersUnderTheRunnerSGLangResolves(t *testing.T) {
	for _, tc := range []struct {
		model, chip, runner string
		experts             plan.KernelImpl
		routing             plan.MoERouting
	}{
		{"nemotron-3-super-120b-a12b-bf16", "b200", "flashinfer_trtllm", plan.KernelImpl{}, plan.RoutingFused},
		{"nemotron-3-super-120b-a12b-bf16", "h200", "flashinfer_cutlass", plan.ExpertsFlashInferCutlass, plan.RoutingSeparate},
		{"nemotron-3-super-120b-a12b-nvfp4", "b200", "flashinfer_trtllm", plan.KernelImpl{}, plan.RoutingFused},
		{"nemotron-3-super-120b-a12b-nvfp4", "h200", "marlin", plan.KernelImpl{}, plan.RoutingSeparate},
	} {
		in := PoolInput{Deployment: pool(t, 8, "mem_fraction_static: 0.85\ndisable_radix_cache: true\n"),
			Model: catalogGraph(t, tc.model), Chip: chipFile(t, tc.chip)}
		res, err := Resolve(in)
		if err != nil {
			t.Fatalf("%s on %s: %v", tc.model, tc.chip, err)
		}
		if res.Args.MoeRunnerBackend != tc.runner {
			t.Errorf("%s on %s: runner %q, SGLang resolves %q", tc.model, tc.chip, res.Args.MoeRunnerBackend, tc.runner)
		}
		low, err := Pool(in)
		if err != nil {
			t.Fatalf("%s on %s: %v", tc.model, tc.chip, err)
		}
		if low.Plan.MoE.Experts != tc.experts || low.Plan.MoE.Routing != tc.routing {
			t.Errorf("%s on %s: experts %+v routing %q, want %+v %q", tc.model, tc.chip, low.Plan.MoE.Experts, low.Plan.MoE.Routing, tc.experts, tc.routing)
		}
		if low.Plan.Cache.Recurrent != plan.RecurrentLatest || low.Plan.Cache.StateElementBytes != 4 {
			t.Errorf("%s on %s: recurrent %q at %v bytes, want the latest fp32 state", tc.model, tc.chip, low.Plan.Cache.Recurrent, low.Plan.Cache.StateElementBytes)
		}
	}
}

// A Mamba2 layer's state on one rank is mamba_cache_per_req's (configs/mamba_utils.py:116-125, 194-243@c4af57ff):
// the convolution state (intermediate + 2 n_groups state_size)/tp by conv_kernel-1 in bfloat16 and the temporal
// state num_heads/tp by head_dim by state_size in fp32. For Nemotron-3-Super (128 heads of 64, 8 groups, state 128,
// kernel 4) at tp 8 that is 1280*3*2 + 16*64*128*4 = 531968 bytes a layer, over its 40 Mamba2 layers.
func TestMamba2StatePerRequestIsSGLangsShape(t *testing.T) {
	g := catalogGraph(t, "nemotron-3-super-120b-a12b-bf16")
	layers := 0
	kinds := map[string]bool{}
	for _, lk := range g.LayerKinds {
		for _, n := range lk.Nodes {
			if n.Op == model.OpRecurrentUpdate {
				kinds[lk.ID] = true
			}
		}
	}
	for _, id := range g.Stack.Expand() {
		if kinds[id] {
			layers++
		}
	}
	got, err := StatePerRequestBytes(g, 8, nil)
	if err != nil {
		t.Fatal(err)
	}
	if want := int64(layers) * (1280*3*2 + 16*64*128*4); layers != 40 || got != want {
		t.Errorf("%d Mamba2 layers, %d bytes a request at tp 8, want 40 layers and %d", layers, got, want)
	}
	bf16 := "bfloat16"
	if half, err := StatePerRequestBytes(g, 8, &bf16); err != nil || half != int64(layers)*(1280*3*2+16*64*128*2) {
		t.Errorf("--mamba-ssm-dtype bfloat16: %d bytes, err %v", half, err)
	}
	// 8 groups do not divide over 16 ranks: SGLang replicates them to 16 (extra_groups_for_head_shards,
	// mamba_utils.py:29-38), so the convolution is (8192 + 2*16*128)/16 channels.
	if wide, err := StatePerRequestBytes(g, 16, nil); err != nil || wide != int64(layers)*((8192+2*16*128)/16*3*2+8*64*128*4) {
		t.Errorf("tp 16: %d bytes, err %v", wide, err)
	}
	// 128 heads do not divide over 256 ranks: refused by name.
	if _, err := StatePerRequestBytes(g, 256, nil); !isNotLowered(err) {
		t.Errorf("tp 256: err %v, want a named refusal", err)
	}
}

// --quantization modelopt_mixed on the Nemotron-3-Super NVFP4 checkpoint (a ModelOpt MIXED_PRECISION block over
// FP8 and NVFP4 nodes, its graph bf16 at the top level) is the checkpoint's own method: SGLang keeps it
// (_verify_quantization, configs/model_config.py:2371-2394@c4af57ff) and serves the weights as stored, so it lowers
// as the unstated run does. On a checkpoint that states another method SGLang raises its ValueError; on one that
// states none (bf16) the method would quantize at load, which stays refused by name.
func TestStatedModeloptMixedIsTheCheckpointsOwnMethod(t *testing.T) {
	block := "mem_fraction_static: 0.85\ndisable_radix_cache: true\n"
	nvfp4 := catalogGraph(t, "nemotron-3-super-120b-a12b-nvfp4")
	in := func(g *model.Graph, extra string) PoolInput {
		return PoolInput{Deployment: pool(t, 8, block+extra), Model: g, Chip: chipFile(t, "b200")}
	}
	want, err := Pool(in(nvfp4, ""))
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{"modelopt_mixed", "modelopt_fp4"} {
		got, err := Pool(in(nvfp4, "quantization: "+q+"\n"))
		if err != nil {
			t.Fatalf("quantization %s: %v", q, err)
		}
		if got.Plan.WeightFormat != want.Plan.WeightFormat || got.Plan.MoE != want.Plan.MoE {
			t.Errorf("quantization %s: format %q MoE %+v, unstated %q %+v", q, got.Plan.WeightFormat, got.Plan.MoE, want.Plan.WeightFormat, want.Plan.MoE)
		}
	}
	if _, err := Resolve(in(catalogGraph(t, "deepseek-r1-0528"), "quantization: modelopt_mixed\n")); err == nil ||
		!strings.Contains(err.Error(), "does not match the quantization method specified in the `quantization` argument (modelopt_mixed)") {
		t.Errorf("modelopt_mixed on an fp8 checkpoint: err %v, want SGLang's ValueError", err)
	}
	if _, err := Pool(in(catalogGraph(t, "nemotron-3-super-120b-a12b-bf16"), "quantization: modelopt_mixed\n")); !isNotLowered(err) {
		t.Errorf("modelopt_mixed on a bf16 checkpoint: err %v, want a named refusal", err)
	}
}

// GIVEN SGLang's start-up check on the prefill CUDA graph (cuda_graph_setup.py:700-722@c4af57ff): a
// decoder layer with no attention or Mamba mixer turns it off unless the model supports the hybrid
// prefill graph, which Nemotron-H does only on SM120 and on SM100 with the breakable backend
// (nemotron_h.py:853-862)
// WHEN Nemotron-3-Super (whose MoE-only layers have no such mixer) and a model whose every layer
// attends are lowered with the breakable prefill backend on the H200 and the B200
// THEN Nemotron's prefill runs eager on the H200 and the plan notes why; on the B200 it keeps the
// breakable graph; the all-attention model keeps it on both.
func TestAMoEOnlyLayerTurnsTheSM90PrefillGraphOff(t *testing.T) {
	for _, tc := range []struct {
		model, chip string
		eager       bool
	}{
		{"nemotron-3-super-120b-a12b-bf16", "h200", true},
		{"nemotron-3-super-120b-a12b-bf16", "b200", false},
		{"kimi-k2.5", "h200", false},
		{"kimi-k2.5", "b200", false},
	} {
		in := PoolInput{Deployment: pool(t, 8, "mem_fraction_static: 0.85\ndisable_radix_cache: true\ntrust_remote_code: true\n"),
			Model: catalogGraph(t, tc.model), Chip: chipFile(t, tc.chip)}
		res, err := Resolve(in)
		if err != nil {
			t.Fatalf("%s on %s: %v", tc.model, tc.chip, err)
		}
		if res.Args.CudaGraphConfig.Prefill.Backend != "breakable" {
			t.Fatalf("%s on %s: prefill backend %q resolved, the test needs breakable", tc.model, tc.chip, res.Args.CudaGraphConfig.Prefill.Backend)
		}
		low, err := Pool(in)
		if err != nil {
			t.Fatalf("%s on %s: %v", tc.model, tc.chip, err)
		}
		noted := false
		for _, n := range low.Notes {
			noted = noted || n.Name == "prefill_cuda_graph"
		}
		if got := low.Plan.Graphs.Other == plan.LaunchEager; got != tc.eager || noted != tc.eager {
			t.Errorf("%s on %s: prefill launch %q (noted %v), want eager %v", tc.model, tc.chip, low.Plan.Graphs.Other, noted, tc.eager)
		}
	}
}

// GIVEN Nemotron-3-Super on the H200 under SGLang's MTP (EAGLE, 3 steps, topk 1, 4 draft tokens) WHEN it is
// lowered THEN the plan states the drafter's forward (NemotronHForCausalLMMTP: the shared embedding, the
// two start norms, eh_proj, the speculator's attention and MoE layers, the shared head and a greedy
// sample, never a Mamba2 mixer) and one commit of the verified Mamba state over every Mamba layer; the
// same deployment without speculation states neither; and a tree (topk above 1), which the drafter
// forward does not lower, is refused by name.
func TestNemotronSuperMTPStatesItsDrafterAndTheStateCommit(t *testing.T) {
	base := "mem_fraction_static: 0.75\ndisable_radix_cache: true\n"
	spec := func(topk, tokens int) string {
		return base + "speculative_algorithm: EAGLE\nspeculative_num_steps: 3\nspeculative_eagle_topk: " +
			itoa(topk) + "\nspeculative_num_draft_tokens: " + itoa(tokens) + "\n"
	}
	lower := func(engine string) (*plan.PoolPlan, error) {
		d := pool(t, 8, engine)
		d.Pricing = &deployment.Pricing{Core: deployment.PricingLayered}
		low, err := Pool(PoolInput{Deployment: d, Model: catalogGraph(t, "nemotron-3-super-120b-a12b-bf16"), Chip: chipFile(t, "h200")})
		if err != nil {
			return nil, err
		}
		return &low.Plan, nil
	}
	commits := func(p *plan.PoolPlan) (n, layers int) {
		for _, l := range p.Forward {
			if l.Role == plan.RoleMamba2Commit {
				n, layers = n+1, l.Shape.Experts
			}
		}
		return n, layers
	}
	p, err := lower(spec(1, 4))
	if err != nil {
		t.Fatal(err)
	}
	if p.Drafts.Chain != 3 || p.Drafts.FirstPassRows != plan.FirstPassScheduled {
		t.Fatalf("drafts %+v", p.Drafts)
	}
	roles := map[string]int{}
	for _, l := range p.DraftLayers {
		if l.Role == "" {
			t.Fatalf("a drafter entry states no role: %+v", l)
		}
		roles[l.Role]++
	}
	for _, r := range []string{plan.RoleEmbedding, plan.RoleLinear, plan.RoleLMHead, plan.RoleGreedySampler} {
		if roles[r] == 0 {
			t.Errorf("the drafter has no %s entry: %v", r, roles)
		}
	}
	if roles[plan.RoleFinalNorm] < 2 || roles[plan.RoleMamba2Core] != 0 {
		t.Errorf("the drafter's norms %d and Mamba2 mixers %d, want the two start norms and none", roles[plan.RoleFinalNorm], roles[plan.RoleMamba2Core])
	}
	if n, layers := commits(p); n != 1 || layers != 40 {
		t.Errorf("%d commits over %d layers, want one over the 40 Mamba layers", n, layers)
	}
	q, err := lower(base)
	if err != nil {
		t.Fatal(err)
	}
	if n, _ := commits(q); n != 0 || len(q.DraftLayers) != 0 {
		t.Errorf("without speculation: %d commits, %d drafter entries", n, len(q.DraftLayers))
	}
	for _, bad := range []string{spec(2, 4)} {
		if _, err := lower(bad); err == nil {
			t.Errorf("%q: lowered, want a named refusal", bad)
		}
	}
}

// GIVEN the resolved MTP deployment WHEN any one condition of the drafter forward's chain fails (an
// algorithm other than EAGLE/NEXTN, draft tokens off steps + 1, a plan chain off the steps or a first pass
// not over the scheduled rows, a speculator other than the checkpoint's MTP, multi-layer EAGLE) THEN
// chainDrafts declines it, and it accepts the deployment itself.
func TestNemotronHDraftsAcceptsTheCheckpointsMTPChainOnly(t *testing.T) {
	d := pool(t, 8, "mem_fraction_static: 0.75\ndisable_radix_cache: true\nspeculative_algorithm: EAGLE\nspeculative_num_steps: 3\n"+
		"speculative_eagle_topk: 1\nspeculative_num_draft_tokens: 4\n")
	d.Pricing = &deployment.Pricing{Core: deployment.PricingLayered}
	in := PoolInput{Deployment: d, Model: catalogGraph(t, "nemotron-3-super-120b-a12b-bf16"), Chip: chipFile(t, "h200")}
	low, err := Pool(in)
	if err != nil {
		t.Fatal(err)
	}
	res, err := Resolve(in)
	if err != nil {
		t.Fatal(err)
	}
	if !chainDrafts(&res.Args, in.Model, &low.Plan) {
		t.Fatal("the checkpoint's MTP chain is declined")
	}
	str := func(s string) *string { return &s }
	num := func(n int) *int { return &n }
	for name, mut := range map[string]func(a *config.ServerArgs, g *model.Graph, p *plan.PoolPlan){
		"algorithm": func(a *config.ServerArgs, _ *model.Graph, _ *plan.PoolPlan) {
			a.SpeculativeAlgorithm = str("STANDALONE")
		},
		"draft width": func(a *config.ServerArgs, _ *model.Graph, _ *plan.PoolPlan) { a.SpeculativeNumDraftTokens = num(6) },
		"plan chain":  func(_ *config.ServerArgs, _ *model.Graph, p *plan.PoolPlan) { p.Drafts.Chain = 2 },
		"first pass": func(_ *config.ServerArgs, _ *model.Graph, p *plan.PoolPlan) {
			p.Drafts.FirstPassRows = plan.FirstPassPerRequest
		},
		"speculator": func(_ *config.ServerArgs, g *model.Graph, _ *plan.PoolPlan) {
			sp := *g.Speculator
			sp.Method = "eagle"
			g.Speculator = &sp
		},
		"multi-layer": func(a *config.ServerArgs, _ *model.Graph, _ *plan.PoolPlan) { a.EnableMultiLayerEagle = true },
	} {
		a, g, p := res.Args, *in.Model, low.Plan
		mut(&a, &g, &p)
		if chainDrafts(&a, &g, &p) {
			t.Errorf("%s: accepted", name)
		}
	}
}

func itoa(n int) string { return strconv.Itoa(n) }

// GIVEN Qwen3.5-397B under SGLang's MTP (3 steps, topk 1, 4 draft tokens) with the radix cache on, as InferenceX's
// agentic runs state it, WHEN it is lowered THEN the plan states the drafter's forward (Qwen3_5ForCausalLMMTP: one
// attention layer and no gated delta net) and one commit of the verified state over the 45 recurrent layers, and the
// verify's experts are sized for every drafted row; without speculation it states neither.
func TestQwen35MTPStatesItsDrafterAndTheStateCommit(t *testing.T) {
	base := "mem_fraction_static: 0.8\nquantization: fp8\nmoe_runner_backend: flashinfer_trtllm\nattention_backend: trtllm_mha\n"
	lower := func(engine string) *plan.PoolPlan {
		d := pool(t, 8, engine)
		d.Pricing = &deployment.Pricing{Core: deployment.PricingLayered}
		low, err := Pool(PoolInput{Deployment: d, Model: catalogGraph(t, "qwen3.5-397b-a17b-fp8"), Chip: chipFile(t, "b200")})
		if err != nil {
			t.Fatal(err)
		}
		return &low.Plan
	}
	commits := func(p *plan.PoolPlan) (layers []int) {
		for _, l := range p.Forward {
			if l.Role == plan.RoleMamba2Commit {
				layers = append(layers, l.Shape.Experts)
			}
		}
		return layers
	}
	p := lower(base + "speculative_algorithm: EAGLE\nspeculative_num_steps: 3\nspeculative_eagle_topk: 1\nspeculative_num_draft_tokens: 4\n")
	if p.Drafts.Chain != 3 {
		t.Fatalf("drafts %+v", p.Drafts)
	}
	roles := map[string]int{}
	for _, l := range p.DraftLayers {
		roles[l.Role]++
	}
	if roles[plan.RoleAttention] != 1 || roles[plan.RoleExperts] != 1 || roles[plan.RoleLMHead] != 1 || roles[plan.RoleGDNCore] != 0 {
		t.Errorf("the drafter's entries %v, want one attention, one experts, one head and no delta net", roles)
	}
	if c := commits(p); len(c) != 1 || c[0] != 45 {
		t.Errorf("commits over %v layers, want one over 45", c)
	}
	q := lower(base)
	if c := commits(q); len(c) != 0 || len(q.DraftLayers) != 0 {
		t.Errorf("without speculation: commits %v, %d drafter entries", c, len(q.DraftLayers))
	}
}
