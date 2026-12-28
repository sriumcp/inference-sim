// EXPERIMENTAL (DESIGN_R4 §2): the deployments of SGLang's nightly and weekly runs under the layered core.

package cmd

import (
	"fmt"
	"maps"
	"strings"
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

// gptOssDraft is SGLang's nightly draft for gpt-oss: three drafts of an EAGLE3 head in a checkpoint of its own.
const gptOssDraft = ", speculative_algorithm: EAGLE3, speculative_draft_model_path: lmsys/EAGLE3-gpt-oss-120b-bf16, speculative_eagle_topk: 1, speculative_num_steps: 3, speculative_num_draft_tokens: 4"

// extraBuffer keeps a second state for the radix cache, which Qwen3.5's drafts need.
const extraBuffer = ", mamba_radix_cache_strategy: extra_buffer"

// qwen35Draft is SGLang's nightly draft for Qwen3.5: three drafts of the checkpoint's own MTP layer.
var qwen35Draft = extraBuffer + chainDraft(3)

// splitExperts is a deployment with the experts split over its ranks (--ep).
func splitExperts(doc string) string {
	return strings.Replace(doc, "enable_expert_parallel: false", "enable_expert_parallel: true", 1)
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
	}{
		{"glm-5.2-fp8", "b200", 8, 1, ""},
		{"glm-5.2-fp8", "b200", 1, 8, ""},
		{"glm-5.2-fp8", "b200", 1, 8, chainDraft(3)},
		{"glm-5.2-fp8", "h200", 1, 8, ""},
		{"glm-5.2-fp8", "h200", 1, 8, chainDraft(3)},
		{"glm-5.2-nvfp4", "gb300", 4, 1, glm52FP4 + chainDraft(3)},
		{"glm-5.2-nvfp4", "gb300", 1, 4, glm52FP4 + chainDraft(1)},
		{"gpt-oss-120b", "h200", 8, 1, ""},
		{"gpt-oss-120b", "b200", 8, 1, ""},
		{"gpt-oss-120b", "h200", 8, 1, gptOssDraft},
		{"gpt-oss-120b", "b200", 8, 1, gptOssDraft},
		{"minimax-m2.5", "h200", 8, 1, ""},
		{"minimax-m2.5", "b200", 8, 1, ""},
		{"minimax-m2.5", "h200", 1, 8, ""},
		{"minimax-m2.5", "b200", 1, 8, ""},
		{"qwen3.5-397b-a17b-fp8", "h200", 8, 1, ""},
		{"qwen3.5-397b-a17b-fp8", "h200", 1, 8, ""},
		{"qwen3.5-397b-a17b-fp8", "h200", 1, 8, qwen35Draft},
		{"qwen3.5-397b-a17b-fp8", "b200", 8, 1, ""},
		{"qwen3.5-397b-a17b-fp8", "b200", 1, 8, ""},
		{"qwen3.5-397b-a17b-fp8", "b200", 1, 8, qwen35Draft},
	} {
		doc := ciDoc(c.model, c.chip, c.tp, c.dp, c.engine)
		if c.model == "minimax-m2.5" {
			doc = splitExperts(doc)
		}
		name := fmt.Sprintf("%s %s tp%d dp%d%s", c.model, c.chip, c.tp, c.dp, c.engine)
		stepsGrow(t, name, dsv4Price(t, doc, c.dp), strings.Contains(c.engine, "num_draft_tokens: 4"))
	}
}

// GIVEN gpt-oss on eight ranks, whose expert kernels take widths padded to 128
// WHEN its pool is lowered with and without its EAGLE3 drafter
// THEN the drafter leaves the target's layers as they are but for the projection of the hidden states it reads, which the target
// runs once a step; each of its products joins to the next one's width; its head covers its own vocabulary, not the target's;
// and a step that verifies drafts costs more than the same rows without a drafter.
func TestSGLangCIGptOssDraftsWithAHeadOfItsOwn(t *testing.T) {
	for _, chip := range []string{"h200", "b200"} {
		plain, alone, err := sglangOpenDoc(ciDoc("gpt-oss-120b", chip, 8, 1, ""))
		if err != nil {
			t.Fatal(err)
		}
		in, drafting, err := sglangOpenDoc(ciDoc("gpt-oss-120b", chip, 8, 1, gptOssDraft))
		if err != nil {
			t.Fatal(err)
		}
		roles := func(ls []plan.LoweredLayer) map[string]int {
			n := map[string]int{}
			for _, l := range ls {
				n[l.Role]++
			}
			return n
		}
		target, drafter := roles(in.Lowered.Plan.Forward), in.Lowered.Plan.DraftLayers
		target[plan.RoleLinear]--
		if want := roles(plain.Lowered.Plan.Forward); !maps.Equal(target, want) {
			t.Errorf("%s: beside its drafter the target states %v, want %v and one projection", chip, target, want)
		}
		sums := 0
		for _, l := range plain.Lowered.Plan.Forward {
			if l.Role == plan.RoleAllReduceNorm && l.Collective != nil {
				sums++
			}
		}
		if sums != 2*36 {
			t.Errorf("%s: 36 layers sum their attention and experts over the ranks %d times", chip, sums)
		}
		width, words, weights := 2*2880, 0, 0
		for _, l := range drafter {
			switch l.Role {
			case plan.RoleLinear:
				weights += l.Shape.N * l.Shape.K * 8
				if l.Shape.K != width && l.Shape.K*8 != width { // whole on every rank, or this rank's share
					t.Errorf("%s: a product of the drafter takes %d values where %d reach it", chip, l.Shape.K, width)
				}
				if width = 2880; l.Shape.N != 2880 { // the attention's output is 32 heads of 128, the gated product's half as wide
					width = map[bool]int{true: 32 * 128, false: l.Shape.N * 8 / 2}[l.Shape.K == 2*2880]
				}
			case plan.RoleLMHead:
				words = l.Shape.N * 8
			}
		}
		// The checkpoint's layer: queries, keys and values, the attention's output, the gated product and its way down.
		if want := 6144*5760 + 2880*4096 + 32768*2880 + 2880*16384; weights != want {
			t.Errorf("%s: the drafter's products hold %d weights over 8 ranks, its checkpoint's %d", chip, weights, want)
		}
		if words != 32000 {
			t.Errorf("%s: the drafter's head ranks %d words, its checkpoint 32000", chip, words)
		}
		b := draftedBatch(16, 8192)
		if a, d := alone.StepTimeInto(b, nil).Overlap, drafting.StepTimeInto(b, nil).Overlap; a >= d {
			t.Errorf("%s: the step takes %v with a drafter and %v without", chip, d, a)
		}
	}
}

// GIVEN MiniMax-M2.5, whose layers sum the squares of each token's queries and keys over the ranks
// WHEN a prompt has an odd number of tokens
// THEN it costs no more than the prompt one token longer: SGLang pads the sums, so its own all-reduce takes them either way.
func TestSGLangCIMiniMaxPadsItsSums(t *testing.T) {
	for _, chip := range []string{"h200", "b200"} {
		price := dsv4Price(t, splitExperts(ciDoc("minimax-m2.5", chip, 8, 1, "")), 1)
		for _, n := range []int{1, 7, 101, 1001} {
			if odd, even := price(chunkBatch(n, 0)), price(chunkBatch(n+1, 0)); odd > even+1e-6 {
				t.Errorf("%s: a prompt of %d tokens takes %v, of %d %v", chip, n, odd, n+1, even)
			}
		}
	}
}

// GIVEN one checkpoint served over 4 tensor-parallel ranks
// WHEN the ranks split every expert among them (--ep 1) and WHEN each holds a quarter of the experts whole (--ep 4)
// THEN a long prompt, which reaches every expert, costs a rank about the same: it holds a quarter of the weights either way.
// Over 8 ranks a split expert's 192 rows are no whole number of 128-row scale blocks, which SGLang refuses.
func TestSGLangCIEitherSplitGivesARankItsShare(t *testing.T) {
	for _, chip := range []string{"h200", "b200"} {
		doc, b := ciDoc("minimax-m2.5", chip, 4, 1, ""), chunkBatch(8192, 0)
		if each, whole := dsv4Price(t, doc, 1)(b), dsv4Price(t, splitExperts(doc), 1)(b); each > 3*whole/2 || whole > 3*each/2 {
			t.Errorf("%s: 8192 tokens take %v with every expert split, %v with whole experts", chip, each, whole)
		}
		if _, _, err := sglangOpenDoc(ciDoc("minimax-m2.5", chip, 8, 1, "")); err == nil {
			t.Errorf("%s: experts split over 8 ranks open, where their scale blocks do not divide", chip)
		}
	}
}

// GIVEN MiniMax-M2.5 with each data-parallel rank's experts split over the ranks
// WHEN the other ranks bring more tokens to a step
// THEN the step costs more.
func TestSGLangCIMiniMaxRanksShareTheirExperts(t *testing.T) {
	for _, chip := range []string{"h200", "b200"} {
		k, err := sglangLayeredOfDoc(splitExperts(ciDoc("minimax-m2.5", chip, 1, 8, "")))
		if err != nil {
			t.Fatal(err)
		}
		last := 0.0
		for _, group := range []int{8, 64, 512, 2048} {
			b := decodeBatch(8, 8192)
			b.GroupTokens = group
			d := k.StepTimeInto(b, nil).Overlap.Seconds()
			if d <= last {
				t.Errorf("%s: 8 requests take %v where the group runs %d, %v where it runs fewer", chip, d, group, last)
			}
			last = d
		}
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
		{"qwen3.5-397b-a17b-fp8", "b200", 8, extraBuffer},
		{"qwen3.5-397b-a17b-fp8", "h200", 8, extraBuffer},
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
