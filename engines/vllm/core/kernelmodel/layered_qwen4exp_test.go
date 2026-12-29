package kernelmodel

import (
	"strings"
	"testing"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan/shapeflag"
)

const qwen38Drafts = ", speculative_config: {method: mtp, num_speculative_tokens: 2}"

func qwen38(chip, parallel, engine string) string {
	return strings.NewReplacer("MODEL", "qwen3.8-flash-next-fp8", "HARDWARE", chip, "PARALLEL", parallel, "ENGINE", engine).Replace(`kind: Scenario
name: q38
model: MODEL
engine: {kind: vllm}
cluster: {hardware: HARDWARE, nodes: 1, gpus_per_node: 8}
coefficients: [cost-model-primitives, cost-model-collectives, cost-model-host-overheads, cost-model-attention, cost-model-recurrent, cost-model-memory]
---
kind: Deployment
name: q38
pricing: {core: layered}
pools:
  - role: colocated
    nodes: 1
    parallel: {PARALLEL}
    engine: {max_num_seqs: 256, enable_prefix_caching: true ENGINE}
`)
}

const (
	qwen38H200 = "tp: 8, pp: 1, dp: 1, enable_expert_parallel: true"
	qwen38B200 = "tp: 4, pp: 1, dp: 1, enable_expert_parallel: true"
)

// held counts the entries of ls that a step of tokens rows runs, by role, with or without prompt tokens.
func held(ls []plan.LoweredLayer, prompt bool, tokens int64) map[string]int {
	n := map[string]int{}
	for i := range ls {
		if ls[i].When.Holds(prompt, tokens) {
			n[ls[i].Role]++
		}
	}
	return n
}

// GIVEN Qwen3.8 Flash Next in block FP8 at the two deployments vLLM's nightly runs, drafting two tokens
// WHEN its forward is lowered
// THEN its 48 layers hold 36 delta-net cores that verify and 12 attentions, each beside its index; every row count runs each of
// the 97 mixes (two a layer and the last) as one product down and one up; one host lookup runs beside the layer before
// the n-gram embedding; the drafter's one attention reuses its first selection; and FlashInfer chooses the pools and
// attends a prompt's groups on compute capability 10 alone.
func TestQwen38LowersEveryLayerAtBothDeployments(t *testing.T) {
	for chip, parallel := range map[string]string{"h200": qwen38H200, "b200": qwen38B200} {
		p := openEP(t, qwen38(chip, parallel, qwen38Drafts)).Lowered().Plan
		for _, rows := range []int64{1, 3, 6, 12, 40, 384, 600, 2000, 8192} {
			down, up := 0, 0
			for i := range p.Forward {
				l := &p.Forward[i]
				if !l.When.Holds(false, rows) || l.Role != plan.RoleRowGEMM && l.Role != plan.RoleLinear {
					continue
				}
				switch {
				case l.Shape.K == 10240:
					down++
				case l.Shape.N == 10240:
					up++
				}
			}
			if down != 97 || up != 97 {
				t.Errorf("%s: %d rows run %d products down and %d up, want 97 of each", chip, rows, down, up)
			}
		}
		n := held(p.Forward, false, 384)
		for role, want := range map[string]int{plan.RoleGDNCore: 36, plan.RolePooledIndex: 12, plan.RoleSelectedAttention: 12, plan.RoleExperts: 48, plan.RoleHostGather: 1} {
			if n[role] != want {
				t.Errorf("%s: %d %s entries, want %d", chip, n[role], role, want)
			}
		}
		if d := held(p.DraftLayers, false, 384); d[plan.RolePooledIndex] != 1 || d[plan.RoleGDNCore] != 0 || d[plan.RoleExperts] != 1 {
			t.Errorf("%s: the drafter holds %v", chip, d)
		}
		for _, ls := range [][]plan.LoweredLayer{p.Forward, p.DraftLayers} {
			for i := range ls {
				switch l := &ls[i]; l.Role {
				case plan.RoleGDNCore:
					if l.Shape.M != shapeflag.FusedVerify {
						t.Fatalf("%s: a core that verifies nothing: %+v", chip, l.Shape)
					}
				case plan.RolePooledIndex:
					if got, want := l.Shape.Window&shapeflag.SampledTopK != 0, chip == "b200"; got != want {
						t.Fatalf("%s: FlashInfer chooses the pools: %t", chip, got)
					}
					if got, want := l.Shape.Window&shapeflag.ReusedSelection != 0, &ls[0] == &p.DraftLayers[0]; got != want {
						t.Fatalf("%s: a selection is reused: %t, want %t", chip, got, want)
					}
				}
			}
		}
	}
}

// GIVEN the same deployments
// WHEN steps of verifies, of a prompt and of both are priced, with and without drafting
// THEN more requests and longer contexts cost more; a prompt chunk's draft passes cost more than a decode's, for the first runs
// over every scheduled token, and stay below the target's own; and a prompt beside verifies costs more than either.
func TestQwen38StepsGrowWithTheirWork(t *testing.T) {
	for chip, parallel := range map[string]string{"h200": qwen38H200, "b200": qwen38B200} {
		drafting, plain := openEP(t, qwen38(chip, parallel, qwen38Drafts)), openEP(t, qwen38(chip, parallel, ""))
		prompt := []ReqShape{{Scheduled: 4096, PromptLen: 4096}}
		p := mustPrice(t, drafting, nil, listedVerifies(16, 3, 9000), listedVerifies(64, 3, 9000), listedVerifies(64, 3, 90000), prompt, append(listedVerifies(64, 3, 9000), prompt...))
		if !(p[0] < p[1] && p[1] < p[2] && p[1] < p[4] && p[3] < p[4]) {
			t.Errorf("%s: 16 verifies %g, 64 %g, on 90,000 tokens %g, a prompt %g, both %g", chip, p[0], p[1], p[2], p[3], p[4])
		}
		q := mustPrice(t, plain, nil, prompt)
		if d := p[3] - q[0]; d <= 0 || d >= q[0] {
			t.Errorf("%s: drafting adds %g to a prompt's %g", chip, d, q[0])
		}
	}
}

// GIVEN what this lowering has not read WHEN a deployment asks for it THEN it is refused, naming it.
func TestQwen38RefusesWhatItDoesNotLower(t *testing.T) {
	for _, c := range []struct{ chip, parallel, engine, want string }{
		{"h200", "tp: 8, pp: 1, dp: 1", "", "expert parallelism"},
		{"b300", qwen38B200, "", "compute capabilities 9.0 and 10.0"},
		{"h200", qwen38H200, ", kv_cache_dtype: fp8", "bf16 cache"},
		{"h200", qwen38H200, ", engram_config: {cpu_offload: false}", "pinned host memory"},
		{"h200", qwen38H200, ", mamba_cache_dtype: float16", "mamba_cache_dtype"},
		{"h200", qwen38H200, ", moe_backend: triton", "moe_backend"},
	} {
		if err := openErr(t, qwen38(c.chip, c.parallel, c.engine)); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s %s%s: %v, want a refusal naming %q", c.chip, c.parallel, c.engine, err, c.want)
		}
	}
}
