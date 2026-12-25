// EXPERIMENTAL (DESIGN_R4 §2): the SGLang layered core over Qwen3.5 on compute capability 10.

package cmd

import (
	"testing"

	sglanglower "github.com/inference-sim/inference-sim/engines/sglang/lower"
	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/op/forward"
)

const (
	sglLayeredQwen35 = "qwen3.5-nvfp4-b200-tp2-sglang.yaml"
	blackwellTheta   = "../substrate/registry/experiments/invariance/theta/family_bw"
	blackwellCatalog = "../substrate/registry/experiments/invariance/catalog_bw"
)

// GIVEN Qwen3.5 with 4-bit experts at tp 2 on B200 under the layered core
// WHEN the pool is lowered and stepped
// THEN each of the 60 layers has one mixer (45 gated delta nets, 15 attentions) and one routed-experts entry, on the
// auxiliary stream with its router and between the two joins of the shared expert; and a step never gets cheaper with
// more requests, a longer context or a longer prefill.
func TestSGLangLayeredQwen35(t *testing.T) {
	catalogOverlays, registryOverlays = []string{blackwellCatalog}, []string{blackwellTheta}
	t.Cleanup(func() { catalogOverlays, registryOverlays = nil, nil })
	in, _, l := sglangLayeredOf(t, sglLayeredQwen35)
	o, err := forward.New(&in.Lowered.Plan)
	if err != nil {
		t.Fatal(err)
	}
	o.Aliases, o.RoleAliases = sglanglower.LayeredAliases(), sglanglower.LayeredRoleAliases()
	if _, err := o.RowFor("flashinfer", "trtllm_gen_bmm"); err != nil {
		t.Errorf("Blackwell's experts' alias names no row of the plan: %v", err)
	}
	if _, err := o.RowFor(trtAttentionAlias[0], trtAttentionAlias[1]); err != nil {
		t.Errorf("Blackwell's attention's alias names no row of the plan: %v", err)
	}
	count, joins := map[string]int{}, 0
	for i := range in.Lowered.Plan.Forward {
		e := &in.Lowered.Plan.Forward[i]
		count[e.Role]++
		if e.Join {
			joins++
		}
		if aux := e.Role == plan.RoleExperts || e.Role == plan.RoleRouter; aux != (e.Stream == 1) {
			t.Errorf("layer %d %s is on stream %d", e.Layer, e.Role, e.Stream)
		}
	}
	if count[plan.RoleGDNCore] != 45 || count[plan.RoleAttention] != 15 || count[plan.RoleExperts] != 60 || joins != 120 {
		t.Errorf("%d delta nets, %d attentions, %d experts, %d joins; want 45, 15, 60, 120",
			count[plan.RoleGDNCore], count[plan.RoleAttention], count[plan.RoleExperts], joins)
	}
	for _, ctx := range []int{1024, 8192} {
		prev := l.StepTime(decodeBatch(1, ctx)).Overlap
		for _, b := range []int{2, 4, 16, 64} {
			if e := l.StepTime(decodeBatch(b, ctx)).Overlap; e < prev {
				t.Errorf("decode at context %d: %d requests take %v, fewer take %v", ctx, b, e, prev)
			} else {
				prev = e
			}
		}
	}
	if a, b := l.StepTime(decodeBatch(16, 1024)).Overlap, l.StepTime(decodeBatch(16, 8192)).Overlap; b < a {
		t.Errorf("a longer context is cheaper: %v < %v", b, a)
	}
	// The host issues the same kernels for any prompt, so a short prefill may cost what a longer one does.
	few, some, many := l.StepTime(prefillBatch(1024)).Overlap, l.StepTime(prefillBatch(8192)).Overlap, l.StepTime(prefillBatch(32768)).Overlap
	if some < few || many <= some {
		t.Errorf("prefills of 1024, 8192 and 32768 tokens take %v, %v and %v", few, some, many)
	}
}
