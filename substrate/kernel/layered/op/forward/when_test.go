package forward_test

import (
	"strings"
	"testing"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/contracts/units"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/op"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/op/forward"
)

func linearEntry(when plan.StepWhen, ranks int) plan.LoweredLayer {
	return plan.LoweredLayer{Role: plan.RoleLinear, KernelImpl: gRow, When: when, Ranks: ranks,
		Shape: plan.PrimitiveShape{N: 128, K: 256, Format: units.QuantFormat{PayloadBits: 16}}}
}

// rowsOf is the rows of the entry's GEMM at c, 0 where the step does not run it.
func rowsOf(t *testing.T, l plan.LoweredLayer, c op.Counts) int64 {
	t.Helper()
	p := &plan.PoolPlan{Forward: []plan.LoweredLayer{l}}
	o, err := forward.New(p)
	if err != nil {
		t.Fatal(err)
	}
	ps, err := o.Counts(&p.Forward[0], &c, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(ps) == 0 {
		return 0
	}
	return ps[0].Desc.Shape.M
}

// GIVEN an entry that states the steps it runs in WHEN steps with and without prompt tokens at sizes around its bounds are
// lowered THEN it runs exactly in those steps, and a rule no step satisfies is refused.
func TestAnEntryRunsOnlyInTheStepsItStates(t *testing.T) {
	for _, tc := range []struct {
		when   plan.StepWhen
		prompt bool
		tokens int
		runs   bool
	}{
		{plan.StepWhen{}, true, 100, true}, {plan.StepWhen{}, false, 100, true},
		{plan.StepWhen{Prompt: true}, true, 100, true}, {plan.StepWhen{Prompt: true}, false, 100, false},
		{plan.StepWhen{NoPrompt: true}, true, 100, false}, {plan.StepWhen{NoPrompt: true}, false, 100, true},
		{plan.StepWhen{MaxTokens: 100}, false, 100, true}, {plan.StepWhen{MaxTokens: 100}, false, 101, false},
		{plan.StepWhen{MinTokens: 101}, false, 100, false}, {plan.StepWhen{MinTokens: 101}, false, 101, true},
	} {
		got := rowsOf(t, linearEntry(tc.when, 0), op.Counts{Tokens: tc.tokens, Padded: tc.tokens, Requests: 1, Prompt: tc.prompt, Launch: plan.LaunchEager})
		if want := map[bool]int64{true: int64(tc.tokens)}[tc.runs]; got != want {
			t.Errorf("%+v in a step of %d tokens (prompt %t): %d rows, want %d", tc.when, tc.tokens, tc.prompt, got, want)
		}
	}
	for _, w := range []plan.StepWhen{{Prompt: true, NoPrompt: true}, {MinTokens: 9, MaxTokens: 8}} {
		if _, err := forward.New(&plan.PoolPlan{Forward: []plan.LoweredLayer{linearEntry(w, 0)}}); err == nil || !strings.Contains(err.Error(), "no operator lowers") {
			t.Errorf("%+v: %v, want a refusal", w, err)
		}
	}
}

// GIVEN an entry whose rows are split over the tensor-parallel group WHEN a step runs it THEN it runs this rank's share, rounded
// up, of the rows of the step's capture bucket, and its step bounds still read the whole step.
func TestAnEntrySplitOverRanksPricesItsShareOfThePrompt(t *testing.T) {
	at := func(when plan.StepWhen, ranks, tokens int) int64 {
		return rowsOf(t, linearEntry(when, ranks), op.Counts{Tokens: tokens, Padded: tokens, Requests: 1, Prompt: true, Launch: plan.LaunchEager})
	}
	for _, tc := range [][3]int{{1, 1001, 1001}, {4, 1001, 251}, {8, 1000, 125}} {
		if got := at(plan.StepWhen{}, tc[0], tc[1]); got != int64(tc[2]) {
			t.Errorf("%d tokens over %d ranks: %d rows, want %d", tc[1], tc[0], got, tc[2])
		}
	}
	if got := at(plan.StepWhen{MaxTokens: 500}, 8, 1000); got != 0 {
		t.Errorf("a step above the entry's bound ran %d rows of it", got)
	}
}
