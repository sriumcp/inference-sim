// Original to blis. EXPERIMENTAL: Layer 4 stand-ins for tests of the layers above it.

// Package dispatchtest holds dispatch.Choosers for tests. It sits under dispatch/ because only
// Layer 4 constructs a KernelChoice.
package dispatchtest

import (
	"fmt"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/dispatch"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/facts"
)

// Chooser knows the libraries Libraries names. For a problem on such a row it ports an open rule:
// kernel Kind; Algo bit 0 set when the step's launch is captured in a graph; and, for attention,
// a split that the step's SMs and launch decide (an eager launch splits the KV over idle SMs, a
// captured one runs its fixed grid unsplit). Any other row it refuses.
type Chooser struct {
	Libraries map[string]bool
}

// Choose implements dispatch.Chooser.
func (c Chooser) Choose(q *dispatch.Query, env dispatch.Env) (dispatch.KernelChoice, error) {
	if !c.Libraries[q.Row.Library] {
		return dispatch.KernelChoice{}, fmt.Errorf("no rule for library %q", q.Row.Library)
	}
	inst := facts.Instance{Kernel: facts.KernelID(q.Desc.Kind), Split: 1}
	if q.Ctx.Launch != plan.LaunchEager {
		inst.Algo = 1
	}
	if q.Desc.Kind == dispatch.ProblemAttention && q.Ctx.Launch == plan.LaunchEager && q.Desc.Shape.M > 0 {
		inst.Split = uint16(max(1, int64(q.Ctx.SMs)/q.Desc.Shape.M))
	}
	if _, err := env.Facts(inst); err != nil {
		return dispatch.KernelChoice{}, err
	}
	return dispatch.NewKernelChoice(inst), nil
}

// Tuned is a closed library's rule (DESIGN_R4 §2.4): the argmin over Candidates at θ.
type Tuned struct {
	Candidates []facts.Instance
}

// Choose implements dispatch.Chooser.
func (t Tuned) Choose(_ *dispatch.Query, env dispatch.Env) (dispatch.KernelChoice, error) {
	return dispatch.Argmin(t.Candidates, env)
}
