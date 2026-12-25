// EXPERIMENTAL (DESIGN_R4 §2): where SGLang's per-request admission time is spent.

package cmd

import (
	"testing"
	"time"

	sgldispatch "github.com/inference-sim/inference-sim/engines/sglang/kernels/dispatch"
	sglanglower "github.com/inference-sim/inference-sim/engines/sglang/lower"
	"github.com/inference-sim/inference-sim/substrate/contracts/kernel"
	latencykernel "github.com/inference-sim/inference-sim/substrate/kernel"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/motifs"
)

// GIVEN one pool whose scheduler admits requests itself, as SGLang's does, and the same pool with admission beside it
// WHEN a prompt is admitted and stepped to its end
// THEN the time the request waits in the second is the time the step that finishes its prompt takes longer in the first,
// however many prompts it finishes; steps that finish none, chunks and decodes, cost the same in both.
func TestAdmissionOnTheSchedulerMovesIntoTheStepThatFinishesAPrompt(t *testing.T) {
	open := func(onScheduler bool) (kernel.Kernel, time.Duration) {
		in, _ := sglangPoolOf(t, sglLayeredKimi, "layered")
		in.Lowered.Plan.Host.AdmitsOnScheduler = onScheduler
		k, err := latencykernel.NewGrouped(in, latencykernel.GroupWith(in.Rules))
		if err != nil {
			t.Fatal(err)
		}
		l, err := sglangLayeredKernel(in, k, sglangLayers{Rules: sgldispatch.Set, Facts: sgldispatch.Facts{Next: motifs.FactFree{}},
			Aliases: sglanglower.LayeredAliases(), RoleAliases: sglanglower.LayeredRoleAliases()})
		if err != nil {
			t.Fatal(err)
		}
		return l, l.AdmissionDemand(1000).Delay
	}
	held, heldWait := open(true)
	beside, wait := open(false)
	if heldWait != 0 || wait <= 0 {
		t.Fatalf("a request waits %v where the scheduler admits, %v beside it", heldWait, wait)
	}
	longer := func(b kernel.Batch) time.Duration { return held.StepTime(b).Overlap - beside.StepTime(b).Overlap }
	two := prefillBatch(1000)
	two.Reqs = append(two.Reqs, two.Reqs...)
	for _, b := range []kernel.Batch{prefillBatch(1000), two} {
		if d := longer(b); d != wait {
			t.Errorf("a step that finishes %d prompts takes %v longer, want %v", len(b.Reqs), d, wait)
		}
	}
	chunk := kernel.Batch{Reqs: []kernel.ReqShape{{Scheduled: 1000, PromptLen: 5000}}}
	for _, b := range []kernel.Batch{chunk, decodeBatch(8, 1000)} {
		if d := longer(b); d != 0 {
			t.Errorf("a step that finishes no prompt takes %v longer", d)
		}
	}
}
