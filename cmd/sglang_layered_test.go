// EXPERIMENTAL (DESIGN_R4 §2): the SGLang layered pricing core's assembly and plan.

package cmd

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/contracts/kernel"
	latencykernel "github.com/inference-sim/inference-sim/substrate/kernel"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/dispatch"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/motifs"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/op"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/op/forward"

	sgldispatch "github.com/inference-sim/inference-sim/engines/sglang/kernels/dispatch"
	sglanglower "github.com/inference-sim/inference-sim/engines/sglang/lower"
)

// The aliases Kimi-K2.5's plan has no row for.
var (
	trtAttentionAlias = [2]string{"flashinfer", "BatchPrefillWithPagedKVCacheWrapper[fa2]"}
	tritonMoEAlias    = [2]string{"vllm-csrc", "triton.moe[jit]"}
	deepGEMMAlias     = [2]string{"deep_gemm", "fp8_gemm_nt[jit]"}
	flashMLAAlias     = [2]string{"flashmla", "flash_mla_with_kvcache"}
	plannedMLAAlias   = [2]string{"flashinfer", "BatchMLAPagedAttentionWrapper[fa2]"}
)

const sglLayeredDir = "../testdata/kernel/sglang-layered"
const sglLayeredKimi = "kimi-k2.5-h200-tp8-sglang.yaml"

// sglangPool opens the scenario's pool with its plan lowered; core rewrites the pricing core.
func sglangPool(t *testing.T, core string) (latencykernel.Inputs, *latencykernel.Kernel) {
	t.Helper()
	return sglangPoolOf(t, sglLayeredKimi, core)
}

// sglangPoolOf is sglangPool for the scenario file name of sglLayeredDir.
func sglangPoolOf(t *testing.T, name, core string) (latencykernel.Inputs, *latencykernel.Kernel) {
	t.Helper()
	data, err := runData()
	if err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(filepath.Join(sglLayeredDir, name))
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	doc := strings.Replace(string(b), "pricing: {core: layered}", "pricing: {core: "+core+"}", 1)
	if err := os.WriteFile(filepath.Join(dir, "s.yaml"), []byte(doc), 0o644); err != nil {
		t.Fatal(err)
	}
	r := sglangRepos(dir, data)
	in, err := latencykernel.OpenInputs("s.yaml", r, 0)
	if err != nil {
		t.Fatal(err)
	}
	if in.Lowered == nil {
		if in.Lowered, err = r.Lower(in); err != nil {
			t.Fatal(err)
		}
	}
	// as the engine hands them over (sglang_engine.go)
	in.DraftFirstPassRows, in.DraftPassRequests = in.Lowered.Plan.Drafts.FirstPassRows, in.Lowered.Plan.Drafts.PassRequests
	k, err := latencykernel.NewGrouped(in, latencykernel.GroupWith(in.Rules))
	if err != nil {
		t.Fatal(err)
	}
	return in, k
}

func sglangLayered(t *testing.T) (latencykernel.Inputs, *latencykernel.Kernel, kernel.Kernel) {
	t.Helper()
	return sglangLayeredOf(t, sglLayeredKimi)
}

func sglangLayeredOf(t *testing.T, name string) (latencykernel.Inputs, *latencykernel.Kernel, kernel.Kernel) {
	t.Helper()
	in, k := sglangPoolOf(t, name, "layered")
	l, err := sglangLayeredKernel(in, k, sglangLayers{Rules: sgldispatch.Set, Facts: sgldispatch.Facts{Next: motifs.FactFree{}},
		Aliases: sglanglower.LayeredAliases(), RoleAliases: sglanglower.LayeredRoleAliases()})
	if err != nil {
		t.Fatal(err)
	}
	return in, k, l
}

func decodeBatch(b, ctx int) kernel.Batch {
	var x kernel.Batch
	for range b {
		x.Reqs = append(x.Reqs, kernel.ReqShape{Scheduled: 1, Computed: ctx, PromptLen: ctx})
	}
	return x
}

func prefillBatch(n int) kernel.Batch {
	return kernel.Batch{Reqs: []kernel.ReqShape{{Scheduled: n, PromptLen: n}}}
}

// GIVEN Kimi-K2.5 at tp 8 on SGLang under the layered core
// WHEN the pool is lowered
// THEN its forward is complete: every entry's role is in the closed vocabulary and has a Layer 5
// lowering, every row a role names through the aliases is a row of the plan, the plan states its
// host actions, and the standard core's launch changes are not stated twice.
func TestSGLangLayeredKimiPlanIsComplete(t *testing.T) {
	in, _, _ := sglangLayered(t)
	p := &in.Lowered.Plan
	if len(p.Forward) == 0 || len(p.ForwardRows) == 0 || !p.HostActions.Async || p.HostActions.Pieces <= 0 {
		t.Fatalf("forward %d entries, %d rows, host %+v", len(p.Forward), len(p.ForwardRows), p.HostActions)
	}
	if len(p.Launches) != 0 {
		t.Fatalf("a layered pool states launch changes %+v", p.Launches)
	}
	roles := map[string]bool{}
	for _, r := range plan.ForwardRoles {
		roles[r] = true
	}
	seen := map[string]int{}
	for _, l := range p.Forward {
		if !roles[l.Role] {
			t.Fatalf("entry role %q is not in plan.ForwardRoles", l.Role)
		}
		seen[l.Role]++
	}
	for _, r := range []string{plan.RoleMLAAttentionQV, plan.RoleExperts, plan.RoleGreedySampler, plan.RoleAllReduceNorm, plan.RoleHost} {
		if seen[r] == 0 {
			t.Errorf("no %s entry", r)
		}
	}
	if seen[plan.RoleMLAAttention] != 0 || seen[plan.RoleSampler] != 0 {
		t.Errorf("SGLang's forward names vLLM's latent attention or sampler: %v", seen)
	}
	o, err := forward.New(p)
	if err != nil {
		t.Fatal(err)
	}
	o.Aliases, o.RoleAliases = sglanglower.LayeredAliases(), sglanglower.LayeredRoleAliases()
	for from, to := range o.Aliases {
		if from == [2]string{"flashinfer", "cutlass_fused_moe"} {
			continue // the bf16 FlashInfer CUTLASS experts' row: held on Nemotron's plan (TestSGLangLayeredNemotronPlanIsComplete)
		}
		if from == [2]string{"flashinfer", "trtllm_gen_bmm"} {
			continue // Blackwell's experts' row: held on Qwen3.5's B200 plan (TestSGLangLayeredQwen35)
		}
		if from == [2]string{"vllm-csrc", "triton.attention[jit]"} {
			continue // the prefill's attention over selected tokens: held on Qwen3.8's plan (TestQwen38PaysForTheTokensItSelectsNotForItsContext)
		}
		if from == trtAttentionAlias || from == tritonMoEAlias || from == deepGEMMAlias || from == flashMLAAlias || from == plannedMLAAlias {
			continue // rows of other models: held on Qwen3.5's B200 plan and TestSGLangLayeredHopperBlockFP8
		}
		if _, err := o.RowFor(from[0], from[1]); err != nil {
			t.Errorf("alias %v -> %v: %v", from, to, err)
		}
	}
	ex := &plan.LoweredLayer{Role: plan.RoleExperts}
	for from := range o.RoleAliases[plan.RoleExperts] {
		if _, err := o.RowIn(ex, from[0], from[1]); err != nil {
			t.Errorf("experts alias %v: %v", from, err)
		}
	}
}

// GIVEN the same pool under the standard core
// THEN the plan states no forward and keeps its launch changes: the layered lowering changes no
// other pool's plan (R10).
func TestSGLangStandardPoolStatesNoForward(t *testing.T) {
	std, _ := sglangPool(t, "standard")
	lay, _ := sglangPool(t, "layered")
	if len(std.Lowered.Plan.Forward) != 0 || len(std.Lowered.Plan.ForwardRows) != 0 || std.Lowered.Plan.HostActions.Async ||
		std.Lowered.Plan.Host.AdmitsOnScheduler {
		t.Fatal("a standard pool states a layered forward, or admission in its steps")
	}
	if len(std.Lowered.Plan.Launches) == 0 {
		t.Fatal("the standard pool lost its fused launch changes")
	}
	a, b := std.Lowered.Plan, lay.Lowered.Plan
	b.Forward, b.ForwardRows, b.HostActions, b.Launches = a.Forward, a.ForwardRows, a.HostActions, a.Launches
	b.Host.AdmitsOnScheduler = false
	if !planEqual(a, b) {
		t.Fatal("the layered lowering changed a plan field other than Forward, ForwardRows, HostActions, Launches and where admission runs")
	}
}

// GIVEN the layered core over the pool
// WHEN decode batches grow and contexts lengthen, and prefill chunks grow
// THEN every step costs time, a step never gets cheaper with more requests, more context or more
// prefill tokens, and the composed step never exceeds the serial sum of its terms.
func TestSGLangLayeredKimiStepLaws(t *testing.T) {
	_, _, l := sglangLayered(t)
	for _, ctx := range []int{1024, 8192, 8704} {
		prev := kernel.StepEstimate{}
		for _, b := range []int{1, 2, 4, 8, 16, 64} {
			e := l.StepTime(decodeBatch(b, ctx))
			if e.Overlap <= 0 || e.Overlap > e.NoOverlap {
				t.Fatalf("decode b %d ctx %d: overlap %v, serial %v", b, ctx, e.Overlap, e.NoOverlap)
			}
			if e.Overlap < prev.Overlap {
				t.Fatalf("decode ctx %d: %d requests %v < fewer requests %v", ctx, b, e.Overlap, prev.Overlap)
			}
			prev = e
		}
	}
	for _, b := range []int{1, 16} {
		if s, l2 := l.StepTime(decodeBatch(b, 1024)), l.StepTime(decodeBatch(b, 8704)); l2.Overlap < s.Overlap {
			t.Fatalf("decode b %d: a longer context is cheaper (%v < %v)", b, l2.Overlap, s.Overlap)
		}
	}
	prev := kernel.StepEstimate{}
	for _, n := range []int{512, 2048, 2049, 4096, 8192} {
		e := l.StepTime(prefillBatch(n))
		if e.Overlap < prev.Overlap {
			t.Fatalf("prefill %d tokens %v < fewer tokens %v", n, e.Overlap, prev.Overlap)
		}
		prev = e
	}
}

// planEqual compares two plans by their JSON form (the plan's fields are all serialisable data).
func planEqual(a, b plan.PoolPlan) bool {
	ja, ea := json.Marshal(a)
	jb, eb := json.Marshal(b)
	return ea == nil && eb == nil && string(ja) == string(jb)
}

// GIVEN the pool's latent attention entry (plan.RoleMLAAttentionQV) and the same entry read as vLLM's
// role (plan.RoleMLAAttention)
// WHEN a decode step runs in the full graph and a prefill chunk runs between captured pieces
// THEN the qv role drops exactly the concat copy, adds the eager wrapper's output copy of
// tokens x heads x latent elements only outside the full graph, keeps every other launch of vLLM's
// absorbed path, and refuses a request over its absorbed bound rather than pricing the MHA path.
func TestSGLangQVAttentionDropsTheConcatAndCopiesEagerOutputs(t *testing.T) {
	in, _, _ := sglangLayered(t)
	o, err := forward.New(&in.Lowered.Plan)
	if err != nil {
		t.Fatal(err)
	}
	o.Aliases, o.RoleAliases = sglanglower.LayeredAliases(), sglanglower.LayeredRoleAliases()
	var qv plan.LoweredLayer
	for _, l := range in.Lowered.Plan.Forward {
		if l.Role == plan.RoleMLAAttentionQV {
			qv = l
			break
		}
	}
	vl := qv
	vl.Role = plan.RoleMLAAttention
	kinds := func(ps []op.Problem) (n map[dispatch.ProblemKind]int) {
		n = map[dispatch.ProblemKind]int{}
		for _, p := range ps {
			n[p.Desc.Kind]++
		}
		return n
	}
	for _, c := range []struct {
		name   string
		launch plan.Launch
		reqs   []kernel.ReqShape
		tok    int64
	}{
		{"decode", plan.LaunchGraph, []kernel.ReqShape{{Scheduled: 1, Computed: 4096}, {Scheduled: 1, Computed: 4096}}, 2},
		{"prefill", plan.LaunchPiecewise, []kernel.ReqShape{{Scheduled: 2048}}, 2048},
	} {
		s := &op.Shape{Counts: op.Counts{Tokens: int(c.tok), Padded: int(c.tok), Requests: len(c.reqs), Launch: c.launch}, Prefill: c.reqs}
		pq, err := o.Context(&qv, s, nil)
		if err != nil {
			t.Fatal(err)
		}
		pv, err := o.Context(&vl, s, nil)
		if err != nil {
			t.Fatal(err)
		}
		kq, kv := kinds(pq), kinds(pv)
		ewq := kv[dispatch.ProblemElementwise] - 1 // the concat dropped
		var out []op.Problem
		if c.launch != plan.LaunchGraph {
			ewq++ // the output copy added
			for _, p := range pq {
				if p.Desc.Kind == dispatch.ProblemElementwise {
					out = append(out, p)
				}
			}
			want := c.tok * int64(qv.Shape.Heads) * int64(qv.Shape.HeadDim)
			if len(out) != 1 || out[0].Desc.Shape.M != want {
				t.Errorf("%s: eager output copies %+v, want one of %d elements", c.name, out, want)
			}
		}
		if kq[dispatch.ProblemElementwise] != ewq || kq[dispatch.ProblemGEMM] != kv[dispatch.ProblemGEMM] || kq[dispatch.ProblemAttention] != kv[dispatch.ProblemAttention] {
			t.Errorf("%s: qv launches %v, vLLM's role %v", c.name, kq, kv)
		}
	}
	over := &op.Shape{Counts: op.Counts{Tokens: qv.Shape.Window + 1, Padded: qv.Shape.Window + 1, Requests: 1, Launch: plan.LaunchPiecewise},
		Prefill: []kernel.ReqShape{{Scheduled: qv.Shape.Window + 1}}}
	if _, err := o.Context(&qv, over, nil); err == nil {
		t.Error("a request over the absorbed bound was priced")
	}
}

// GIVEN the pool's greedy sampler entry
// WHEN steps of 1, 4 and 16 requests are lowered
// THEN it runs two launches outside any graph, the fp32 cast on the PyTorch row (reached through
// the engine's alias) and the argmax on the entry's row, both over requests x vocabulary elements.
func TestSGLangGreedySamplerCastsThenArgmaxesEveryRow(t *testing.T) {
	in, _, _ := sglangLayered(t)
	o, err := forward.New(&in.Lowered.Plan)
	if err != nil {
		t.Fatal(err)
	}
	o.Aliases, o.RoleAliases = sglanglower.LayeredAliases(), sglanglower.LayeredRoleAliases()
	var gs plan.LoweredLayer
	for _, l := range in.Lowered.Plan.Forward {
		if l.Role == plan.RoleGreedySampler {
			gs = l
		}
	}
	at, err := o.RowFor("pytorch", "aten")
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range []int{1, 4, 16} {
		ps, err := o.Counts(&gs, &op.Counts{Tokens: r, Padded: r, Requests: r, Launch: plan.LaunchGraph}, nil)
		if err != nil {
			t.Fatal(err)
		}
		bv := int64(r) * int64(gs.Shape.N)
		if len(ps) != 2 || ps[0].Row != at || ps[1].Row != o.Row(&gs) {
			t.Fatalf("%d requests: %d launches on rows %v, want the cast on %d then the argmax on %d", r, len(ps), ps, at, o.Row(&gs))
		}
		for _, p := range ps {
			if p.Desc.Shape.M != bv || p.Desc.Shape.Flags&motifs.FlagGraph != 0 {
				t.Errorf("%d requests: launch over %d elements, flags %x; want %d, eager", r, p.Desc.Shape.M, p.Desc.Shape.Flags, bv)
			}
		}
	}
}

const sglLayeredKimiDP8 = "kimi-k2.5-h200-tp8-dp8-sglang.yaml"

// GIVEN Kimi-K2.5 at tp 8 with attention data parallelism 8 on SGLang under the layered core
// WHEN the pool is lowered
// THEN every layer runs its attention whole on the rank (all 64 heads, no entry before the MLP
// collective), the residual norms are local, and its MLP (router, experts and shared expert, or the
// dense MLP) runs tensor-parallel between one gather and one scatter over the 8 ranks; the head
// gathers the sampled rows around the lm_head and logits all-gather alone; no all-reduce fusion runs.
func TestSGLangLayeredKimiDP8RunsTheMLPOverTheGatheredRows(t *testing.T) {
	in, _, _ := sglangLayeredOf(t, sglLayeredKimiDP8)
	p := &in.Lowered.Plan
	if _, err := forward.New(p); err != nil {
		t.Fatal(err)
	}
	inside, regions, layers := false, 0, map[int]bool{}
	mlp := map[string]bool{plan.RoleRouter: true, plan.RoleExperts: true, plan.RoleGatedMLP: true}
	head := map[string]bool{plan.RoleLMHead: true, plan.RoleLogitsGather: true}
	for _, l := range p.Forward {
		layers[l.Layer] = true
		switch l.Role {
		case plan.RoleDPGather:
			if l.Collective == nil || l.Collective.Group != 8 || inside {
				t.Fatalf("layer %d: gather %+v", l.Layer, l.Collective)
			}
			inside = true
			regions++
			continue
		case plan.RoleDPScatter:
			inside = false
			continue
		}
		if inside != (mlp[l.Role] || head[l.Role]) {
			t.Fatalf("layer %d: %s inside a gathered region %v", l.Layer, l.Role, inside)
		}
		if l.Collective != nil && l.Role != plan.RoleLogitsGather {
			t.Fatalf("layer %d: %s carries a collective %+v under attention data parallelism", l.Layer, l.Role, l.Collective)
		}
		if l.Role == plan.RoleMLAAttentionQV && l.Shape.Heads != 64 {
			t.Fatalf("layer %d: the attention runs %d heads, want all 64", l.Layer, l.Shape.Heads)
		}
		if l.KernelImpl.Variant == "trtllm_allreduce_fusion[jit]" {
			t.Fatalf("layer %d: the all-reduce fusion runs under attention data parallelism", l.Layer)
		}
	}
	// The MLP shards as at tp 8 alone: its entries are the tp-8 pool's, but for the shared expert's
	// side-stream bound, which runs over the group's gathered decode rows.
	tin, _, _ := sglangLayered(t)
	mlpOf := func(f []plan.LoweredLayer) []plan.PrimitiveShape {
		var out []plan.PrimitiveShape
		for _, l := range f {
			if mlp[l.Role] {
				s := l.Shape
				s.M = 0
				if l.Role == plan.RoleExperts {
					s.M = l.Shape.M
				}
				out = append(out, s)
			}
		}
		return out
	}
	if a, b := mlpOf(p.Forward), mlpOf(tin.Lowered.Plan.Forward); fmt.Sprint(a) != fmt.Sprint(b) {
		t.Fatalf("the gathered MLP shards unlike tp 8's:\n%v\n%v", a, b)
	}
	dual := func(f []plan.LoweredLayer) (m []int) {
		for _, l := range f {
			if l.Role == plan.RoleGatedMLP && l.Shape.M > 0 {
				m = append(m, l.Shape.M)
			}
		}
		return m
	}
	dm, tm := dual(p.Forward), dual(tin.Lowered.Plan.Forward)
	if len(dm) == 0 || len(dm) != len(tm) || dm[0] != 8*tm[0] {
		t.Fatalf("the shared expert's side-stream bound %v, want 8 x tp 8's %v (the group's decode rows)", dm, tm)
	}
	if regions != len(layers)+1 {
		t.Fatalf("%d gathered regions over %d layers, want one a layer and the head's", regions, len(layers))
	}
}

// GIVEN the same pool
// WHEN a rank's decode and prefill steps are priced with the group's rows stated
// THEN a step is never cheaper when the group gathers more rows for the same rank (the MLP and the
// collectives run over the group's rows); and the step of a rank stating the group of 8 equal ranks
// costs what it costs unstated. (A rank's own requests at one group size are not a law: FA3's split
// heuristic over all 64 heads prices one request at 8704 tokens above two.)
func TestSGLangLayeredKimiDP8StepLaws(t *testing.T) {
	_, _, l := sglangLayeredOf(t, sglLayeredKimiDP8)
	for _, b := range []int{1, 2, 4, 16} {
		prev := kernel.StepEstimate{}
		for _, group := range []int{8 * b, 8*b + 8, 16 * b, 64 * b} {
			x := decodeBatch(b, 8704)
			x.GroupTokens = group
			e := l.StepTime(x)
			if e.Overlap <= 0 || e.Overlap < prev.Overlap {
				t.Fatalf("decode b %d: group %d rows %v < fewer rows %v", b, group, e.Overlap, prev.Overlap)
			}
			prev = e
		}
		x, y := decodeBatch(b, 8704), decodeBatch(b, 8704)
		y.GroupTokens = 8 * b
		if a, c := l.StepTime(x), l.StepTime(y); a.Overlap != c.Overlap || a.NoOverlap != c.NoOverlap {
			t.Fatalf("decode b %d: unstated %v, stated 8 x b %v", b, a.Overlap, c.Overlap)
		}
	}
	prev := kernel.StepEstimate{}
	for _, group := range []int{1024, 4096, 8192} {
		x := kernel.Batch{Reqs: []kernel.ReqShape{{Scheduled: 1024, Computed: 4096, PromptLen: 8192}}, GroupTokens: group}
		e := l.StepTime(x)
		if e.Overlap < prev.Overlap {
			t.Fatalf("prefill: group %d rows %v < fewer rows %v", group, e.Overlap, prev.Overlap)
		}
		prev = e
	}
}

// GIVEN the DP8 pool's decode step of one request on this rank, the group's other 7 rows stated
// alike (idle ranks' dummy rows) or not
// THEN the alike rows load fewer experts, so the step costs less than with one alike row (the same
// gather mode) or none.
func TestSGLangLayeredKimiDP8AlikeRowsLoadFewerExperts(t *testing.T) {
	_, _, l := sglangLayeredOf(t, sglLayeredKimiDP8)
	x := decodeBatch(1, 8704)
	x.GroupTokens = 8
	free := l.StepTime(x)
	x.GroupAlikeTokens = 7
	alike := l.StepTime(x)
	x.GroupAlikeTokens = 1
	one := l.StepTime(x)
	// One alike row routes as one token, so 7 alike rows load fewer experts than 1 (both an idle rank, both
	// gathered MAX_LEN), and than none.
	if alike.Overlap >= one.Overlap || alike.Overlap >= free.Overlap {
		t.Fatalf("7 alike rows %v, 1 alike row %v, none %v", alike.Overlap, one.Overlap, free.Overlap)
	}
}
