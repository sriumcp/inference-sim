// EXPERIMENTAL (DESIGN_R4 §2): DeepSeek-V4-Pro on SGLang under the layered core, in the layouts it is deployed in.

package cmd

import (
	"fmt"
	"strings"
	"testing"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/contracts/kernel"
)

const (
	dsv4Engine  = "attention_backend: dsv4, kv_cache_dtype: fp8_e4m3, disable_radix_cache: true, max_running_requests: 256, chunked_prefill_size: 8192, max_prefill_tokens: 16384, mem_fraction_static: 0.82"
	dsv4Drafter = ", speculative_algorithm: EAGLE, speculative_eagle_topk: 1, speculative_num_draft_tokens: 4, speculative_num_steps: 3"
)

func dsv4Doc(chip string, tp, dp int, experts bool, engine string) string {
	return fmt.Sprintf(`kind: Scenario
name: f
model: deepseek-v4-pro
engine: {kind: sglang}
cluster: {hardware: %s, nodes: 1, gpus_per_node: 8}
coefficients: [cost-model-primitives, cost-model-collectives, cost-model-host-overheads, cost-model-attention, cost-model-recurrent, cost-model-memory]
---
kind: Deployment
name: f
pricing: {core: layered}
pools:
  - role: colocated
    nodes: 1
    parallel: {tp: %d, pp: 1, dp: %d, enable_expert_parallel: %t}
    engine: {%s%s}
`, chip, tp, dp, experts, dsv4Engine, engine)
}

// dsv4Price is the seconds of a step of that deployment on each data-parallel rank alike.
func dsv4Price(t *testing.T, doc string, ranks int) func(kernel.Batch) float64 {
	t.Helper()
	k, err := sglangLayeredOfDoc(doc)
	if err != nil {
		t.Fatal(err)
	}
	return func(b kernel.Batch) float64 {
		if ranks > 1 {
			for _, r := range b.Reqs {
				b.GroupTokens += ranks * r.Scheduled
			}
		}
		return k.StepTimeInto(b, nil).Overlap.Seconds()
	}
}

func chunkBatch(n, computed int) kernel.Batch {
	return kernel.Batch{Reqs: []kernel.ReqShape{{Scheduled: n, Computed: computed, PromptLen: n + computed}}}
}

// draftedBatch is b requests at context ctx that each verify three drafted tokens.
func draftedBatch(b, ctx int) kernel.Batch {
	var x kernel.Batch
	for range b {
		x.Reqs = append(x.Reqs, kernel.ReqShape{Scheduled: 4, Computed: ctx, PromptLen: ctx})
	}
	return x
}

// GIVEN DeepSeek-V4-Pro on B200 tensor parallel over eight and four ranks, with its drafter, with attention data parallelism
// over gathered experts, over split ones and on MegaMoE, and on H200 on Marlin with and without its drafter
// WHEN steps of more requests, longer contexts, longer prompts and prompts further into a request are priced
// THEN none is cheaper than the smaller one beyond the host's floor, and the largest costs more; and since a token reads its
// window and at most the index's records, a context sixteen times as long costs a decode less than half as much again.
func TestSGLangDeepSeekV4StepsGrowWithTheirWork(t *testing.T) {
	for _, c := range []struct {
		name, doc string
		ranks     int
		drafts    bool
	}{
		{"tp8", dsv4Doc("b200", 8, 1, false, ""), 1, false},
		{"tp4", dsv4Doc("b200", 4, 1, false, ", sglang_build: v0.5.12"), 1, false},
		{"tp8 drafting", dsv4Doc("b200", 8, 1, false, dsv4Drafter), 1, true},
		{"dp4", dsv4Doc("b200", 1, 4, false, ""), 4, false},
		{"dp8 split experts", dsv4Doc("b200", 1, 8, true, ""), 8, false},
		{"tp8 drafting at v0.5.20", dsv4Doc("b200", 8, 1, false, ", sglang_build: v0.5.20"+dsv4Drafter), 1, true},
		{"dp8 on MegaMoE", dsv4Doc("b200", 1, 8, true, ", sglang_build: v0.5.19, moe_a2a_backend: megamoe, enable_w4a4_mxfp4_megamoe: true"), 8, false},
		{"h200", dsv4Doc("h200", 8, 1, false, ", moe_runner_backend: marlin"), 1, false},
		{"h200 drafting", dsv4Doc("h200", 8, 1, false, ", moe_runner_backend: marlin"+dsv4Drafter), 1, true},
	} {
		price := dsv4Price(t, c.doc, c.ranks)
		stepsGrow(t, c.name, price, c.drafts)
		step := decodeBatch
		if c.drafts {
			step = draftedBatch
		}
		if a, b := price(step(16, 4096)), price(step(16, 65536)); b > 1.5*a {
			t.Errorf("%s: 16 requests at 4k and 64k contexts: %v, %v", c.name, a, b)
		}
	}
}

// GIVEN the same deployments in pairs that differ in one thing
// WHEN one step is priced on both
// THEN a verify of four tokens costs more than a decode of one but less than four times it; four ranks are slower than
// eight; and v0.5.14, which pads a rank's 16 heads to 64 where v0.5.13 pads them to 128, saves more of a
// step there than, by its launches alone, on a rank that holds all 128.
func TestSGLangDeepSeekV4ComparesDeployments(t *testing.T) {
	eight, four := dsv4Price(t, dsv4Doc("b200", 8, 1, false, ""), 1), dsv4Price(t, dsv4Doc("b200", 4, 1, false, ""), 1)
	drafting := dsv4Price(t, dsv4Doc("b200", 8, 1, false, dsv4Drafter), 1)
	if a, b := eight(decodeBatch(16, 8192)), drafting(draftedBatch(16, 8192)); b <= a || b >= 4*a {
		t.Errorf("a verify of four tokens takes %v, a decode of one %v", b, a)
	}
	for _, b := range []kernel.Batch{decodeBatch(64, 8192), chunkBatch(8192, 0)} {
		if x, y := eight(b), four(b); y <= x {
			t.Errorf("%d requests of %d tokens take %v on four ranks, %v on eight", len(b.Reqs), b.Reqs[0].Scheduled, y, x)
		}
	}
	var gains [2]float64
	for i, c := range [2]struct{ tp, dp int }{{8, 1}, {1, 4}} {
		older := dsv4Price(t, dsv4Doc("b200", c.tp, c.dp, false, ", sglang_build: v0.5.13"), c.dp)
		newer := dsv4Price(t, dsv4Doc("b200", c.tp, c.dp, false, ", sglang_build: v0.5.14"), c.dp)
		x, y := older(decodeBatch(64, 8192)), newer(decodeBatch(64, 8192))
		gains[i] = 1 - float64(y)/float64(x)
	}
	if gains[1] < 0 || gains[0] <= gains[1] {
		t.Errorf("v0.5.14 saves %.4f of a step where a rank holds 16 heads, %.4f where it holds them all", gains[0], gains[1])
	}
}

// GIVEN a deployment of the model with one setting changed to another SGLang has
// WHEN the pool is lowered
// THEN it is refused by name rather than priced as the lowered one.
func TestSGLangDeepSeekV4RefusesWhatItDoesNotLower(t *testing.T) {
	for name, doc := range map[string]string{
		"MegaMoE without split experts": dsv4Doc("b200", 8, 1, false, ", sglang_build: v0.5.19, moe_a2a_backend: megamoe"),
		"bf16 cache":                    strings.Replace(dsv4Doc("b200", 8, 1, false, ""), "fp8_e4m3", "bfloat16", 1),
		"another linear":                dsv4Doc("b200", 8, 1, false, ", fp8_gemm_runner_backend: flashinfer_trtllm"),
		"the default runner on H200":    dsv4Doc("h200", 8, 1, false, ""),
		"Marlin on B200":                dsv4Doc("b200", 8, 1, false, ", moe_runner_backend: marlin"),
	} {
		if _, err := sglangLayeredOfDoc(doc); err == nil || !strings.Contains(err.Error(), "layered forward") && !strings.Contains(err.Error(), "marlin") {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// GIVEN the experts split over eight data-parallel ranks, which DeepGEMM's MegaMoE serves in one launch
// WHEN the pool is lowered and one rank's step of 64 requests is priced
// THEN no launch around the experts sends or returns tokens, since that one does both; and the step costs more as the other
// ranks hand the experts more tokens, and more as the rank brings more of its own.
func TestSGLangDeepSeekV4SplitExpertsReturnWhatTheySend(t *testing.T) {
	split := dsv4Doc("b200", 1, 8, true, ", sglang_build: v0.5.19, moe_a2a_backend: megamoe")
	in, _, err := sglangOpenDoc(split)
	if err != nil {
		t.Fatal(err)
	}
	for i := range in.Lowered.Plan.Forward {
		if e := &in.Lowered.Plan.Forward[i]; e.Role == plan.RoleMoEDispatch || e.Role == plan.RoleMoECombine {
			t.Errorf("layer %d also launches %s", e.Layer, e.Role)
		}
	}
	step := func(own, group int) float64 {
		b := decodeBatch(own, 8192)
		b.GroupTokens = group
		return dsv4Price(t, split, 1)(b)
	}
	if few, more := step(64, 128), step(64, 512); few >= more {
		t.Errorf("a rank's step takes %v where the group brings 128 tokens and %v where it brings 512", few, more)
	}
	if few, more := step(16, 512), step(64, 512); few >= more {
		t.Errorf("16 requests take %v and 64 take %v", few, more)
	}
}

// stepsGrow checks that a step of more requests, longer contexts, longer prompts or prompts further into a request is never
// cheaper than the smaller one beyond the host's floor, and that the largest costs more.
func stepsGrow(t *testing.T, name string, price func(kernel.Batch) float64, drafts bool) {
	t.Helper()
	step := decodeBatch
	if drafts {
		step = draftedBatch
	}
	requests, contexts, prompts, depths := []int{1, 2, 4, 16, 64}, []int{100, 1000, 4096, 9000, 60000}, []int{100, 1024, 2048, 4096, 8192}, []int{0, 1000, 8192, 16384, 60000}
	for what, s := range map[string]struct {
		slack float64
		step  func(int) kernel.Batch
	}{
		"requests": {0, func(i int) kernel.Batch { return step(requests[i], 8192) }},
		"contexts": {0, func(i int) kernel.Batch { return step(16, contexts[i]) }},
		"prompts":  {0.01, func(i int) kernel.Batch { return chunkBatch(prompts[i], 0) }},
		"depths":   {0.01, func(i int) kernel.Batch { return chunkBatch(8192, depths[i]) }},
	} {
		for i := 1; i < 5; i++ {
			if a, b := price(s.step(i-1)), price(s.step(i)); b < a*(1-s.slack) {
				t.Errorf("%s: %s: step %d takes %v, the smaller one %v", name, what, i, b, a)
			}
		}
		if a, b := price(s.step(0)), price(s.step(4)); b <= a {
			t.Errorf("%s: %s: the largest step takes %v, the smallest %v", name, what, b, a)
		}
	}
}
