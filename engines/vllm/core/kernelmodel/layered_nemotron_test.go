package kernelmodel

import (
	"strings"
	"testing"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan/shapeflag"
	"github.com/inference-sim/inference-sim/substrate/contracts/kernel"
)

const nemotronDoc = `kind: Scenario
name: nemotron
model: nemotron-3-super-120b-a12b-fp8
engine: {kind: vllm}
cluster: {hardware: h200, nodes: 1, gpus_per_node: 8}
coefficients: [cost-model-primitives, cost-model-collectives, cost-model-host-overheads, cost-model-attention, cost-model-recurrent, cost-model-memory]
---
kind: Deployment
name: nemotron
pricing: {core: layered}
pools:
  - role: colocated
    nodes: 1
    parallel: {tp: 8, pp: 1, dp: 1, enable_expert_parallel: true}
    engine: {max_model_len: 32768, max_num_seqs: 256, max_num_batched_tokens: 8192ENGINE}
`

func nemotron(engine string) string { return strings.Replace(nemotronDoc, "ENGINE", engine, 1) }

// GIVEN Nemotron-3-Super's FP8 checkpoint on eight H200s under expert parallelism, 88 layers of which 40 are Mamba, 40 MoE and 8
// attention
// WHEN vLLM's forward is lowered
// THEN each kind runs what its module launches and no more: a Mamba layer two scaled_mm products around one core, with no
// quantizer of its own, since the norm ahead and the gated norm write fp8; an attention layer two bf16 products, the cache write
// and FlashAttention; a MoE layer the router, both latent projections and two scaled_mm products of the shared expert, on the
// auxiliary stream at 256 tokens or fewer, beside FlashInfer's CUTLASS experts, whole on their rank; one all-reduce normalizes
// ahead of every layer but the first and after the last; and the piecewise graph breaks once in every Mamba and attention layer.
func TestLayeredNemotronHLaunchesEachLayerKind(t *testing.T) {
	p := openEP(t, nemotron("")).Lowered().Plan
	type tally struct{ cublas, scaled, aside, stream, reduce, core, write, attention, router, experts int }
	per := map[int]*tally{}
	for _, l := range p.Forward {
		k := per[l.Layer]
		if k == nil {
			k = &tally{}
			per[l.Layer] = k
		}
		if l.Stream == 1 {
			k.aside++
			if l.StreamMaxTokens != 256 {
				t.Errorf("layer %d: %s on the auxiliary stream up to %d tokens, want 256", l.Layer, l.Role, l.StreamMaxTokens)
			}
		}
		switch l.Role {
		case plan.RoleLinear:
			if l.KernelImpl.Variant == "_C.cutlass_scaled_mm" {
				k.scaled++
			} else {
				k.cublas++
			}
		case plan.RoleTokenStream:
			k.stream++
		case plan.RoleAllReduceNorm:
			k.reduce++
		case plan.RoleMamba2Core:
			k.core++
			if s := l.Shape; s.Heads != 16 || s.HeadDim != 64 || s.KVHeads != 1 || s.M != 128 || s.N != 1024+2*128 || s.K != 4 || s.Experts != int(p.PageTokens) {
				t.Errorf("layer %d: core %+v, want a rank's 16 heads and one group, and the cache's block of %d", l.Layer, s, p.PageTokens)
			}
		case plan.RoleKVWrite:
			k.write++
		case plan.RoleAttention:
			k.attention++
		case plan.RoleRouter:
			k.router++
		case plan.RoleExperts:
			k.experts++
			if s := l.Shape; l.KernelImpl.Variant != "cutlass_fused_moe" || s.N != 2688 || s.K != 1024 || s.KVHeads != 8 || s.HeadDim != shapeflag.ActivationNonGated {
				t.Errorf("layer %d: experts %+v on %s", l.Layer, s, l.KernelImpl.Variant)
			}
		}
	}
	want := map[string]tally{
		"mamba":     {scaled: 2, stream: 1, reduce: 1, core: 1},
		"attention": {cublas: 2, reduce: 1, write: 1, attention: 1},
		"moe":       {cublas: 2, scaled: 2, aside: 4, stream: 5, reduce: 1, router: 1, experts: 1},
	}
	count := map[string]int{}
	for i, k := range per {
		kind := "moe"
		switch {
		case k.core > 0:
			kind = "mamba"
		case k.attention > 0:
			kind = "attention"
		}
		count[kind]++
		w := want[kind]
		switch i {
		case 0: // its norm follows the embedding's own all-reduce
			w.stream, w.reduce = w.stream+1, 0
		case 87: // and the final norm
			w.reduce++
		}
		if *k != w {
			t.Errorf("layer %d (%s): %+v, want %+v", i, kind, *k, w)
		}
	}
	if count["mamba"] != 40 || count["moe"] != 40 || count["attention"] != 8 || p.HostActions.Pieces != 49 {
		t.Errorf("layers %v in %d pieces, want 40, 40 and 8 in 49", count, p.HostActions.Pieces)
	}
}

// GIVEN the same deployment drafting with the checkpoint's own MTP module
// WHEN steps are priced with no drafts, one, two and five
// THEN each drafted token costs time, on a prompt chunk the first pass, over every scheduled token, more than the second; five
// drafts stay below the target's own pass; a verify of six tokens costs less than the six steps it replaces; and the module runs
// the CuTe DSL experts, bf16, and gathers eh_proj's row of every token.
func TestLayeredNemotronHDraftsWithItsOwnModule(t *testing.T) {
	chunk := prefills(1, 1000)
	open := func(k string) *Model {
		if k == "0" {
			return openEP(t, nemotron(""))
		}
		return openEP(t, nemotron(spec(k)))
	}
	price := func(k string, w int) []float64 { return mustPrice(t, open(k), nil, chunk, listedVerifies(16, w, 8300)) }
	none, one, two, five := price("0", 1), price("1", 2), price("2", 3), price("5", 6)
	for i, what := range []string{"prompt chunk", "steady step"} {
		if !(none[i] < one[i] && one[i] < two[i] && two[i] < five[i]) {
			t.Errorf("%s: %g s undrafted, %g, %g and %g with one, two and five drafts", what, none[i], one[i], two[i], five[i])
		}
	}
	if first, second := one[0]-none[0], two[0]-one[0]; second >= first || five[0] >= 2*none[0] {
		t.Errorf("on a prompt chunk the first pass costs %g s, the second %g, the step %g beside %g undrafted", first, second, five[0], none[0])
	}
	if five[1] >= 6*none[1] {
		t.Errorf("a verify of six costs %g s, one token %g", five[1], none[1])
	}
	gathers := 0
	for _, l := range open("5").Lowered().Plan.DraftLayers {
		if l.Role == plan.RoleAllGather {
			gathers++
		}
		if l.Role == plan.RoleExperts && (l.KernelImpl.Variant != "cute_dsl_fused_moe_bf16[cute-dsl]" || l.Shape.Format.PayloadBits != 16) {
			t.Errorf("the module's experts run %s over %+v", l.KernelImpl.Variant, l.Shape.Format)
		}
		if l.Role == plan.RoleMamba2Core || l.Role == plan.RoleMamba2Commit {
			t.Errorf("the module runs %s", l.Role)
		}
	}
	if gathers != 1 {
		t.Errorf("%d gathers of eh_proj's output, want one", gathers)
	}
}

// GIVEN the same deployment, with prefix caching and without
// WHEN a prompt's last chunk, a middle chunk and a steady step beside prompts are priced
// THEN the chunk that ends a prompt costs more with prefix caching, which keeps the state a later request resumes from; adding a
// prompt to a verify step costs more than either alone and less than both; and a prompt resumed from its cached prefix costs less
// than the whole.
func TestLayeredNemotronHMixesPromptsAndVerifies(t *testing.T) {
	on, off := openEP(t, nemotron(spec("5")+", enable_prefix_caching: true")), openEP(t, nemotron(spec("5")+", enable_prefix_caching: false"))
	last := []ReqShape{{Scheduled: 8192, PromptLen: 8192}}
	if a, b := mustPrice(t, on, nil, last)[0], mustPrice(t, off, nil, last)[0]; a <= b {
		t.Errorf("the chunk that ends a prompt costs %g s with prefix caching, %g without", a, b)
	}
	verifies := listedVerifies(100, 6, 8300)
	page := int(on.Lowered().Plan.PageTokens)
	rest := kernel.ReqShape{Scheduled: 8192 - 8191/page*page, Computed: 8191 / page * page, PromptLen: 8192}
	c := mustPrice(t, on, nil, verifies, last, append(append([]ReqShape(nil), verifies...), last...), []ReqShape{rest})
	if !(c[2] > c[0] && c[2] > c[1] && c[2] < c[0]+c[1]) {
		t.Errorf("a prompt beside 100 verifies costs %g s, the verifies %g, the prompt %g", c[2], c[0], c[1])
	}
	if c[3] >= c[1] {
		t.Errorf("the rest of a cached prompt costs %g s, the whole %g", c[3], c[1])
	}
}

// GIVEN settings that change what vLLM launches for Nemotron-H and that its lowering does not read
// WHEN each is stated
// THEN the pool is refused, by the setting's name or value.
func TestLayeredNemotronHRefusesWhatItDoesNotLower(t *testing.T) {
	for _, c := range []struct{ from, to, names string }{
		{"8192}", "8192, kv_cache_dtype: fp8}", "KV cache"},
		{"8192}", "8192, mamba_ssm_cache_dtype: float16}", "mamba_ssm_cache_dtype float16"},
		{"8192}", "8192, mamba_cache_dtype: float32}", "mamba_cache_dtype float32"},
		{"8192}", "8192, moe_backend: triton}", "moe_backend"},
		{"8192}", "8192, enable_eplb: true}", "expert load balancing"},
		{"8192}", "8192, enforce_eager: true}", "graphs"},
		{"8192}", "8192, compilation_config: {cudagraph_mode: PIECEWISE}}", "graphs"},
		{"8192}", "8192, env: {VLLM_USE_BREAKABLE_CUDAGRAPH: '1'}}", "VLLM_COMPILE"},
		{"8192}", "8192, use_replayssm: true}", "use_replayssm"},
		{"8192}", "8192, mamba_prefill_backend: flashinfer}", "mamba_prefill_backend"},
		{"enable_expert_parallel: true", "enable_expert_parallel: false", "enable_expert_parallel"},
		{"tp: 8, pp: 1, dp: 1", "tp: 4, pp: 1, dp: 2", "data-parallel"},
		{"hardware: h200", "hardware: b200", "sm_100a"},
		{"a12b-fp8", "a12b-bf16", "fp8 projections"},
		{"a12b-fp8", "a12b-nvfp4", "nvfp4"},
	} {
		doc := strings.Replace(nemotron(""), c.from, c.to, 1)
		if doc == nemotron("") {
			t.Fatalf("%q is not in the deployment", c.from)
		}
		if err := openErr(t, doc); err == nil || !strings.Contains(err.Error(), c.names) {
			t.Errorf("%s: %v, want a refusal that names %q", c.to, err, c.names)
		}
	}
}

// GIVEN Nemotron-3-Super on eight H200s, verifying five drafted tokens a request, where vLLM's largest graph holds 512 tokens
// WHEN a step passes from 85 requests (510 tokens) to 88 (528)
// THEN it leaves the graphs and waits for the host to launch every kernel, far beyond the rows' own cost.
func TestVerifyBeyondTheLargestGraphRunsOnTheHost(t *testing.T) {
	m := openEP(t, nemotron(", speculative_config: {method: mtp, num_speculative_tokens: 5}"))
	step := func(n int) float64 {
		b := kernel.Batch{DecodeThreshold: 1}
		for range n {
			b.Reqs = append(b.Reqs, kernel.ReqShape{Scheduled: 6, Computed: 8700, PromptLen: 8192})
		}
		return m.Kernel().StepTime(b).Overlap.Seconds()
	}
	if in, out := step(85), step(88); out < 2*in {
		t.Errorf("85 requests take %.1f ms, 88 take %.1f; want the second at least twice the first", 1e3*in, 1e3*out)
	}
	if in, less := step(85), step(80); in > 1.15*less {
		t.Errorf("85 requests take %.1f ms, 80 take %.1f; want both in graphs", 1e3*in, 1e3*less)
	}
}
