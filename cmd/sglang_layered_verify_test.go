// EXPERIMENTAL (DESIGN_R4 §2): the verify attention of Qwen3.5 by SGLang release.

package cmd

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/inference-sim/inference-sim/substrate/contracts/kernel"
	latencykernel "github.com/inference-sim/inference-sim/substrate/kernel"
)

// verifyPool opens Qwen3.5 in block FP8 on Hopper with its own drafter, as SGLang release build runs it ("" the pin).
func verifyPool(t *testing.T, build string) *latencykernel.Layered {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(sglLayeredDir, "qwen3.5-fp8-h100-tp8-ep8-sglang.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	eng := "engine: {speculative_algorithm: EAGLE, speculative_num_steps: 2, speculative_eagle_topk: 1, speculative_num_draft_tokens: 3, "
	if build != "" {
		eng += sglangBuildKey + ": " + build + ", "
	}
	k, err := sglangLayeredOfDoc(strings.Replace(string(b), "engine: {trust", eng+"trust", 1))
	if err != nil {
		t.Fatal(err)
	}
	return k
}

func rowsBatch(n, width, ctx int) (b kernel.Batch) {
	for range n {
		b.Reqs = append(b.Reqs, kernel.ReqShape{Scheduled: width, Computed: ctx, PromptLen: ctx / 2})
	}
	return b
}

// GIVEN the last release whose FlashInfer has the slow masked kernel, and the next
// WHEN both price verifies, plain decodes and a prefill
// THEN only the verifies differ: the older release is dearer, and by more the more cache its verifies read.
func TestAnOlderReleaseVerifiesSlowerInProportionToTheCacheRead(t *testing.T) {
	old, next := verifyPool(t, "v0.5.17"), verifyPool(t, "v0.5.18")
	ms := func(k *latencykernel.Layered, b kernel.Batch) float64 {
		return k.StepTimeInto(b, nil).Overlap.Seconds() * 1e3
	}
	extra := func(n, ctx int) float64 {
		b := rowsBatch(n, 3, ctx)
		return ms(old, b) - ms(next, b)
	}
	for _, b := range []kernel.Batch{decodeBatch(32, 8000), prefillBatch(4096)} {
		if a, c := ms(old, b), ms(next, b); a != c {
			t.Errorf("a step with no verify: %v ms in the older release, %v in the next", a, c)
		}
	}
	few, more, longer := extra(8, 16000), extra(16, 16000), extra(16, 64000)
	if few <= 0 || more < few || longer < 2*more {
		t.Errorf("extra ms of 8 verifies at 16,000 tokens %v, of 16 %v, of 16 at 64,000 %v", few, more, longer)
	}
}

// GIVEN Qwen3.5 on Hopper with its own drafter
// WHEN its verifies record their recurrent updates instead of keeping the state after every token
// THEN steps that verify get cheaper, the more requests verify the more is saved, and every other step costs the same.
func TestRecordingRecurrentUpdatesMakesOnlyVerifiesCheaper(t *testing.T) {
	const replay = "enable_linear_replayssm_spec: true, "
	for _, state := range []string{"", bf16State} {
		draft := "speculative_algorithm: EAGLE, speculative_num_steps: 2, speculative_eagle_topk: 1, speculative_num_draft_tokens: 3, " + state
		saved := func(b kernel.Batch) float64 { return us(t, true, "", draft, b) - us(t, true, "", draft+replay, b) }
		for _, b := range []kernel.Batch{decodeBatch(32, 8000), prefillBatch(4096)} {
			if d := saved(b); !near(d, 0) {
				t.Errorf("state %q: a step with no verify costs %v us less", state, d)
			}
		}
		if few, many := saved(rowsBatch(4, 3, 4000)), saved(rowsBatch(16, 3, 4000)); few <= 0 || many < 2*few {
			t.Errorf("state %q: recording saves %v us over 4 verifies and %v over 16", state, few, many)
		}
	}
}
