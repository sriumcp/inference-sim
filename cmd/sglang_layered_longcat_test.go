// EXPERIMENTAL (DESIGN_R4 §2): LongCat-Flash-Lite on SGLang.

package cmd

import (
	"testing"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/contracts/kernel"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/dispatch"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/op"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/op/forward"

	sglanglower "github.com/inference-sim/inference-sim/engines/sglang/lower"
)

const longcatH200 = "longcat-flash-lite-fp8-h200-tp8-ep8-sglang.yaml"

// GIVEN LongCat-Flash-Lite over 8 ranks that split its experts
// WHEN the pool is lowered
// THEN each of its 14 layers has two attentions, two dense MLPs and one routed MoE of 32 local experts a rank; each of the five
// outputs is summed over the ranks, four before a norm and the MoE's alone, layer 0's first norm and the last layer's sum before
// the final norm aside; and the embedding gathers and sums twice.
func TestLongcatRunsTwoBlocksAndOneMoEALayer(t *testing.T) {
	in, _, _ := sglangLayeredOf(t, longcatH200)
	const layers = 14
	n, sums := map[string]int{}, 0
	for _, l := range in.Lowered.Plan.Forward {
		n[l.Role]++
		if (l.Role == plan.RoleAllReduceNorm || l.Role == plan.RoleAllReduce) && l.Collective != nil {
			sums++
		}
		if l.Role == plan.RoleExperts && (l.Shape.KVHeads != 8 || l.Shape.Experts != 256 || l.Shape.N != 1024 || l.Shape.Window != 128) {
			t.Fatalf("experts entry %+v", l)
		}
	}
	for role, want := range map[string]int{plan.RoleMLAAttentionQV: 2 * layers, plan.RoleGatedMLP: 2 * layers, plan.RoleExperts: layers, plan.RoleTopK: layers,
		plan.RoleAllReduceNorm: 4*layers + 1, plan.RoleAllReduce: layers, plan.RoleEmbedding: 2, plan.RoleBatchedLinear: 1} {
		if n[role] != want {
			t.Errorf("%d %s entries, want %d", n[role], role, want)
		}
	}
	if sums != 5*layers {
		t.Errorf("%d sums over the ranks, want %d", sums, 5*layers)
	}
}

// GIVEN that pool's routed experts
// WHEN a step runs
// THEN the third of a token's 12 picks that compute nothing all land on one rank's first expert, no routing kernel stands beside
// PyTorch's, and the router runs on cuBLAS below 128 tokens and on HPC-Ops from there.
func TestLongcatSendsItsZeroExpertsToOneRank(t *testing.T) {
	in, _, _ := sglangLayeredOf(t, longcatH200)
	o, err := forward.New(&in.Lowered.Plan)
	if err != nil {
		t.Fatal(err)
	}
	o.Aliases, o.RoleAliases = sglanglower.LayeredAliases(), sglanglower.LayeredRoleAliases()
	for _, tokens := range []int{1, 127, 128, 8192} {
		var routers []string
		c := &op.Counts{Tokens: tokens, Padded: tokens, Requests: 1, Launch: plan.LaunchGraph}
		for i := range in.Lowered.Plan.Forward {
			l := &in.Lowered.Plan.Forward[i]
			if l.Layer != 0 || !l.When.Holds(false, int64(tokens)) {
				continue
			}
			switch l.Role {
			case plan.RoleGateFP32:
				routers = append(routers, l.KernelImpl.Library)
			case plan.RoleExperts:
				ps, err := o.Counts(l, c, nil)
				if err != nil {
					t.Fatal(err)
				}
				for _, p := range ps {
					if p.Desc.Kind == dispatch.ProblemReduction || p.Desc.Kind == dispatch.ProblemGroupedGEMM && (p.Desc.Shape.Sink != 4 || p.Desc.Shape.Batch != 12) {
						t.Errorf("%d tokens: problem %+v", tokens, p)
					}
				}
			}
		}
		want := "cublas"
		if tokens >= 128 {
			want = "hpc-ops"
		}
		if len(routers) != 1 || routers[0] != want {
			t.Errorf("%d tokens: routers %v, want %s", tokens, routers, want)
		}
	}
}

// GIVEN that pool
// WHEN steps grow
// THEN no step gets cheaper.
func TestLongcatStepLaws(t *testing.T) {
	_, _, l := sglangLayeredOf(t, longcatH200)
	prev := kernel.StepEstimate{}
	for _, n := range []int{256, 1024, 4096, 8192} {
		e := l.StepTime(prefillBatch(n))
		if e.Overlap < prev.Overlap {
			t.Errorf("%d prompt tokens take %v, fewer took %v", n, e.Overlap, prev.Overlap)
		}
		prev = e
	}
	prev = kernel.StepEstimate{}
	for _, b := range []int{1, 2, 8, 16} {
		e := l.StepTime(decodeBatch(b, 8448))
		if e.Overlap < prev.Overlap {
			t.Errorf("%d decodes take %v, fewer took %v", b, e.Overlap, prev.Overlap)
		}
		prev = e
	}
}
