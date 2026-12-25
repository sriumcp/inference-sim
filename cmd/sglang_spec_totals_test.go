package cmd

import (
	"path/filepath"
	"reflect"
	"testing"

	"pgregory.net/rapid"

	"github.com/inference-sim/inference-sim/substrate/contracts/kernel"
)

// specTotalsKernel is the kernel surface the speculative totals law reads.
type specTotalsKernel interface {
	kernel.Kernel
	kernel.DecodeTotaler
	kernel.DraftTotaler
	StepFLOPs(b kernel.Batch) float64
}

// GIVEN every speculative SGLang scenario of the kernel's test roots (EAGLE, EAGLE3, MTP, a
// drafter whose first pass runs over the scheduled tokens) whose kernel declares it can price
// decodes from totals, and random steps of prefill chunks and verify rows of a random width
// (1 + K, the step's decode threshold), some on or beside a declared bound
// WHEN the step is priced with every verify listed, and with a random subset stated by width
// totals (DecodeTotals.AddRows) and their drafter's pass by its own (DecodeTotals.Draft at
// DraftWidth), with or without a pad for the drafter and with drafting skipped
// THEN the whole StepEstimate and StepFLOPs are equal bit for bit; and the batch's own counts
// (tokens, requests, the uniform decode test) are equal.
func TestSGLangSpeculativeStepsPriceByWidthTotalsAsListed(t *testing.T) {
	scenarios := []string{
		"testdata/kernel/sglang/gpt-oss-120b-b200-sglang-eagle3.yaml",
		"testdata/kernel/sglang/minimax-m3.1-flash-b300-sglang-dspark.yaml",
		"testdata/kernel/sglang/muse-spark-b200-sglang-dflash.yaml",
		"testdata/kernel/sglang/glm-5.2-fp8-b200-sglang-draftpath.yaml",
		"testdata/kernel/sglang/glm-5.2-fp8-h200-sglang-dpa-eagle.yaml",
		"testdata/bytegate/scenarios/sglang-glm-eagle.yaml",
	}
	priced := 0
	for _, sc := range scenarios {
		path, err := filepath.Abs(filepath.Join("..", sc))
		if err != nil {
			t.Fatal(err)
		}
		spec, data := sglangTestSpec(t, "glm-5-h200-fp8-sglang-tp8.yaml")
		spec.Roots = contractRoots(path)
		pool, err := sglangHost{data: data}.Open(spec)
		if err != nil {
			t.Logf("%s: not opened: %v", sc, err)
			continue
		}
		k, ok := pool.Kernel.(specTotalsKernel)
		if !ok || k.DraftWidth() == 0 {
			t.Fatalf("%s: the kernel does not draft (%T)", sc, pool.Kernel)
		}
		if _, ok := k.DecodeBounds(); ok {
			t.Fatalf("%s: a drafting kernel declares totals without their drafter's pass (DecodeBounds)", sc)
		}
		bounds, ok := k.DraftDecodeBounds()
		if !ok {
			t.Logf("%s: the kernel prices no totals", sc)
			continue
		}
		priced++
		t.Run(filepath.Base(sc), func(t *testing.T) {
			rapid.Check(t, func(rt *rapid.T) {
				w := rapid.IntRange(1, 6).Draw(rt, "width")
				full := kernel.Batch{DecodeThreshold: w}
				split := full
				var draft kernel.DecodeTotals
				var caps []int
				for _, b := range bounds {
					caps = append(caps, b.Cap*b.Entry)
				}
				n := rapid.IntRange(0, 40).Draw(rt, "requests")
				for i := 0; i < n; i++ {
					prompt := rapid.IntRange(1, 9000).Draw(rt, "prompt")
					if rapid.Bool().Draw(rt, "decode") {
						computed := prompt + rapid.IntRange(0, 6000).Draw(rt, "generated")
						if len(caps) > 0 && rapid.Bool().Draw(rt, "nearBound") {
							c := caps[rapid.IntRange(0, len(caps)-1).Draw(rt, "bound")]
							computed = max(1, c-w+rapid.IntRange(-2, 2).Draw(rt, "side"))
							prompt = min(prompt, computed)
						}
						r := kernel.ReqShape{Scheduled: w, Computed: computed, PromptLen: prompt}
						full.Reqs = append(full.Reqs, r)
						if rapid.Bool().Draw(rt, "byTotals") {
							split.Decodes.AddRows(computed, w, bounds)
							draft.AddRows(computed+w, k.DraftWidth(), bounds)
						} else {
							split.Reqs = append(split.Reqs, r)
						}
						continue
					}
					computed := rapid.IntRange(0, prompt-1).Draw(rt, "computed")
					r := kernel.ReqShape{Scheduled: rapid.IntRange(w+1, w+prompt).Draw(rt, "chunk"), Computed: computed, PromptLen: prompt}
					full.Reqs = append(full.Reqs, r)
					split.Reqs = append(split.Reqs, r)
				}
				if split.Decodes.Count > 0 {
					split.Decodes.Draft = &draft
				}
				if rapid.IntRange(0, 3).Draw(rt, "pad") == 0 {
					full.DraftPaddedTokens = rapid.IntRange(0, 128).Draw(rt, "draftPad")
				}
				full.SkipDrafts = rapid.IntRange(0, 5).Draw(rt, "skip") == 0 && full.DraftPaddedTokens == 0
				split.DraftPaddedTokens, split.SkipDrafts = full.DraftPaddedTokens, full.SkipDrafts
				if err := split.Validate(); err != nil {
					rt.Fatalf("a batch of verifies stated by totals does not validate: %v", err)
				}
				if full.Tokens() != split.Tokens() || full.Requests() != split.Requests() ||
					full.UniformDecode(w) != split.UniformDecode(w) || full.UniformDecode(1) != split.UniformDecode(1) {
					rt.Fatalf("the batch's own counts differ by totals")
				}
				want, got := k.StepTime(full), k.StepTime(split)
				if !reflect.DeepEqual(want, got) {
					rt.Fatalf("priced by totals %+v,\nby requests %+v", got, want)
				}
				if a, b := k.StepFLOPs(full), k.StepFLOPs(split); a != b {
					rt.Fatalf("StepFLOPs by totals %v, by requests %v", b, a)
				}
			})
		})
	}
	if priced < 2 {
		t.Fatalf("only %d speculative scenarios price decodes by totals", priced)
	}
}
