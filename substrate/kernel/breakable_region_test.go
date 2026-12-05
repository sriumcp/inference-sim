package latencykernel

import (
	"testing"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/contracts/kernel"
	"github.com/inference-sim/inference-sim/substrate/load"
)

// An architecture the engine states breakable runs each attention layer's indexer and attention as
// an eager region of its piecewise capture, and a region pays Python dispatch the graph does not
// cover. The cost is the registry's host_eager_region, read for the chip's host and the engine's
// code, charged to the steps that replay piecewise (a step that carries a prefill) and not to a
// uniform decode step, which replays a FULL graph.
func TestBreakableCapturePaysItsEagerRegionsOnAStepThatCarriesAPrefill(t *testing.T) {
	d, err := load.Embedded()
	if err != nil {
		t.Fatal(err)
	}
	// Synchronous scheduling, so the regions' dispatch adds to the step whole (no host cover).
	open := func(chip string, breakable bool) *Kernel {
		k := mustKernel(t, planCase(t, d, "gpt-oss-120b", chip, 1, "tp: 4, pp: 1, dp: 1", func(l *plan.Lowered) {
			wideCapture(l)
			l.Plan.Graphs.Breakable = breakable
		}))
		k.asyncScheduling = false
		return k
	}
	prefill := kernel.Batch{DecodeThreshold: 1, Reqs: []kernel.ReqShape{{Scheduled: 256, Computed: 0, PromptLen: 256}}}
	decode := kernel.Batch{DecodeThreshold: 1, Reqs: []kernel.ReqShape{{Scheduled: 1, Computed: 1024, PromptLen: 1024}}}

	plain, breakable := open("b200", false), open("b200", true)
	if breakable.eagerRegion <= 0 || breakable.captureBreaks <= 0 {
		t.Fatalf("a breakable b200 deployment has %d regions at %v each; the registry's entry did not reach it",
			breakable.captureBreaks, breakable.eagerRegion)
	}
	got := breakable.StepTime(prefill).NoOverlap - plain.StepTime(prefill).NoOverlap
	if want := breakable.regionDispatch(breakable.captureBreaks); got < want*9/10 {
		t.Errorf("a prefill step on a breakable capture costs %v more than on a plain one, want about the %d regions' %v",
			got, breakable.captureBreaks, want)
	}
	if a, b := breakable.StepTime(decode).NoOverlap, plain.StepTime(decode).NoOverlap; a != b {
		t.Errorf("a uniform decode step replays a FULL graph and pays no region: breakable %v, plain %v", a, b)
	}
}
