package latencykernel

import (
	"math"
	"testing"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/contracts/kernel"
	"github.com/inference-sim/inference-sim/substrate/load"
)

// Under asynchronous scheduling a step that dispatches ops from the host (piecewise replay with
// eager regions, or a step past the capture ceiling) issues them while the device runs, so it pays
// only the host time its device time does not cover (VAL-12): with cover 1 the step costs the longer
// of host and device, never their sum, and never less than either. A step that replays one FULL
// graph keeps its price, and so does any step of an engine that schedules synchronously.
func TestAsyncSchedulingHidesHostDispatchUnderDeviceTime(t *testing.T) {
	d, err := load.Embedded()
	if err != nil {
		t.Fatal(err)
	}
	open := func(async bool) *Kernel {
		k := mustKernel(t, planCase(t, d, "gpt-oss-120b", "b200", 1, "tp: 4, pp: 1, dp: 1", func(l *plan.Lowered) {
			wideCapture(l)
			l.Plan.Graphs.Breakable = true
		}))
		k.asyncScheduling = async
		return k
	}
	sync, async := open(false), open(true)
	if async.hostCoverUncaptured != 1 {
		t.Fatalf("the registry's host_cover_uncaptured did not reach a b200 kernel: %v", async.hostCoverUncaptured)
	}
	host := func(e kernel.StepEstimate) float64 { return e.PerClass[kernel.ClassUncoveredHost].Seconds() }
	for _, tc := range []struct {
		name string
		b    kernel.Batch
	}{
		{"piecewise prefill", kernel.Batch{DecodeThreshold: 1, Reqs: []kernel.ReqShape{{Scheduled: 256, PromptLen: 256}}}},
		{"eager prefill past the ceiling", kernel.Batch{DecodeThreshold: 1, Reqs: []kernel.ReqShape{{Scheduled: 4096, PromptLen: 4096}}}},
	} {
		s, a := sync.StepTime(tc.b), async.StepTime(tc.b)
		sh, sd := host(s), s.NoOverlap.Seconds()-host(s)
		longer := math.Max(sh, sd)
		if got := a.NoOverlap.Seconds(); got > s.NoOverlap.Seconds() || got < longer*0.999 || got > longer*1.001 {
			t.Errorf("%s: async step %.3f ms; want the longer of host %.3f ms and device %.3f ms (sync %.3f ms)",
				tc.name, got*1e3, sh*1e3, sd*1e3, s.NoOverlap.Seconds()*1e3)
		}
	}
	decode := kernel.Batch{DecodeThreshold: 1, Reqs: []kernel.ReqShape{{Scheduled: 1, Computed: 1024, PromptLen: 1024}}}
	if a, s := async.StepTime(decode).NoOverlap, sync.StepTime(decode).NoOverlap; a != s {
		t.Errorf("a uniform decode step replays one FULL graph and keeps its price: async %v, sync %v", a, s)
	}
}
