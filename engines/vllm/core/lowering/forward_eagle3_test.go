// Original to blis-vllm.

package lowering

import (
	"testing"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
)

// GIVEN MiniMax-M3 on B200 with its EAGLE-3 drafter in a checkpoint of its own, three drafted tokens
// WHEN the layered forward is lowered
// THEN the drafter's pass is a Llama's in bf16: per layer one attention, one cache write and four linears, one embedding,
// one head and one sampler, no experts; its first pass runs the step's scheduled rows; the target gains the projection of
// its auxiliary states; and without speculation the plan states no drafter.
func TestEagle3StatesItsDrafterAndTheTargetsProjection(t *testing.T) {
	const tp = "tp: 8, pp: 1, dp: 1"
	base := "block_size: 128, max_model_len: 32768"
	l, err := lowerLayeredWith(t, "minimax-m3-mxfp8", "b200", tp,
		"{"+base+", speculative_config: {method: eagle3, model: minimax-m3-eagle3, num_speculative_tokens: 3}}", "minimax-m3-eagle3")
	if err != nil {
		t.Fatal(err)
	}
	p := &l.Plan
	if p.Drafts.Chain != 3 || p.Drafts.FirstPassRows != plan.FirstPassScheduled {
		t.Fatalf("drafts %+v", p.Drafts)
	}
	roles, layers := map[string]int{}, 0
	for _, e := range p.DraftLayers {
		if e.Role == "" {
			t.Fatalf("a drafter entry states no role: %+v", e)
		}
		roles[e.Role]++
		layers = max(layers, e.Layer+1)
		if e.Role == plan.RoleLinear && e.Shape.Format != bf16Format {
			t.Errorf("a drafter linear in %+v", e.Shape.Format)
		}
	}
	if layers == 0 || roles[plan.RoleAttention] != layers || roles[plan.RoleKVWrite] != layers || roles[plan.RoleLinear] != 4*layers ||
		roles[plan.RoleEmbedding] != 1 || roles[plan.RoleLMHead] != 1 || roles[plan.RoleSampler] != 1 || roles[plan.RoleExperts] != 0 {
		t.Errorf("%d drafter layers with entries %v", layers, roles)
	}
	plain, err := lowerLayeredWith(t, "minimax-m3-mxfp8", "b200", tp, "{"+base+"}", "")
	if err != nil {
		t.Fatal(err)
	}
	if len(plain.Plan.DraftLayers) != 0 {
		t.Errorf("without speculation: %d drafter entries", len(plain.Plan.DraftLayers))
	}
	linears := func(p *plan.PoolPlan) (n int) {
		for _, e := range p.Forward {
			if e.Role == plan.RoleLinear {
				n++
			}
		}
		return n
	}
	if a, b := linears(p), linears(&plain.Plan); a <= b {
		t.Errorf("the target runs %d linears with the drafter and %d without, want more", a, b)
	}
}
