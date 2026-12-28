package moe_test

import (
	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan/shapeflag"
	"testing"

	"github.com/inference-sim/inference-sim/substrate/kernel/layered/layeredtest"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/layeredtest/r3"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif"
	mm "github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/moe"
)

// oaiPrice is the device time, in microseconds, of gpt-oss-120b's experts on matmul_ogs for tokens at tp.
func oaiPrice(t *testing.T, tokens float64, tp int) float64 { return oaiLibraryPrice(t, tokens, tp, 0) }

// oaiLibraryPrice is oaiPrice on a triton_kernels version: 0 the pin's, else shapeflag's OAI bits.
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

// GIVEN the same experts WHEN the engine's release makes the routing data a second time (vLLM v0.20 and v0.21) THEN a layer
// costs more at every size, by several launches at one token and by a small share of a large batch.
func TestASecondRoutingCostsAFewLaunches(t *testing.T) {
	small := oaiLibraryPrice(t, 1, 1, shapeflag.OAIRebuild) - oaiPrice(t, 1, 1)
	large := oaiLibraryPrice(t, 65536, 1, shapeflag.OAIRebuild) / oaiPrice(t, 65536, 1)
	if small < 15 || small > 45 || large <= 1 || large > 1.1 {
		t.Errorf("a second routing adds %.1f us at one token and a factor of %.3f at 65536 tokens; want 15 to 45, and 1 to 1.1", small, large)
	}
}

// GIVEN the same experts, each with as many rows as the next, WHEN the engine's triton_kernels is v3.6.0 (vLLM v0.18 to
// v0.21) THEN a layer costs a few launches more, and where an expert has 16 to 32 rows, whose blocks are twice as tall
// there and so half empty, clearly more than those launches.
func TestTritonKernels36CostsMoreWhereItsBlocksAreTaller(t *testing.T) {
	was := mm.BalancedRouting
	mm.BalancedRouting = true
	t.Cleanup(func() { mm.BalancedRouting = was })
	more := func(tokens float64) float64 {
		return oaiLibraryPrice(t, tokens, 1, shapeflag.OAIKernels36) - oaiPrice(t, tokens, 1)
	}
	launches := more(1)
	if launches < 4 || launches > 20 {
		t.Errorf("v3.6.0 adds %.1f us at one token, want a few launches", launches)
	}
	for _, tokens := range []float64{512, 1024} {
		if got := more(tokens); got < 3*launches {
			t.Errorf("%v tokens: v3.6.0 adds %.1f us, want over three times the %.1f us of its launches", tokens, got, launches)
		}
	}
	if got, tall := more(4096), more(1024); got > tall/2 {
		t.Errorf("4096 tokens: both versions take the same blocks, yet v3.6.0 adds %.1f us (%.1f at 1024)", got, tall)
	}
}
