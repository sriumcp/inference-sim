// EXPERIMENTAL (DESIGN_R4 §2): the SGLang layered core over Qwen3.5 and DeepSeek-R1 on compute capability 9.

package cmd

import (
	"testing"

	sglanglower "github.com/inference-sim/inference-sim/engines/sglang/lower"
	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/op/forward"
)

// GIVEN Qwen3.5 (H100, experts split over the ranks), DeepSeek-R1 and GLM-5 (H200) in block FP8 at tp 8 under the layered core
// WHEN the pool is lowered and stepped
// THEN the experts run on SGLang's Triton row and the attention on FlashInfer's (GLM-5's sparse decode on FlashAttention's), at the width the deployment states, and a step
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
		{"glm-5-fp8-h200-tp8-sglang.yaml", plan.RoleDSAAttention, 75, 1},
	} {
		in, _, l := sglangLayeredOf(t, c.file)
		o, err := forward.New(&in.Lowered.Plan)
		if err != nil {
			t.Fatal(err)
		}
		o.Aliases, o.RoleAliases = sglanglower.LayeredAliases(), sglanglower.LayeredRoleAliases()
		aliases := [][2]string{tritonMoEAlias, deepGEMMAlias}
		if c.attention == plan.RoleDSAAttention {
			aliases = append(aliases, flashMLAAlias)
		}
		for _, a := range aliases {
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
				if want := map[bool]string{false: "flashinfer", true: "sgl-flash-attn3"}[c.attention == plan.RoleDSAAttention]; e.KernelImpl.Library != want {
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
		// The host issues the same kernels for any prompt, so a short prefill may cost what a longer one does.
		few, some, many := l.StepTime(prefillBatch(1024)).Overlap, l.StepTime(prefillBatch(8192)).Overlap, l.StepTime(prefillBatch(32768)).Overlap
		if some < few || many <= some {
			t.Errorf("%s: prefills of 1024, 8192 and 32768 tokens take %v, %v and %v", c.file, few, some, many)
		}
	}
}

// GIVEN GLM-5 on H200, whose sparse attention reads at most 2,048 cache rows a token
// WHEN a request's context grows past that bound
// THEN a decode costs the same attention but a longer index search, so its price grows far slower than the context; and a
// prefill of requests short enough to attend whole costs what its tokens cost, however they split into requests of one size.
func TestSGLangSparseAttentionBoundsItsReads(t *testing.T) {
	catalogOverlays = []string{blackwellCatalog}
	t.Cleanup(func() { catalogOverlays = nil })
	_, _, l := sglangLayeredOf(t, "glm-5-fp8-h200-tp8-sglang.yaml")
	short, long := l.StepTime(decodeBatch(16, 4096)).Overlap, l.StepTime(decodeBatch(16, 65536)).Overlap
	if long < short || float64(long) > 1.5*float64(short) {
		t.Errorf("decode of 16 at 4k and 64k contexts: %v, %v", short, long)
	}
	whole, sparse := l.StepTime(prefillBatch(2048)).Overlap, l.StepTime(prefillBatch(2049)).Overlap
	if r := float64(sparse) / float64(whole); r < 0.7 || r > 3 {
		t.Errorf("the step from whole to sparse attention changes a prefill's price %.2f times (%v to %v)", r, whole, sparse)
	}
}
