// EXPERIMENTAL (DESIGN_R4 §2): the SGLang layered pricing core's assembly and plan.

package cmd

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/contracts/kernel"
	latencykernel "github.com/inference-sim/inference-sim/substrate/kernel"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/op/forward"

	sgldispatch "github.com/inference-sim/inference-sim/engines/sglang/kernels/dispatch"
	sglanglower "github.com/inference-sim/inference-sim/engines/sglang/lower"
)

const sglLayeredDir = "../testdata/kernel/sglang-layered"
const sglLayeredKimi = "kimi-k2.5-h200-tp8-sglang.yaml"

// sglangPool opens the scenario's pool with its plan lowered; core rewrites the pricing core.
func sglangPool(t *testing.T, core string) (latencykernel.Inputs, *latencykernel.Kernel) {
	t.Helper()
	data, err := runData()
	if err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(filepath.Join(sglLayeredDir, sglLayeredKimi))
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
	k, err := latencykernel.NewGrouped(in, latencykernel.GroupWith(in.Rules))
	if err != nil {
		t.Fatal(err)
	}
	return in, k
}

func sglangLayered(t *testing.T) (latencykernel.Inputs, *latencykernel.Kernel, kernel.Kernel) {
	t.Helper()
	in, k := sglangPool(t, "layered")
	l, err := sglangLayeredKernel(in, k, sglangLayers{Rules: sgldispatch.Set,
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
	if len(std.Lowered.Plan.Forward) != 0 || len(std.Lowered.Plan.ForwardRows) != 0 || std.Lowered.Plan.HostActions.Async {
		t.Fatal("a standard pool states a layered forward")
	}
	if len(std.Lowered.Plan.Launches) == 0 {
		t.Fatal("the standard pool lost its fused launch changes")
	}
	a, b := std.Lowered.Plan, lay.Lowered.Plan
	b.Forward, b.ForwardRows, b.HostActions, b.Launches = a.Forward, a.ForwardRows, a.HostActions, a.Launches
	if !planEqual(a, b) {
		t.Fatal("the layered lowering changed a plan field other than Forward, ForwardRows, HostActions and Launches")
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
