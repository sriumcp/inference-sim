package kernelmodel

import (
	"fmt"
	"strings"
	"testing"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/contracts/kernel"
)

const (
	flash41    = "deepseek-v4.1-flash"
	hostEngram = ", engram_config: {cpu_offload: true}"
)

func drafting(k int) string {
	return fmt.Sprintf(", speculative_config: {method: dspark, num_speculative_tokens: %d}", k)
}

// flash41Doc is a DeepSeek-V4.1-Flash server whose requests may be 131,072 tokens long.
func flash41Doc(hardware, parallel, engine string) string {
	return strings.Replace(draftDoc(flash41, hardware, parallel, engine), "max_model_len: 9472", "max_model_len: 131072", 1)
}

func at(scheduled, computed int) []ReqShape {
	return []ReqShape{{Scheduled: scheduled, Computed: computed, PromptLen: computed + scheduled}}
}

// GIVEN DeepSeek-V4.1-Flash on every GPU it is served on, in one tensor-parallel group and as one rank of an expert-parallel one
// WHEN prompt chunks, decodes and verifies are priced
// THEN more tokens, a longer context and more requests each cost more, and doubling a chunk costs at most twice as much.
func TestDSV41StepsGrowWithTheirWork(t *testing.T) {
	const ep = "tp: 1, pp: 1, dp: 8, enable_expert_parallel: true"
	for _, c := range []struct{ hw, parallel string }{{"h100", tp8}, {"h200", "tp: 4, pp: 1, dp: 1"}, {"b200", "tp: 2, pp: 1, dp: 1"}, {"b200", ep}, {"b300", "tp: 4, pp: 1, dp: 1"}, {"b300", ep}} {
		m := openDSV4(t, flash41Doc(c.hw, c.parallel, hostEngram+drafting(3)))
		for what, steps := range map[string][][]ReqShape{
			"prompt tokens":         {at(1024, 0), at(2048, 0), at(4096, 0), at(8192, 0)},
			"context of a chunk":    {at(4096, 0), at(4096, 32768), at(4096, 100000)},
			"requests":              {listedVerifies(1, 4, 20000), listedVerifies(16, 4, 20000), listedVerifies(128, 4, 20000)},
			"context of the verify": {listedVerifies(64, 4, 1000), listedVerifies(64, 4, 100000)},
		} {
			p := mustPrice(t, m, nil, steps...)
			for i := 1; i < len(p); i++ {
				if p[i] <= p[i-1] {
					t.Errorf("%s %s, more %s: %g s after %g", c.hw, c.parallel, what, p[i], p[i-1])
				}
				if what == "prompt tokens" && p[i] > 2*p[i-1] {
					t.Errorf("%s %s: twice the tokens cost %g s, over twice %g", c.hw, c.parallel, p[i], p[i-1])
				}
			}
		}
	}
}

// GIVEN DeepSeek-V4.1-Flash's drafter, which drafts its tokens in one block after one pass over the context
// WHEN a verify and a prompt chunk are priced with no drafter and with 3 and 5 tokens
// THEN drafting costs time, and two tokens more cost under half of what the first three did.
func TestDSV41DraftsABlockAtOnce(t *testing.T) {
	step, chunk := listedVerifies(8, 1, 4000), at(4096, 0)
	price := func(engine string) []float64 {
		return mustPrice(t, openDSV4(t, flash41Doc("b200", "tp: 4, pp: 1, dp: 1", hostEngram+engine)), nil, step, chunk)
	}
	none, three, five := price(""), price(drafting(3)), price(drafting(5))
	if !(none[0] < three[0] && three[0] < five[0]) || five[0]-three[0] >= (three[0]-none[0])/2 {
		t.Errorf("a decode step: %g s undrafted, %g with 3 tokens, %g with 5", none[0], three[0], five[0])
	}
	if none[1] >= three[1] {
		t.Errorf("a prompt chunk: %g s undrafted, %g where the drafter reads it too", none[1], three[1])
	}
}

// GIVEN a prompt chunk whose layers from TailFrom on run the last rows alone
// WHEN the rows kept and the first trimmed layer change
// THEN keeping every row is the untrimmed step, and each row or layer trimmed saves time.
func TestATrimmedTailCostsWhatItKeeps(t *testing.T) {
	m := openDSV4(t, flash41Doc("b200", "tp: 4, pp: 1, dp: 1", hostEngram))
	low := m.Lowered()
	c, err := m.layered.core(clonePlan(&low.Plan))
	if err != nil {
		t.Fatal(err)
	}
	const tokens = 8192
	price := func(from, kept int) float64 {
		reqs := at(tokens, 16384)
		reqs[0].TailRows = kept
		return c.StepTime(kernel.Batch{Reqs: reqs, TailFrom: from}).Overlap.Seconds()
	}
	whole := price(0, 0)
	if same := price(20, tokens); same/whole-1 > 1e-9 || same/whole-1 < -1e-9 {
		t.Errorf("a tail of every row costs %g s, the whole step %g", same, whole)
	}
	last := whole
	for _, kept := range []int{4096, 1024, 128} {
		got := price(20, kept)
		if got >= last {
			t.Errorf("keeping %d rows costs %g s, keeping more %g", kept, got, last)
		}
		last = got
	}
	if later := price(30, 128); later <= last || later >= whole {
		t.Errorf("trimming from layer 30 costs %g s, from layer 20 %g, nowhere %g", later, last, whole)
	}
	// 128 rows cost next to nothing beside 8,192, so the step keeps at least the share of the layers before the cut.
	if share := last / whole; share < 0.4 || share > 0.7 {
		t.Errorf("a step trimmed at layer 20 of 43 costs %.2f of the whole", share)
	}
}

// GIVEN DeepSeek-V4.1-Flash servers that differ in one setting
// WHEN steps over a long context are priced
// THEN four-bit indexer keys are read faster than eight-bit ones, and a table in host memory is no faster than one on the GPU.
func TestDSV41SettingsMoveTheStepsTheyShould(t *testing.T) {
	price := func(engine string, step []ReqShape) float64 {
		return mustPrice(t, openDSV4(t, flash41Doc("b300", "tp: 4, pp: 1, dp: 1", engine)), nil, step)[0]
	}
	long := at(8192, 110000)
	if fp8, fp4 := price(hostEngram, long), price(hostEngram+", attention_config: {indexer_kv_dtype: mxfp4}", long); fp4 >= fp8 {
		t.Errorf("four-bit indexer keys: %g s, eight-bit %g", fp4, fp8)
	}
	if host, gpu := price(hostEngram, long), price("", long); host < gpu {
		t.Errorf("the table in host memory: %g s, on the GPU %g", host, gpu)
	}
}

// GIVEN the plan of DeepSeek-V4.1-Flash on two GPUs, one drafting
// WHEN one part of its forward is made larger or dropped
// THEN the steps that run it, and no others, change: the block scores grow with the context they summarize, the gathers with
// their bytes, the host's rows with their count, and the drafter's parts only cost where it drafts.
func TestEachPartOfDSV41sForwardIsPaid(t *testing.T) {
	m := openDSV4(t, flash41Doc("b200", "tp: 2, pp: 1, dp: 1", hostEngram+drafting(3)))
	chunk, long := at(4096, 0), at(4096, 100000)
	base := mustPrice(t, m, nil, chunk, long)
	drop := func(role string, kind int) []float64 {
		n := 0
		out := mustPrice(t, m, func(p *plan.PoolPlan) {
			kept := p.Forward[:0]
			for _, l := range p.Forward {
				if l.Role == role && l.Shape.Heads == kind {
					n++
					continue
				}
				kept = append(kept, l)
			}
			p.Forward = kept
		}, chunk, long)
		if n == 0 {
			t.Fatalf("no %s of kind %d in the forward", role, kind)
		}
		return out
	}
	for _, kind := range []int{1, 2} { // an indexer's block scores, and the mask the indexers after it read
		without := drop(plan.RoleCandidateBlocks, kind)
		if a, b := base[0]-without[0], base[1]-without[1]; a <= 0 || b <= a {
			t.Errorf("candidate blocks, kind %d, cost %g s at a short context, %g at a long one", kind, a, b)
		}
	}
	for _, role := range []string{plan.RoleAllGather, plan.RoleHostGather} {
		grown := mustPrice(t, m, func(p *plan.PoolPlan) {
			eachEntry(p, role, func(l *plan.LoweredLayer) { l.Shape.N *= 64 })
		}, chunk)
		if grown[0] <= base[0] {
			t.Errorf("64 times the %s costs %g s, the plan's %g", role, grown[0], base[0])
		}
	}
}
