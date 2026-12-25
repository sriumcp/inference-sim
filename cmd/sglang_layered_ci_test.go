// EXPERIMENTAL (DESIGN_R4 §2): the deployments of SGLang's nightly and weekly runs under the layered core.

package cmd

import (
	"fmt"
	"testing"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/contracts/kernel"
	latencykernel "github.com/inference-sim/inference-sim/substrate/kernel"
)

// ciDoc is a deployment of those runs: dp attention groups of tp ranks on one node, the engine's settings as the test states them.
func ciDoc(model, chip string, tp, dp int, engine string) string {
	return fmt.Sprintf(`kind: Scenario
name: f
model: %s
engine: {kind: sglang}
cluster: {hardware: %s, nodes: 1, gpus_per_node: %d}
coefficients: [cost-model-primitives, cost-model-collectives, cost-model-host-overheads, cost-model-attention, cost-model-recurrent, cost-model-memory]
---
kind: Deployment
name: f
pricing: {core: layered}
pools:
  - role: colocated
    nodes: 1
    parallel: {tp: %d, pp: 1, dp: %d, enable_expert_parallel: false}
    engine: {mem_fraction_static: 0.8%s}
`, model, chip, tp*dp, tp, dp, engine)
}

func chainDraft(steps int) string {
	return fmt.Sprintf(", speculative_algorithm: EAGLE, speculative_eagle_topk: 1, speculative_num_steps: %d, speculative_num_draft_tokens: %d", steps, steps+1)
}

const glm52FP4 = ", quantization: modelopt_fp4, moe_runner_backend: flashinfer_trtllm"

// GIVEN the deployments SGLang tests every night, with and without attention data parallelism and drafts
// WHEN steps of more requests, longer contexts, longer prompts and prompts further into a request are priced
// THEN none is cheaper than the smaller one, and the largest costs more.
func TestSGLangCIDeploymentsStepsGrowWithTheirWork(t *testing.T) {
	for _, c := range []struct {
		model, chip string
		tp, dp      int
		engine      string
		chain       int
	}{
		{"glm-5.2-fp8", "b200", 8, 1, "", 0},
		{"glm-5.2-fp8", "b200", 1, 8, "", 0},
		{"glm-5.2-fp8", "b200", 1, 8, "", 3},
		{"glm-5.2-fp8", "h200", 1, 8, "", 0},
		{"glm-5.2-fp8", "h200", 1, 8, "", 3},
		{"glm-5.2-nvfp4", "gb300", 4, 1, glm52FP4, 3},
		{"glm-5.2-nvfp4", "gb300", 1, 4, glm52FP4, 1},
	} {
		name, engine := fmt.Sprintf("%s %s tp%d dp%d chain %d", c.model, c.chip, c.tp, c.dp, c.chain), c.engine
		if c.chain > 0 {
			engine += chainDraft(c.chain)
		}
		stepsGrow(t, name, dsv4Price(t, ciDoc(c.model, c.chip, c.tp, c.dp, engine), c.dp), c.chain == 3)
	}
}

// GIVEN a model served with attention data parallelism, whose ranks share the experts and the vocabulary
// WHEN its pool is lowered and one rank's step is priced
// THEN the target and its drafter hand every rank back what they gather, and communicate only between the two; a rank's step costs more as the other ranks bring more
// tokens and more as its own do; and a step costs more with every draft.
func TestSGLangCIDataParallelRanksShareTheirExperts(t *testing.T) {
	for _, c := range []struct {
		model, chip string
		dp          int
		engine      string
	}{
		{"glm-5.2-fp8", "b200", 8, ""},
		{"glm-5.2-fp8", "h200", 8, ""},
		{"glm-5.2-nvfp4", "gb300", 4, glm52FP4},
	} {
		in, drafting, err := sglangOpenDoc(ciDoc(c.model, c.chip, 1, c.dp, c.engine+chainDraft(3)))
		if err != nil {
			t.Fatal(err)
		}
		for what, layers := range map[string][]plan.LoweredLayer{"target": in.Lowered.Plan.Forward, "drafter": in.Lowered.Plan.DraftLayers} {
			out, trips, slice := 0, 0, 0
			for i := range layers {
				switch layers[i].Role {
				case plan.RoleDPGather:
					out, trips = out+1, trips+1
				case plan.RoleDPScatter:
					out--
				}
				if l := &layers[i]; l.Collective != nil && out == 0 && l.Role != plan.RoleDPScatter {
					t.Errorf("%s %s: the %s's %s is over %d ranks, outside what they share", c.model, c.chip, what, l.Role, l.Collective.Group)
				}
				switch layers[i].Role {
				case plan.RoleLMHead:
					slice = layers[i].Shape.N
				case plan.RoleGreedySampler:
					if slice*c.dp != layers[i].Shape.N {
						t.Errorf("%s %s: the %s's %d ranks hold %d of %d words each", c.model, c.chip, what, c.dp, slice, layers[i].Shape.N)
					}
				}
				if out < 0 || out > 1 {
					t.Fatalf("%s %s: entry %d of the %s leaves %d gathers open", c.model, c.chip, i, what, out)
				}
			}
			if out != 0 || trips < 2 { // a layer's experts and the vocabulary
				t.Errorf("%s %s: the %s gathers %d times and keeps %d", c.model, c.chip, what, trips, out)
			}
		}
		step := func(k *latencykernel.Layered, chain, own, group int) float64 {
			b := decodeBatch(own, 8192)
			for i := range b.Reqs {
				b.Reqs[i].Scheduled += chain // a verify brings the drafts and the last token
			}
			b.GroupTokens = (chain + 1) * group
			return k.StepTimeInto(b, nil).Overlap.Seconds()
		}
		if a, b := step(drafting, 3, 2, 16), step(drafting, 3, 2, 128); a >= b {
			t.Errorf("%s %s: 2 requests of the group's 16 take %v, of its 128 %v", c.model, c.chip, a, b)
		}
		if a, b := step(drafting, 3, 2, 128), step(drafting, 3, 16, 128); a >= b {
			t.Errorf("%s %s: 2 requests of the group's 128 take %v, 16 of them %v", c.model, c.chip, a, b)
		}
		// the drafter runs its own experts over what the group drafts, and none for a prompt's chunk that is not its last
		drafts := func(b kernel.Batch) float64 {
			with := drafting.StepTimeInto(b, nil).Overlap.Seconds()
			b.SkipDrafts = true
			return with - drafting.StepTimeInto(b, nil).Overlap.Seconds()
		}
		verify := func(group int) kernel.Batch {
			b := draftedBatch(2, 8192)
			b.GroupTokens = 4 * group
			return b
		}
		if a, b := drafts(verify(16)), drafts(verify(1024)); a <= 0 || a >= b {
			t.Errorf("%s %s: the drafter takes %v where the group drafts for 16 requests, %v for 1024", c.model, c.chip, a, b)
		}
		chunk := kernel.Batch{Reqs: []kernel.ReqShape{{Scheduled: 4096, PromptLen: 65536}}, GroupTokens: 4096 * c.dp}
		last := chunkBatch(4096, 0)
		last.GroupTokens = chunk.GroupTokens
		if a, b := drafts(chunk), drafts(last); a < 0 || a >= b {
			t.Errorf("%s %s: the drafter takes %v on a chunk in the middle of a prompt, %v on the last", c.model, c.chip, a, b)
		}
		single, err := sglangLayeredOfDoc(ciDoc(c.model, c.chip, 1, c.dp, c.engine+chainDraft(1)))
		if err != nil {
			t.Fatal(err)
		}
		plain, err := sglangLayeredOfDoc(ciDoc(c.model, c.chip, 1, c.dp, c.engine))
		if err != nil {
			t.Fatal(err)
		}
		if a, b, d := step(plain, 0, 2, 16), step(single, 1, 2, 16), step(drafting, 3, 2, 16); a >= b || b >= d {
			t.Errorf("%s %s: two requests take %v without drafts, %v with one and %v with three", c.model, c.chip, a, b, d)
		}
	}
}
