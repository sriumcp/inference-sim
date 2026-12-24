package moe_test

import (
	"testing"

	"github.com/inference-sim/inference-sim/substrate/kernel/layered/layeredtest"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/layeredtest/r3"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif"
)

// oaiPrice is the device time, in microseconds, of gpt-oss-120b's experts on matmul_ogs for tokens at tp.
func oaiPrice(t *testing.T, tokens float64, tp int) float64 {
	c := layeredtest.Chip(t)
	me := &motif.Env{Chip: c, SMs: c.SMCount}
	o, probs := lower(t, entry(rowOAI, tp), nil, [2]float64{tokens, 1})
	h := r3.NewHarness(t, o.Rows(), chooser(0))
	G, _ := price(h, me, works(t, h, probs, me))
	return G * 1e6
}

// GIVEN gpt-oss-120b's experts on triton_kernels' matmul_ogs on an H200
// WHEN their price is taken over token counts and tensor-parallel widths
// THEN it has the measured kernel's shape: one token fills one wave of SMs per GEMM, so eight tokens cost near three
// times as much; once every expert is active, eight times the tokens cost under half more, until blocks fill; and
// halving a rank's intermediate halves a large batch's time.
func TestTritonExpertsHaveTheMeasuredShape(t *testing.T) {
	within := func(what string, got, lo, hi float64) {
		t.Helper()
		if got < lo || got > hi {
			t.Errorf("%s: ratio %.2f, want %.2f to %.2f", what, got, lo, hi)
		}
	}
	one := oaiPrice(t, 1, 1)
	within("one token, microseconds", one, 50, 75)
	within("8 tokens over 1", oaiPrice(t, 8, 1)/one, 2.5, 3.3)
	within("384 tokens over 48", oaiPrice(t, 384, 1)/oaiPrice(t, 48, 1), 1, 1.5)
	within("8192 tokens over 1024", oaiPrice(t, 8192, 1)/oaiPrice(t, 1024, 1), 2.5, 4)
	within("tp 1 over tp 2 at 8192 tokens", oaiPrice(t, 8192, 1)/oaiPrice(t, 8192, 2), 1.7, 2.1)
}
