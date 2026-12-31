// EXPERIMENTAL (DESIGN_R4 §2): how SGLang releases up to v0.5.13 run a speculating server's drafter and commit.

package cmd

import (
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/inference-sim/inference-sim/substrate/contracts/kernel"
	"github.com/inference-sim/inference-sim/substrate/contracts/spec/coefficient"
	latencykernel "github.com/inference-sim/inference-sim/substrate/kernel"
)

const (
	hopperQwen, blackwellQwen = "qwen3.5-fp8-h100-tp8-ep8-sglang.yaml", "qwen3.5-nvfp4-b200-tp2-sglang.yaml"
	chainOf2                  = "engine: {speculative_algorithm: EAGLE, speculative_num_steps: 2, speculative_eagle_topk: 1, speculative_num_draft_tokens: 3, "
)

// extraVerify is what a verify of n requests, each with ctx tokens in the cache, costs in release build beyond release
// than, in ms; settings are engine fields both servers set.
func extraVerify(t *testing.T, file, build, than, settings string) func(n, ctx int) float64 {
	t.Helper()
	open := func(release string) *latencykernel.Layered {
		return releasePool(t, file, "", "engine: {trust", chainOf2+settings+sglangBuildKey+": "+release+", trust")
	}
	old, next := open(build), open(than)
	return func(n, ctx int) float64 {
		return stepMS(old, rowsBatch(n, 3, ctx)) - stepMS(next, rowsBatch(n, 3, ctx))
	}
}

func stepMS(k *latencykernel.Layered, b kernel.Batch) float64 {
	return k.StepTimeInto(b, nil).Overlap.Seconds() * 1e3
}

// GIVEN a drafting server on Hopper, whose attention is FlashInfer's, under the last release with no graph for the pass that
// extends the drafter, and under the first with one
// WHEN both price the same steps
// THEN a verify costs the older release milliseconds more, the time of issuing that pass, which neither the requests nor
// their cache change much; and steps that verify nothing cost the same.
func TestAnUncapturedDraftPassCostsItsLaunches(t *testing.T) {
	extra := extraVerify(t, hopperQwen, "v0.5.13", "v0.5.14", "")
	few, many, longer := extra(2, 8000), extra(16, 8000), extra(16, 32000)
	if few < 1 || few > 10 {
		t.Errorf("2 verifies cost %v ms more", few)
	}
	for _, x := range []float64{many, longer} {
		if math.Abs(x-few) > few/4 {
			t.Errorf("extra ms: %v of 2 verifies, %v of 16, %v of 16 over a longer cache", few, many, longer)
		}
	}
	old, next := verifyPool(t, "v0.5.13"), verifyPool(t, "v0.5.14")
	for _, b := range []kernel.Batch{decodeBatch(32, 8000), prefillBatch(4096)} {
		if a, c := stepMS(old, b), stepMS(next, b); a != c {
			t.Errorf("a step with no verify: %v ms in the older release, %v in the next", a, c)
		}
	}
}

// GIVEN the same two releases WHEN the drafter's attention is not FlashInfer's, or the server runs the worker without the
// overlap scheduler, which captures the pass in every release THEN a verify costs the older release at most half as much more
// as where the pass is uncaptured: its dearer launches, and the host's wait, but not the pass's own launches.
func TestOnlyFlashInfersOverlappedDraftPassIsUncaptured(t *testing.T) {
	uncaptured := extraVerify(t, hopperQwen, "v0.5.13", "v0.5.14", "")(4, 8000)
	for name, c := range map[string]struct{ file, settings string }{
		"no overlap": {hopperQwen, "disable_overlap_schedule: true, "},
		"TensorRT":   {blackwellQwen, ""},
	} {
		if x := extraVerify(t, c.file, "v0.5.13", "v0.5.14", c.settings)(4, 8000); x < 0 || x > uncaptured/2 {
			t.Errorf("%s: %v ms more, against %v where the pass is uncaptured", name, x, uncaptured)
		}
	}
}

// GIVEN Blackwell servers whose every pass is captured WHEN the older release's host waits for the verify and that of v0.5.14,
// whose TRT-LLM attention reads no lengths on the host, does not THEN no verify is cheaper in the older, and none is dearer by more than the host's own work, a millisecond or so.
func TestAHostThatAwaitsTheVerifyCostsAtMostItsOwnWork(t *testing.T) {
	extra := extraVerify(t, blackwellQwen, "v0.5.12", "v0.5.14", "")
	some := false
	for _, n := range []int{1, 4, 16, 64} {
		x := extra(n, 8000)
		if x < 0 || x > 3 {
			t.Errorf("%d verifies cost %v ms more", n, x)
		}
		some = some || x > 0
	}
	if !some {
		t.Error("the wait never costs anything")
	}
}

// GIVEN the last release that commits accepted states with PyTorch's indexing, and the first with a fused kernel
// WHEN verifies are priced without the overlap scheduler THEN the older release is dearer by an amount that grows with the
// requests, whose states it copies element by element, and does not depend on the attention cache they read.
func TestAnIndexedCommitCostsEachRequestItsState(t *testing.T) {
	extra := extraVerify(t, blackwellQwen, "v0.5.9", "v0.5.10", "disable_overlap_schedule: true, ")
	four, eight, sixteen, longer := extra(4, 8000), extra(8, 8000), extra(16, 8000), extra(16, 32000)
	if four <= 0 || eight <= four || math.Abs((sixteen-eight)-2*(eight-four)) > 0.3*(sixteen-eight) { // a few requests' copies partly hide behind their launches
		t.Errorf("extra ms of 4, 8 and 16 verifies: %v, %v, %v", four, eight, sixteen)
	}
	if math.Abs(longer-sixteen) > 0.05*sixteen {
		t.Errorf("extra ms of 16 verifies: %v, over a longer cache %v", sixteen, longer)
	}
}

// GIVEN the last release whose servers without the overlap scheduler run the older draft worker, and the first that does not
// WHEN both price a drafting server's verifies and a server with no drafter
// THEN the older worker costs a verify more, and more again for every further request, by the same time each; and a server
// with no drafter costs the same in both.
func TestTheOlderDraftWorkerWalksEveryRequest(t *testing.T) {
	extra := extraVerify(t, blackwellQwen, "v0.5.12", "v0.5.13", "disable_overlap_schedule: true, linear_attn_decode_backend: triton, ")
	two, four, eight := extra(2, 8000), extra(4, 8000), extra(8, 8000)
	if two <= 0 || four-two < 1e-3 || math.Abs((eight-four)-2*(four-two)) > 1e-3 {
		t.Errorf("extra ms of 2, 4 and 8 verifies: %v, %v, %v", two, four, eight)
	}
	undrafted := func(release string) float64 {
		k := releasePool(t, blackwellQwen, "", "engine: {trust", "engine: {disable_overlap_schedule: true, "+sglangBuildKey+": "+release+", trust")
		return stepMS(k, decodeBatch(8, 8000))
	}
	if old, next := undrafted("v0.5.12"), undrafted("v0.5.13"); old != next {
		t.Errorf("a decode with no drafter: %v ms in the older release, %v in the next", old, next)
	}
}

// GIVEN a server whose drafter runs one pass a token, and one whose drafter proposes a whole block in one pass
// WHEN the time a verify takes to settle grows tenfold
// THEN the first server's verify costs more and the second's the same: SGLang accepts a block in one fused kernel.
func TestOnlyADrafterOfOnePassATokenSettlesItsVerify(t *testing.T) {
	const dflash = "speculative_algorithm: DFLASH, speculative_draft_model_path: muse-spark-open-dflash2, speculative_num_draft_tokens: 8, "
	qwen, err := os.ReadFile(filepath.Join(sglLayeredDir, blackwellQwen))
	if err != nil {
		t.Fatal(err)
	}
	for name, c := range map[string]struct {
		doc     string
		settles bool
	}{
		"a pass a token":   {strings.ReplaceAll(string(qwen), "engine: {trust", chainOf2+"trust"), true},
		"a block one pass": {museDoc("b200", 8, dflash), false},
	} {
		in, base, err := sglangOpenDoc(c.doc)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		slow := settlingSlower(t, in, 10)
		b := rowsBatch(1, 3, 8000)
		if was, is := stepMS(base, b), stepMS(slow, b); (is > was) != c.settles || is < was {
			t.Errorf("%s: a verify costs %v ms, and %v where settling takes ten times as long", name, was, is)
		}
	}
}

// settlingSlower is the pool of in where a verify takes times as long to settle.
func settlingSlower(t *testing.T, in latencykernel.Inputs, times float64) *latencykernel.Layered {
	t.Helper()
	sets, found := make([]*coefficient.Set, len(in.Layered)), false
	for i, s := range in.Layered {
		c := *s
		c.Coefficients = slices.Clone(s.Coefficients)
		for j := range c.Coefficients {
			if c.Coefficients[j].Name == "t_settle" {
				c.Coefficients[j].Value, found = c.Coefficients[j].Value*times, true
			}
		}
		sets[i] = &c
	}
	if !found {
		t.Fatal("no coefficient t_settle")
	}
	in.Layered = sets
	k, err := sglangLayeredOfInputs(in)
	if err != nil {
		t.Fatal(err)
	}
	return k
}
