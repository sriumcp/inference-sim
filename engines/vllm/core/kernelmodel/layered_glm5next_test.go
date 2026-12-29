package kernelmodel

import (
	"strings"
	"testing"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan/shapeflag"
)

const (
	glm53Drafts = ", speculative_config: {method: mtp, num_speculative_tokens: 5}"
	glm53H200   = "tp: 8, pp: 1, dp: 1"
	glm53B200   = "tp: 4, pp: 1, dp: 1, enable_expert_parallel: true"
)

func glm53(chip, parallel, engine string) string {
	return strings.Replace(qwen38(chip, parallel, engine), "qwen3.8-flash-next-fp8", "glm-5.3-flash", 1)
}

// GIVEN GLM-5.3-Flash at the two deployments vLLM's nightly runs, drafting five tokens
// WHEN its forward is lowered
// THEN its 45 layers hold 34 delta attentions and 11 latent ones, each beside a pooled index, with a hyper-connection before
// each block and an all-reduce after; 42 mixtures of experts, on Triton's kernels on compute capability 9 and FlashInfer's
// on 10, where the ranks split the experts and not each expert; the drafter runs a latent layer whose ranks split no prompt
// and whose later passes run without the index; and the output norm is a launch of its own on compute capability 9 alone.
func TestGLM53LowersEveryLayerAtBothDeployments(t *testing.T) {
	for chip, parallel := range map[string]string{"h200": glm53H200, "b200": glm53B200} {
		p, blackwell := openEP(t, glm53(chip, parallel, glm53Drafts)).Lowered().Plan, chip == "b200"
		n := held(p.Forward, false, 768)
		norms := 34
		if blackwell {
			norms = 0
		}
		for role, want := range map[string]int{plan.RoleKDACore: 34, plan.RoleTokenIndex: 11, plan.RoleTokenAttention: 11, plan.RoleMLAKVWrite: 11, plan.RoleHyperConn: 90,
			plan.RoleAllReduce: 90, plan.RoleExperts: 42, plan.RoleHyperHead: 1, plan.RoleGDNStream: norms + 1} { // the runner's alignment of the cached states too
			if n[role] != want {
				t.Errorf("%s: %d %s entries, want %d", chip, n[role], role, want)
			}
		}
		first, later := 0, 0
		for i := range p.DraftLayers {
			l := &p.DraftLayers[i]
			if !l.When.Holds(false, 768) {
				continue
			}
			if !l.When.LaterPasses {
				first++
			}
			if !l.When.FirstPass {
				later++
			}
			switch l.Role {
			case plan.RoleTokenAttention:
				if l.Shape.Experts&shapeflag.TokenRanks != 0 {
					t.Errorf("%s: the drafter's ranks split a prompt: %+v", chip, l.Shape)
				}
			case plan.RoleTokenIndex:
				if l.Shape.K&shapeflag.TokenFirstPass == 0 || l.Shape.KVHeads != 4 {
					t.Errorf("%s: the drafter's index %+v", chip, l.Shape)
				}
			case plan.RoleKDACore, plan.RoleHyperConn:
				t.Errorf("%s: the drafter holds a %s", chip, l.Role)
			}
		}
		if first-later != 8 {
			t.Errorf("%s: a first draft pass takes %d entries and a later one %d; the index's products and their launches are 8", chip, first, later)
		}
		for i := range p.Forward {
			switch l := &p.Forward[i]; l.Role {
			case plan.RoleExperts:
				if got := strings.HasPrefix(l.KernelImpl.Library, "flashinfer"); got != blackwell || l.Shape.N != map[bool]int{false: 256, true: 2048}[blackwell] {
					t.Fatalf("%s: experts %s %+v", chip, l.KernelImpl.Library, l.Shape)
				}
			case plan.RoleTokenAttention:
				if want := map[bool]plan.Dtype{false: plan.DtypeBF16, true: plan.DtypeFP8}[blackwell]; l.Shape.Dtype != want || l.Shape.Experts&shapeflag.TokenPlanned == 0 != blackwell {
					t.Fatalf("%s: attention %+v", chip, l.Shape)
				}
			}
		}
	}
}

// GIVEN the same deployments
// WHEN steps of verifies, of prompts and of both are priced
// THEN more requests cost more, and longer contexts, whose pools are scored and whose top-k no longer grows, a little more; a
// prompt beside verifies costs more than either; and a prompt that attends whole costs less than a longer one.
func TestGLM53StepsGrowWithTheirWork(t *testing.T) {
	for chip, parallel := range map[string]string{"h200": glm53H200, "b200": glm53B200} {
		m := openEP(t, glm53(chip, parallel, glm53Drafts))
		prompt := []ReqShape{{Scheduled: 4096, PromptLen: 4096}}
		p := mustPrice(t, m, nil, listedVerifies(16, 6, 9000), listedVerifies(64, 6, 9000), listedVerifies(64, 6, 90000), prompt,
			append(listedVerifies(64, 6, 9000), prompt...), []ReqShape{{Scheduled: 2000, PromptLen: 2000}})
		if !(p[0] < p[1] && p[1] < p[2] && p[1] < p[4] && p[3] < p[4] && p[5] < p[3]) || p[2] > 1.5*p[1] {
			t.Errorf("%s: 16 verifies %g, 64 %g, on 90,000 tokens %g, a prompt %g, both %g, a short prompt %g", chip, p[0], p[1], p[2], p[3], p[4], p[5])
		}
	}
}

// GIVEN what this lowering has not read WHEN a deployment asks for it THEN it is refused, naming it.
func TestGLM53RefusesWhatItDoesNotLower(t *testing.T) {
	for _, c := range []struct{ chip, parallel, engine, want string }{
		{"h200", glm53H200, "", "under speculation"},
		{"h200", glm53H200 + ", enable_expert_parallel: true", glm53Drafts, "without expert parallelism"},
		{"b200", "tp: 4, pp: 1, dp: 1", glm53Drafts, "under expert parallelism"},
		{"b300", glm53B200, glm53Drafts, "compute capabilities 9.0 and 10.0"},
		{"h200", glm53H200, glm53Drafts + ", kv_cache_dtype: fp8", "bf16"},
		{"h200", glm53H200, glm53Drafts + ", mamba_cache_dtype: float16", "mamba_cache_dtype"},
		{"h200", glm53H200, glm53Drafts + ", moe_backend: flashinfer_cutlass", "moe_backend"},
		{"b200", glm53B200, glm53Drafts + ", attention_backend: FLASHMLA_SPARSE", "FLASHMLA_SPARSE"},
	} {
		if err := openErr(t, glm53(c.chip, c.parallel, c.engine)); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s %s%s: %v, want a refusal naming %q", c.chip, c.parallel, c.engine, err, c.want)
		}
	}
}
