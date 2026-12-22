// The per-step laws of today's (standard) pricing core on its steady decode step, held on every
// catalog model on H200: the same two laws internal/layeredfast holds the layered core to
// (DESIGN_R4 §2.9, rules 4 and 5), as a shrink-only list of the violations that exist today.
// Nothing here changes pricing: the laws are measured through workHook (step.go) and
// testing.AllocsPerRun.

package latencykernel

import (
	"math"
	"sort"
	"sync"
	"testing"
	"time"

	"github.com/inference-sim/inference-sim/substrate/contracts/kernel"
	"github.com/inference-sim/inference-sim/substrate/load"
)

// stdSteps are count steps of n decoders from ctx, a token further each step, as totals.
func stdSteps(bounds []kernel.DecodeBound, n, ctx, count int) []kernel.Batch {
	out := make([]kernel.Batch, count)
	for s := range out {
		var d kernel.DecodeTotals
		for i := range n {
			d.Add(ctx+i+s, bounds)
		}
		out[s] = kernel.Batch{Decodes: d, DecodeThreshold: 1}
	}
	return out
}

// stdListed is the same decoders listed request by request.
func stdListed(n, ctx int) kernel.Batch {
	reqs := make([]kernel.ReqShape, n)
	for i := range reqs {
		reqs[i] = kernel.ReqShape{Scheduled: 1, Computed: ctx + i, PromptLen: 1 + (ctx+i)/2}
	}
	return kernel.Batch{Reqs: reqs, DecodeThreshold: 1}
}

// stdWork is the work of one step: planned layers priced and per-request decode rows read.
type stdWork struct{ layers, rows int }

func stdWorkOf(k *Kernel, b kernel.Batch) stdWork {
	var w stdWork
	workHook = func(kind, n int) {
		switch kind {
		case workLayers:
			w.layers += n
		case workDecodeRows:
			w.rows += n
		}
	}
	defer func() { workHook = nil }()
	k.StepTimeInto(b, map[kernel.Resource]time.Duration{})
	return w
}

// stdAllocs is the allocations of a steady step, the caller's breakdown map supplied, after the
// steps have been priced once (their memos and scratch full).
func stdAllocs(k *Kernel, bs []kernel.Batch) float64 {
	per := map[kernel.Resource]time.Duration{}
	for _, b := range bs {
		k.StepTimeInto(b, per)
	}
	i := 0
	return testing.AllocsPerRun(100, func() { k.StepTimeInto(bs[i%len(bs)], per); i++ })
}

// stdNoTotals is the shrink-only list of catalog models whose standard-core kernel cannot price
// decoders stated as totals (DecodeBounds not ok): their steps list a row per decoder, so the
// work and allocation laws do not apply to them. Both are Llama-4 (chunked local attention).
var stdNoTotals = map[string]bool{
	"llama-4-maverick-17b-128e-instruct":         true,
	"llama-4-scout-17b-16e-instruct-fp8-dynamic": true,
}

// stdAllocCeiling is the shrink-only known violation of the allocation law: a steady decode step
// of today's core allocates this many times on every catalog model, all of it the StepEstimate's
// PerClass map (classTimes makes a fresh map of 8 each step: the header and its bucket). The
// layered core reuses its PerClass scratch and allocates nothing. Not fixed here; lower the
// ceiling when the map is reused (the test fails while it is above the worst model).
const stdAllocCeiling = 2

// stdCases is the first deployment each catalog model builds on H200 in the perturbation's
// layouts (perturbationScenariosFor), keyed by model.
func stdCases(t *testing.T) map[string]*Kernel {
	t.Helper()
	stdOnce.Do(func() { stdKernels = buildStdCases(t) })
	return stdKernels
}

var (
	stdOnce    sync.Once
	stdKernels map[string]*Kernel
)

func buildStdCases(t *testing.T) map[string]*Kernel {
	t.Helper()
	d, err := load.Embedded()
	if err != nil {
		t.Fatal(err)
	}
	offload, sets := perturbationTexts(d)
	out := map[string]*Kernel{}
	for _, m := range d.Models() {
		cases, err := perturbationScenariosFor(t, d, m, "h200", offload, sets)
		if err != nil || len(cases) == 0 {
			continue
		}
		k, err := New(cases[0].in)
		if err != nil {
			continue
		}
		out[m] = k
	}
	if len(out) == 0 {
		t.Fatal("no catalog model builds on h200: the derivation is broken")
	}
	return out
}

// GIVEN every catalog model built on H200 WHEN a steady decode step stated as totals is priced at
// batches of 1 to 1024 decoders and contexts 2 to 130k THEN it prices the same planned layers at
// every batch and reads no per-request row (work flat in batch and context); and a step with the
// decoders listed reads one row each (the law's contrapositive, so the count is not vacuous).
func TestStandardCoreSteadyStepWorkIsFlat(t *testing.T) {
	cases := stdCases(t)
	var names []string
	for m := range cases {
		names = append(names, m)
	}
	sort.Strings(names)
	for _, m := range names {
		k := cases[m]
		bounds, ok := k.DecodeBounds()
		if !ok || stdNoTotals[m] {
			if ok || !stdNoTotals[m] {
				t.Errorf("%s: DecodeBounds ok=%v but stdNoTotals[%s]=%v: the list is exact and only shrinks", m, ok, m, stdNoTotals[m])
			}
			continue
		}
		ref := stdWorkOf(k, stdSteps(bounds, 8, 1000, 1)[0])
		if ref.layers == 0 {
			t.Errorf("%s: a steady step prices no layers; the count is vacuous", m)
		}
		for _, sh := range [][2]int{{1, 2}, {64, 32_000}, {800, 100_000}, {1024, 130_000}} {
			if w := stdWorkOf(k, stdSteps(bounds, sh[0], sh[1], 1)[0]); w != ref {
				t.Errorf("%s: a steady step does %+v at %d x %d decoders against %+v at 8 x 1000", m, w, sh[0], sh[1], ref)
			}
		}
		if ref.rows != 0 {
			t.Errorf("%s: a step with decoders stated as totals reads %d per-request rows", m, ref.rows)
		}
		if w := stdWorkOf(k, stdListed(64, 1000)); w.rows != 64 {
			t.Errorf("%s: a step listing 64 decoders reads %d rows, want 64 (the work is per listed request)", m, w.rows)
		}
	}
}

// GIVEN every catalog model built on H200 WHEN steady decode steps stated as totals are priced,
// contexts fixed and growing a token a step THEN the step allocates at most stdAllocCeiling times
// (today's violation of "allocates nothing", on the known list) and the ceiling is tight: some
// model reaches it, so the list only shrinks.
func TestStandardCoreSteadyStepAllocatesNothing(t *testing.T) {
	cases := stdCases(t)
	var names []string
	for m := range cases {
		names = append(names, m)
	}
	sort.Strings(names)
	reached, over := 0.0, 0
	for _, m := range names {
		k := cases[m]
		bounds, ok := k.DecodeBounds()
		if !ok {
			continue // stdNoTotals, held by the work test
		}
		worst := 0.0
		for _, sh := range [][2]int{{8, 1000}, {800, 100_000}} {
			for _, count := range []int{1, 200} {
				if a := stdAllocs(k, stdSteps(bounds, sh[0], sh[1], count)); a > worst {
					worst = a
				}
			}
		}
		if worst > stdAllocCeiling {
			over++
			t.Errorf("%s: a steady step allocates %v times, above the known ceiling %d", m, worst, stdAllocCeiling)
		}
		reached = math.Max(reached, worst)
	}
	t.Logf("%d models; the most a steady step allocates is %v (known ceiling %d)", len(names), reached, stdAllocCeiling)
	if over == 0 && reached < stdAllocCeiling {
		t.Errorf("no model allocates %d times in a steady step (the most is %v): lower stdAllocCeiling", stdAllocCeiling, reached)
	}
}
