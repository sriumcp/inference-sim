package forward

import (
	"testing"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/op"
)

// launchSeen is a test role recording how the steps it is lowered for are launched, one problem each.
var launchSeen []plan.Launch

func init() {
	RegisterRole("test_launch", Role{Counts: func(_ *Lowerer, _ *plan.LoweredLayer, c *op.Counts, dst []op.Problem) ([]op.Problem, error) {
		launchSeen = append(launchSeen, c.Launch)
		return append(dst, op.Problem{}), nil
	}})
}

// GIVEN a chain of 3 and drafter entries for the first pass, for the later ones and for every one
// WHEN the drafter's passes are lowered
// THEN each entry launches in its own passes alone, so the two that differ make one between them in each; and an entry
// cannot be of both.
func TestADraftersEntryRunsInThePassesItStates(t *testing.T) {
	o := draftLowerer(t, chain3)
	k := o.Plan.Forward[0].KernelImpl
	launched := func(when plan.StepWhen, pass int) int {
		ps, err := o.Counts(&plan.LoweredLayer{Role: "test_launch", KernelImpl: k, When: when},
			&op.Counts{Tokens: 8, Padded: 8, Requests: 2, DraftRequests: 2, Pass: pass, Launch: plan.LaunchGraph}, nil)
		if err != nil {
			t.Fatal(err)
		}
		return len(ps)
	}
	for pass := 1; pass <= 3; pass++ {
		first, later, every := launched(plan.StepWhen{FirstPass: true}, pass), launched(plan.StepWhen{LaterPasses: true}, pass), launched(plan.StepWhen{}, pass)
		if every != 1 || first+later != 1 || (first == 1) != (pass == 1) {
			t.Errorf("pass %d: the first pass's entry launches %d, the later ones' %d, every one's %d", pass, first, later, every)
		}
	}
	if (plan.StepWhen{FirstPass: true, LaterPasses: true}).Valid() {
		t.Error("an entry of the first pass and of the later ones alone was accepted")
	}
}

// GIVEN a drafter whose later passes replay a graph of their own up to 32 requests
// WHEN the target's step is eager or in pieces
// THEN its passes after the first replay that graph while the drafting requests fit it, and its first pass and the target do
// as the step does; without that graph every pass does.
func TestALaterDraftPassReplaysItsOwnGraph(t *testing.T) {
	for _, captured := range []bool{true, false} {
		drafts := chain3
		drafts.LaterPassesCaptured = captured
		o := draftLowerer(t, drafts)
		o.Plan.Graphs.Ceiling, o.Plan.Graphs.DrafterCeiling = 16, 32 // the drafter's graphs hold more requests than the target's hold tokens
		l := &plan.LoweredLayer{Role: "test_launch", KernelImpl: o.Plan.Forward[0].KernelImpl}
		for _, step := range []plan.Launch{plan.LaunchEager, plan.LaunchPiecewise, plan.LaunchGraph} {
			for _, n := range []int{1, 32, 33} {
				for pass := 0; pass <= 3; pass++ {
					launchSeen = nil
					c := &op.Counts{Tokens: 2000, Padded: 2000, Requests: n, DraftRequests: n, Pass: pass, Launch: step}
					if _, err := o.Counts(l, c, nil); err != nil {
						t.Fatal(err)
					}
					want := step
					if captured && pass > 1 && n <= 32 {
						want = plan.LaunchGraph
					}
					if len(launchSeen) != 1 || launchSeen[0] != want {
						t.Errorf("captured %v, a %s step of %d requests, pass %d: launched %v, want %s", captured, step, n, pass, launchSeen, want)
					}
				}
			}
		}
	}
}
