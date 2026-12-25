// EXPERIMENTAL (DESIGN_R4 §2): the SGLang layered core over Qwen3.5 and DeepSeek-R1 on compute capability 9.

package cmd

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	sglanglower "github.com/inference-sim/inference-sim/engines/sglang/lower"
	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/contracts/kernel"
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

const (
	glmFlashH200 = "glm-5.3-flash-fp8-h200-tp8-ep8-sglang.yaml"
	glmFlashH100 = "glm-5.3-flash-fp8-h100-tp8-ep8-sglang.yaml"
)

// verifyBatch is b requests at context ctx that each verify 5 drafted tokens.
func verifyBatch(b, ctx int) kernel.Batch {
	var x kernel.Batch
	for range b {
		x.Reqs = append(x.Reqs, kernel.ReqShape{Scheduled: 6, Computed: ctx, PromptLen: ctx})
	}
	return x
}

// GIVEN GLM-5.3-Flash on H200 and H100, its sparse attention on TileLang's kernel and its experts on DeepGEMM's, with its
// drafter and without
// WHEN steps of more requests, longer contexts, longer prompts and drafted tokens are priced
// THEN no captured step is cheaper than the smaller one, and an eager prefill, which waits for its launches until the prompt
// is long, by a hundredth at most; the attention reads at most the chosen rows, so that a context sixteen times as long
// costs a decode far less than that; a prompt just past the bound at which it attends whole changes in price, not in
// kind; and the H100, the same compute behind slower memory, is nowhere the faster one.
func TestSGLangGLMFlashOnHopper(t *testing.T) {
	const drafter = ", speculative_algorithm: EAGLE, speculative_eagle_topk: 1, speculative_num_draft_tokens: 6, speculative_num_steps: 5"
	type pool struct{ plain, drafts func(kernel.Batch) float64 }
	price := map[string]pool{}
	for _, f := range []string{glmFlashH200, glmFlashH100} {
		doc, err := os.ReadFile(filepath.Join(sglLayeredDir, f))
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(doc), drafter) {
			t.Fatalf("%s states no drafter", f)
		}
		open := func(doc string) func(kernel.Batch) float64 {
			k, err := sglangLayeredOfDoc(doc)
			if err != nil {
				t.Fatal(err)
			}
			return func(b kernel.Batch) float64 { return float64(k.StepTimeInto(b, nil).Overlap) }
		}
		p := pool{open(strings.Replace(string(doc), drafter, "", 1)), open(string(doc))}
		price[f] = p
		requests, contexts := []int{1, 2, 4, 16, 64}, []int{100, 1000, 2048, 9000, 60000}
		for what, c := range map[string]struct {
			price func(kernel.Batch) float64
			slack float64
			step  func(int) kernel.Batch
		}{
			"decodes":         {p.plain, 0, func(i int) kernel.Batch { return decodeBatch(requests[i], 8192) }},
			"decode contexts": {p.plain, 0, func(i int) kernel.Batch { return decodeBatch(16, contexts[i]) }},
			"verifies":        {p.drafts, 0, func(i int) kernel.Batch { return verifyBatch(requests[i], 8192) }},
			"verify contexts": {p.drafts, 0, func(i int) kernel.Batch { return verifyBatch(8, contexts[i]) }},
			"prompts":         {p.plain, 0.01, func(i int) kernel.Batch { return prefillBatch([]int{100, 2048, 4096, 8192, 16384}[i]) }},
			"drafted prompts": {p.drafts, 0.01, func(i int) kernel.Batch { return prefillBatch([]int{100, 2048, 4096, 8192, 16384}[i]) }},
		} {
			for i := 1; i < 5; i++ {
				if a, b := c.price(c.step(i-1)), c.price(c.step(i)); b < a*(1-c.slack) {
					t.Errorf("%s: %s: step %d takes %v, the smaller one %v", f, what, i, b, a)
				}
			}
			if a, b := c.price(c.step(0)), c.price(c.step(4)); b <= a {
				t.Errorf("%s: %s: the largest step takes %v, the smallest %v", f, what, b, a)
			}
		}
		if a, b := p.plain(decodeBatch(16, 4096)), p.plain(decodeBatch(16, 65536)); b > 1.5*a {
			t.Errorf("%s: decode of 16 at 4k and 64k contexts: %v, %v", f, a, b)
		}
		if a, b := p.plain(decodeBatch(8, 9000)), p.drafts(verifyBatch(8, 9000)); b <= a {
			t.Errorf("%s: a verify of six tokens takes %v, a decode of one %v", f, b, a)
		}
		if r := p.plain(prefillBatch(2049)) / p.plain(prefillBatch(2048)); r < 0.7 || r > 3 {
			t.Errorf("%s: the step from whole to sparse attention changes a prefill's price %.2f times", f, r)
		}
	}
	for _, b := range []kernel.Batch{decodeBatch(16, 8192), verifyBatch(4, 60000), prefillBatch(1000), prefillBatch(16384)} {
		fast, slow := price[glmFlashH200], price[glmFlashH100]
		if fast.plain(b) > slow.plain(b) || fast.drafts(b) > slow.drafts(b) {
			t.Errorf("%d requests of %d tokens are faster on H100", len(b.Reqs), b.Reqs[0].Scheduled)
		}
	}
}

// GIVEN GLM-5.3-Flash on H200 with one backend changed to another SGLang has
// WHEN the pool is lowered
// THEN it is refused by name rather than priced as the lowered one.
func TestSGLangGLMFlashRefusesOtherBackends(t *testing.T) {
	doc, err := os.ReadFile(filepath.Join(sglLayeredDir, glmFlashH200))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := sglangLayeredOfDoc(string(doc)); err != nil {
		t.Fatal(err)
	}
	for _, c := range [][2]string{
		{"dsa_decode_backend: tilelang", "dsa_decode_backend: fa3"},
		{"dsa_prefill_backend: tilelang", "dsa_prefill_backend: flashmla_sparse"},
		{"moe_runner_backend: deep_gemm", "moe_runner_backend: triton"},
	} {
		changed := strings.Replace(string(doc), c[0], c[1], 1)
		if changed == string(doc) {
			t.Fatalf("the scenario does not state %q", c[0])
		}
		if _, err := sglangLayeredOfDoc(changed); err == nil || !strings.Contains(err.Error(), "layered forward") {
			t.Errorf("%s: %v", c[1], err)
		}
	}
}
