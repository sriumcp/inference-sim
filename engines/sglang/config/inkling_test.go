// Original to blis-sglang.

package config

import (
	"strings"
	"testing"
)

func inklingInput(args map[string]any) Input {
	in := Input{Args: map[string]any{"model_path": "<model>"}, Chip: Chip{Capability: [2]int{10, 0}}, Model: ModelFacts{Architecture: InklingArch}}
	for k, v := range args {
		in.Args[k] = v
	}
	return in
}

// GIVEN Inkling on SM100 with none of its settings stated, and with some
// WHEN _inkling_overrides and _apply_inkling_prefill_cuda_graph_default run (model_overrides/inkling.py:26-128,
// cuda_graph_hook.py:410-434@c4af57ff)
// THEN it takes a tenth of the full pool for its windows and of the budget for its states, the extra buffer, FlashAttention 4
// and a full prefill graph, and keeps what the user states.
func TestInklingTakesSGLangsModelOverride(t *testing.T) {
	r := &resolver{cfg: Defaults(), by: map[string]string{}, cgLocked: map[[2]string]bool{}, model: inklingInput(nil).Model, chip: inklingInput(nil).Chip}
	r.applyInklingPrefillCudaGraphDefault()
	r.inklingOverrides()
	c := r.cfg
	if c.SwaFullTokensRatio == nil || *c.SwaFullTokensRatio != 0.1 || c.MambaFullMemoryRatio == nil || *c.MambaFullMemoryRatio != 0.1 {
		t.Errorf("ratios %v and %v, want 0.1 each", c.SwaFullTokensRatio, c.MambaFullMemoryRatio)
	}
	if c.MambaRadixCacheStrategy != "extra_buffer" || !c.UsesMambaRadixCache || orUnset(c.AttentionBackend) != "fa4" || orUnset(c.CudaGraphBackendPrefill) != "full" {
		t.Errorf("strategy %s (radix states %t), attention %s, prefill graph %s", c.MambaRadixCacheStrategy, c.UsesMambaRadixCache, orUnset(c.AttentionBackend), orUnset(c.CudaGraphBackendPrefill))
	}
	half, triton := 0.5, "triton"
	r = &resolver{cfg: Defaults(), by: map[string]string{}, cgLocked: map[[2]string]bool{}, model: inklingInput(nil).Model, chip: inklingInput(nil).Chip}
	r.cfg.SwaFullTokensRatio, r.cfg.AttentionBackend = &half, &triton
	r.inklingOverrides()
	if *r.cfg.SwaFullTokensRatio != 0.5 || *r.cfg.AttentionBackend != "triton" {
		t.Errorf("stated ratio and backend became %g and %s", *r.cfg.SwaFullTokensRatio, *r.cfg.AttentionBackend)
	}
}

// GIVEN the settings this model alone was read with WHEN another model states them THEN each is refused by name.
func TestInklingsBackendsAreItsOwn(t *testing.T) {
	for field, v := range map[string]any{"attention_backend": "fa4", "enable_torch_symm_mem": true} {
		in := inklingInput(map[string]any{field: v})
		in.Model.Architecture = "Qwen3MoeForCausalLM"
		if _, err := Resolve(in); err == nil || !strings.Contains(err.Error(), field) {
			t.Errorf("%s=%v: err %v, want a refusal naming it", field, v, err)
		}
	}
}

// GIVEN FlashAttention 4 as the backend of every step, of the decode's or of the prefill's alone
// WHEN _fa4_page_constraint runs (overrides.py:1532-1555@c4af57ff)
// THEN the cache takes pages of 128 on SM100, with one drafted token a level too, and keeps its own under a drafted tree, on
// SM90, or where no step runs it.
func TestFA4TakesPagesOf128OnBlackwell(t *testing.T) {
	fa4, triton := ptr("fa4"), ptr("triton")
	for _, c := range []struct {
		all, decode, prefill *string
		major, topk          int
		want                 bool
	}{{fa4, nil, nil, 10, 0, true}, {nil, fa4, triton, 10, 0, true}, {nil, triton, fa4, 10, 0, true}, {fa4, nil, nil, 10, 1, true},
		{fa4, nil, nil, 10, 2, false}, {fa4, nil, nil, 9, 0, false}, {triton, nil, nil, 10, 0, false}} {
		r := &resolver{cfg: Defaults(), by: map[string]string{}, cgLocked: map[[2]string]bool{}, model: ModelFacts{Architecture: InklingArch}, chip: Chip{Capability: [2]int{c.major, 0}}}
		r.cfg.AttentionBackend, r.cfg.DecodeAttentionBackend, r.cfg.PrefillAttentionBackend = c.all, c.decode, c.prefill
		if c.topk > 0 {
			r.cfg.SpeculativeEagleTopk = &c.topk
		}
		r.fa4PageConstraint()
		if got := r.cfg.PageSize != nil && *r.cfg.PageSize == 128; got != c.want {
			t.Errorf("%s/%s/%s on SM%d0 at top-k %d: pages of 128 %t, want %t", orUnset(c.all), orUnset(c.decode), orUnset(c.prefill), c.major, c.topk, got, c.want)
		}
	}
}
