package moe_test

import (
	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan/shapeflag"
	"testing"

	"github.com/inference-sim/inference-sim/substrate/kernel/layered/layeredtest"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/layeredtest/r3"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif"
)

// oaiPrice is the device time, in microseconds, of gpt-oss-120b's experts on matmul_ogs for tokens at tp.
func oaiPrice(t *testing.T, tokens float64, tp int) float64 { return oaiLibraryPrice(t, tokens, tp, 0) }

// oaiLibraryPrice is oaiPrice on a triton_kernels version: 0 the pin's v3.5.1, experts.OAILibrary36 v3.6.0.
func oaiLibraryPrice(t *testing.T, tokens float64, tp, library int) float64 {
	c := layeredtest.Chip(t)
	me := &motif.Env{Chip: c, SMs: c.SMCount}
	l := entry(rowOAI, tp)
	l.Shape.Heads = library
	o, probs := lower(t, l, nil, [2]float64{tokens, 1})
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

// GIVEN the same experts WHEN the engine's release built triton_kernels v3.6.0 THEN each layer costs about 20 us more at
// small batches (two launches) and about 11% more at large ones.
func TestTritonExpertsOfVersion36CostMore(t *testing.T) {
	small := oaiLibraryPrice(t, 1, 1, shapeflag.OAILibrary36) - oaiPrice(t, 1, 1)
	large := oaiLibraryPrice(t, 65536, 1, shapeflag.OAILibrary36) / oaiPrice(t, 65536, 1)
	if small < 20 || small > 32 || large < 1.08 || large > 1.14 {
		t.Errorf("v3.6.0 over v3.5.1: %.1f us at one token, want 20 to 32; ratio %.3f at 65536, want 1.08 to 1.14", small, large)
	}
}
