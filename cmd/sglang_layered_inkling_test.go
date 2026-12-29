// EXPERIMENTAL (DESIGN_R4 §2): the SGLang layered core over Inkling's NVFP4 checkpoint.

package cmd

import "testing"

const sglLayeredInkling = "inkling-nvfp4-b200-tp8-sglang.yaml"

// GIVEN the checkpoint on eight B200 as SGLang's nightly benchmark serves it
// WHEN decode batches grow and contexts lengthen, and prefill chunks grow
// THEN every step obeys the laws a step obeys on Nemotron.
func TestSGLangLayeredInklingStepLaws(t *testing.T) { nemotronStepLaws(t, sglLayeredInkling) }

// GIVEN a decode past the 512 tokens of Inkling's sliding window
// WHEN its context doubles
// THEN the step grows by less than a tenth: one layer in six reads the whole context.
func TestSGLangLayeredInklingWindowHoldsTheContext(t *testing.T) {
	_, _, l := sglangLayeredOf(t, sglLayeredInkling)
	at := func(ctx int) float64 { return float64(l.StepTime(decodeBatch(16, ctx)).NoOverlap) }
	if grown, short := at(16384)-at(8192), at(8192); grown <= 0 || grown > short/10 {
		t.Errorf("8192 more tokens of context add %v to a step of %v", grown, short)
	}
}

// GIVEN prompts on either side of 3072 tokens, from which one kernel sums and convolves
// WHEN one token more is prefilled
// THEN the step takes about as long: the fused kernel replaces launches and leaves the work.
func TestSGLangLayeredInklingBandsMeet(t *testing.T) {
	_, _, l := sglangLayeredOf(t, sglLayeredInkling)
	below, above := float64(l.StepTime(prefillBatch(3071)).NoOverlap), float64(l.StepTime(prefillBatch(3072)).NoOverlap)
	if above >= below || above < 0.8*below {
		t.Errorf("3071 tokens take %v, 3072 %v", below, above)
	}
}
