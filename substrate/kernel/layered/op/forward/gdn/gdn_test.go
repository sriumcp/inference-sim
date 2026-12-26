package gdn

import (
	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan/shapeflag"
	"testing"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/contracts/kernel"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/motifs"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/op"
)

// GIVEN a core entry, eager or not, and each step launch
// WHEN the core's launches are tagged
// THEN they run in the step's graph only in a full graph of a non-eager entry: a breakable
// (piecewise) graph breaks at the custom op, and an eager step captures nothing.
func TestTheCoreIsGraphedOnlyInAFullGraph(t *testing.T) {
	for _, eager := range []bool{false, true} {
		for _, launch := range []plan.Launch{plan.LaunchGraph, plan.LaunchPiecewise, plan.LaunchEager} {
			got := graphed(&plan.LoweredLayer{Eager: eager}, launch) == motifs.FlagGraph
			if want := !eager && launch == plan.LaunchGraph; got != want {
				t.Errorf("eager %v launch %v: graphed %v, want %v", eager, launch, got, want)
			}
		}
	}
}

// GIVEN a step of prefill rows and speculative verifies stated by width totals
// WHEN the core's geometry is read from it, and from the same step with each verify listed as a
// prefill row (Width tokens on its computed context)
// THEN the two geometries are equal (op.Shape's contract: verifies price as the listed rows).
func TestVerifiesFoldIntoThePrefillGeometryAsListedRows(t *testing.T) {
	pre := []kernel.ReqShape{{Scheduled: 300, Computed: 100, PromptLen: 400}, {Scheduled: 41, Computed: 0, PromptLen: 41}}
	for _, v := range []struct{ count, width int }{{1, 2}, {3, 4}, {7, 3}} {
		ctx := int64(0)
		listed := append([]kernel.ReqShape(nil), pre...)
		for i := 0; i < v.count; i++ {
			c := 1000 + 37*i
			ctx += int64(c + v.width)
			listed = append(listed, kernel.ReqShape{Scheduled: v.width, Computed: c, PromptLen: c + v.width})
		}
		byTotals := geometryOf(&plan.LoweredLayer{}, &op.Shape{Prefill: pre, Verifies: kernel.DecodeTotals{Count: v.count, Width: v.width, Context: ctx, Longest: 1000 + 37*(v.count-1) + v.width}})
		byRows := geometryOf(&plan.LoweredLayer{}, &op.Shape{Prefill: listed})
		if byTotals != byRows {
			t.Errorf("%d verifies of width %d: by totals %+v, listed %+v", v.count, v.width, byTotals, byRows)
		}
	}
}

// GIVEN a prompt's one-token last chunk beside another request's chunk
// WHEN SGLang's entry (no decode shares a prefill step) and vLLM's read the step
// THEN SGLang's counts two prefills and no decode; vLLM's keeps the row on its decode path.
func TestAOneTokenChunkBesideAPrefillIsAPrefillOnSGLang(t *testing.T) {
	s := &op.Shape{Prefill: []kernel.ReqShape{{Scheduled: 1, Computed: 8192}, {Scheduled: 8191}}}
	if g := geometryOf(&plan.LoweredLayer{Shape: plan.PrimitiveShape{M: shapeflag.PrefillTriton}}, s); g != (geometry{Bp: 2, Pp: 8192, Sqp: 4096}) {
		t.Errorf("SGLang: %+v", g)
	}
	if g := geometryOf(&plan.LoweredLayer{}, s); g.Bd != 1 || g.Bp != 1 {
		t.Errorf("vLLM: %+v", g)
	}
}
