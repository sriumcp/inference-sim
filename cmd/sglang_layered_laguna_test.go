// EXPERIMENTAL (DESIGN_R4 §2): the SGLang layered core over Laguna's NVFP4 checkpoints.

package cmd

import (
	"testing"

	"github.com/inference-sim/inference-sim/substrate/contracts/kernel"
)

var sglLayeredLaguna = []string{"laguna-xs-2.1-nvfp4-b200-tp1-sglang.yaml", "laguna-s-2.1-nvfp4-b200-tp1-sglang.yaml"}

// GIVEN the two checkpoints on one B200 as SGLang's nightly benchmark serves them
// WHEN decode batches grow and contexts lengthen, and prefill chunks grow
// THEN every step obeys the laws a step obeys on Nemotron, and the larger model's step costs more than the smaller one's.
func TestSGLangLayeredLagunaStepLaws(t *testing.T) {
	var k []kernel.Kernel
	for _, name := range sglLayeredLaguna {
		t.Run(name, func(t *testing.T) { nemotronStepLaws(t, name) })
		_, _, l := sglangLayeredOf(t, name)
		k = append(k, l)
	}
	for _, b := range []kernel.Batch{decodeBatch(1, 8192), decodeBatch(16, 8192), prefillBatch(8192)} {
		if xs, s := k[0].StepTime(b).Overlap, k[1].StepTime(b).Overlap; s <= xs {
			t.Errorf("%d requests: Laguna-S takes %v, Laguna-XS %v", len(b.Reqs), s, xs)
		}
	}
}

// GIVEN a decode past the 512 tokens of Laguna's sliding window
// WHEN its context doubles
// THEN the step grows by less than a quarter: three layers in four read the window alone.
func TestSGLangLayeredLagunaWindowHoldsTheContext(t *testing.T) {
	_, _, l := sglangLayeredOf(t, sglLayeredLaguna[0])
	at := func(ctx int) float64 { return float64(l.StepTime(decodeBatch(16, ctx)).NoOverlap) }
	if grown, short := at(16384)-at(8192), at(8192); grown <= 0 || grown > short/4 {
		t.Errorf("8192 more tokens of context add %v to a step of %v", grown, short)
	}
}
