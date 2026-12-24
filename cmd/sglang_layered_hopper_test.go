// EXPERIMENTAL (DESIGN_R4 §2): the SGLang layered core over Qwen3.5 and DeepSeek-R1 on compute capability 9.

package cmd

import (
	"testing"

	sglanglower "github.com/inference-sim/inference-sim/engines/sglang/lower"
	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/op/forward"
)

// GIVEN Qwen3.5 (H100, experts split over the ranks) and DeepSeek-R1 (H200) in block FP8 at tp 8 under the layered core
// WHEN the pool is lowered and stepped
// THEN the experts run on SGLang's Triton row and the attention on FlashInfer's, at the width the deployment states, and a step
// never gets cheaper with more requests, a longer context or a longer prefill, across the prefill graphs' bound too.
func TestSGLangLayeredHopperBlockFP8(t *testing.T) {
	catalogOverlays = []string{blackwellCatalog}
	t.Cleanup(func() { catalogOverlays = nil })
	for _, c := range []struct {
		file, attention string
		layers, ep      int
	}{
		{"qwen3.5-fp8-h100-tp8-ep8-sglang.yaml", plan.RoleAttention, 60, 8},
		{"deepseek-r1-fp8-h200-tp8-sglang.yaml", plan.RoleMLAAttentionQV, 58, 1},
	} {
		in, _, l := sglangLayeredOf(t, c.file)
		o, err := forward.New(&in.Lowered.Plan)
		if err != nil {
			t.Fatal(err)
		}
		o.Aliases, o.RoleAliases = sglanglower.LayeredAliases(), sglanglower.LayeredRoleAliases()
		for _, a := range [][2]string{tritonMoEAlias, deepGEMMAlias} {
			if _, err := o.RowFor(a[0], a[1]); err != nil {
				t.Errorf("%s: alias %v names no row of the plan: %v", c.file, a, err)
			}
		}
		experts, attentions := 0, 0
		for i := range in.Lowered.Plan.Forward {
			e := &in.Lowered.Plan.Forward[i]
			switch e.Role {
			case plan.RoleExperts:
				experts++
				if e.KernelImpl.Library != "sglang" || e.KernelImpl.Variant != "triton.moe[jit]" || e.Shape.KVHeads != c.ep {
					t.Fatalf("%s: experts on %s %s over %d ranks", c.file, e.KernelImpl.Library, e.KernelImpl.Variant, e.Shape.KVHeads)
				}
			case c.attention:
				attentions++
				if e.KernelImpl.Library != "flashinfer" {
					t.Fatalf("%s: attention on %s", c.file, e.KernelImpl.Library)
				}
			}
		}
		if experts != c.layers || attentions == 0 {
			t.Errorf("%s: %d experts entries (want %d), %d attentions", c.file, experts, c.layers, attentions)
		}
		for _, ctx := range []int{1024, 8192} {
			prev := l.StepTime(decodeBatch(1, ctx)).Overlap
			for _, b := range []int{2, 4, 16, 64} {
				e := l.StepTime(decodeBatch(b, ctx)).Overlap
				if e < prev {
					t.Errorf("%s: decode at context %d: %d requests take %v, fewer take %v", c.file, ctx, b, e, prev)
				}
				prev = e
			}
		}
		if a, b := l.StepTime(decodeBatch(16, 1024)).Overlap, l.StepTime(decodeBatch(16, 8192)).Overlap; b < a {
			t.Errorf("%s: a longer context is cheaper: %v < %v", c.file, b, a)
		}
		if a, b := l.StepTime(prefillBatch(1024)).Overlap, l.StepTime(prefillBatch(8192)).Overlap; b <= a {
			t.Errorf("%s: a longer prefill is not dearer: %v, %v", c.file, a, b)
		}
	}
}
