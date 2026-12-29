// EXPERIMENTAL (DESIGN_R4 §2): Kimi-K2.5 on SGLang's Blackwell kernels.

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

var kimiB200 = []string{"kimi-k2.5-b200-tp8-sglang.yaml", "kimi-k2.5-b200-tp8-dp8-sglang.yaml"}

// GIVEN Kimi-K2.5 on a B200 node, tensor parallel and with attention data parallelism over its ranks
// WHEN the pool is lowered
// THEN every int4 expert layer is FlashInfer's one call, which routes, no launch of SGLang's own router or Marlin stands
// beside it, and a rank's shared cache is attended with every head it holds: 8 at tensor parallelism 8, 64 under data parallelism.
func TestKimiOnBlackwellRunsItsInt4ExpertsInOneCall(t *testing.T) {
	for i, name := range kimiB200 {
		in, _, _ := sglangLayeredOf(t, name)
		heads, experts := []int{8, 64}[i], 0
		for _, l := range in.Lowered.Plan.Forward {
			switch l.Role {
			case plan.RoleExperts:
				experts++
				if l.KernelImpl.Library != "flashinfer-cubin" || l.Shape.Format.PayloadBits != 4 || l.Shape.Format.BlockElements != 32 || l.Shape.Experts != 384 || l.Shape.N != 256 {
					t.Fatalf("%s: experts entry %+v", name, l)
				}
			case plan.RoleMLAAttentionQV:
				if l.Shape.Heads != heads || l.Shape.Dtype != plan.DtypeBF16 {
					t.Fatalf("%s: attention entry %+v, want %d heads over a bf16 cache", name, l, heads)
				}
			}
		}
		if experts != 60 {
			t.Errorf("%s: %d expert layers, want 60", name, experts)
		}
	}
}

// GIVEN that pool's attention entry
// WHEN a decode, a captured prefill and a prefill past the captured sizes run
// THEN the decode joins its query for FlashInfer's generated kernel; the captured prefill hands FlashInfer's planned kernel the
// parts apart (attention_backend_handler.py handle_attention_trtllm_mla pins it to the absorbed path, and trtllm_mla_backend.py
// falls back); and the larger one expands the latent rows and attends with 192-wide keys (MHA_CHUNKED_KV).
func TestKimiOnBlackwellAttendsByHowTheStepIsLaunched(t *testing.T) {
	in, _, _ := sglangLayeredOf(t, kimiB200[0])
	o, err := forward.New(&in.Lowered.Plan)
	if err != nil {
		t.Fatal(err)
	}
	o.Aliases, o.RoleAliases = sglanglower.LayeredAliases(), sglanglower.LayeredRoleAliases()
	var entry *plan.LoweredLayer
	for i := range in.Lowered.Plan.Forward {
		if entry = &in.Lowered.Plan.Forward[i]; entry.Role == plan.RoleMLAAttentionQV {
			break
		}
	}
	planned, ok := o.RowOK(plannedMLAAlias[0], plannedMLAAlias[1])
	if !ok {
		t.Fatal("the plan names no planned kernel")
	}
	for _, c := range []struct {
		name     string
		launch   plan.Launch
		req      kernel.ReqShape
		planned  bool
		keys     int64 // the width of the attention's keys: the latent one, or a head's
		products int   // batched projections of the absorbed path, or the expansion
		joins    bool
	}{
		{"decode", plan.LaunchGraph, kernel.ReqShape{Scheduled: 1, Computed: 8192}, false, 512, 2, true},
		{"captured prefill", plan.LaunchPiecewise, kernel.ReqShape{Scheduled: 8192}, true, 512, 2, false},
		{"eager prefill", plan.LaunchEager, kernel.ReqShape{Scheduled: 16384}, false, 192, 1, false},
	} {
		n := c.req.Scheduled
		s := &op.Shape{Counts: op.Counts{Tokens: n, Padded: n, Requests: 1, Launch: c.launch}, Prefill: []kernel.ReqShape{c.req}}
		ps, err := o.Context(entry, s, nil)
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		var attended, products int
		joins := false
		for _, p := range ps {
			switch p.Desc.Kind {
			case dispatch.ProblemAttention:
				attended++
				if (p.Row == planned) != c.planned || p.Desc.Shape.N != c.keys {
					t.Errorf("%s: attention %+v", c.name, p)
				}
			case dispatch.ProblemGEMM:
				products++
			case dispatch.ProblemElementwise:
				joins = joins || p.Desc.Shape.M == int64(n*8*64) // the rotated parts of 8 heads' queries, 64 wide
			}
		}
		if attended != 1 || products != c.products || joins != c.joins {
			t.Errorf("%s: %d attention launches, %d products (want %d), joined query %t (want %t)", c.name, attended, products, c.products, joins, c.joins)
		}
	}
}

// GIVEN those pools
// WHEN steps grow, on either side of the largest captured prefill
// THEN no step gets cheaper; and two prompts of the captured size take longer one after the other in the graph than together in
// an eager step, whose multi-head attention is why SGLang turns these graphs off for the DeepSeek-V3 class
// (cuda_graph_hook.py:285-317@c4af57ff: a captured one "regresses prefill") and not for this one.
func TestKimiOnBlackwellStepLaws(t *testing.T) {
	for _, name := range kimiB200 {
		in, _, l := sglangLayeredOf(t, name)
		captured := int(in.Lowered.Plan.Graphs.Ceiling)
		for _, sizes := range [][]int{{256, 1024, captured / 2, captured}, {captured + 1, 2 * captured}} {
			if sizes[len(sizes)-1] > int(in.Lowered.Plan.Batch.Tokens) {
				continue
			}
			prev := kernel.StepEstimate{}
			for _, n := range sizes {
				e := l.StepTime(prefillBatch(n))
				if e.Overlap < prev.Overlap {
					t.Errorf("%s: %d prompt tokens take %v, fewer took %v", name, n, e.Overlap, prev.Overlap)
				}
				prev = e
			}
		}
		prev := kernel.StepEstimate{}
		for _, b := range []int{1, 2, 8, 16} {
			e := l.StepTime(decodeBatch(b, 8448))
			if e.Overlap < prev.Overlap {
				t.Errorf("%s: %d decodes take %v, fewer took %v", name, b, e.Overlap, prev.Overlap)
			}
			prev = e
		}
		if 2*captured <= int(in.Lowered.Plan.Batch.Tokens) {
			two := kernel.Batch{Reqs: append(prefillBatch(captured).Reqs, prefillBatch(captured).Reqs...)}
			if one, both := l.StepTime(prefillBatch(captured)), l.StepTime(two); 2*one.Overlap <= both.Overlap {
				t.Errorf("%s: %d tokens take %v captured, twice that %v eager", name, captured, one.Overlap, both.Overlap)
			}
		}
	}
}
