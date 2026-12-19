// Original to blis. EXPERIMENTAL: a Layer 4 stand-in for tests of the layers above it.

// Package dispatchtest is a dispatch.Chooser for tests: it chooses kernel Kind and
// configuration 0 for every problem of kind Kind on a row whose library it knows, and refuses
// any other. It sits under dispatch/ because only Layer 4 constructs a KernelChoice.
package dispatchtest

import (
	"fmt"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/dispatch"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/facts"
)

// Chooser knows the libraries Libraries names.
type Chooser struct {
	Libraries map[string]bool
}

// Choose implements dispatch.Chooser.
func (c Chooser) Choose(impl plan.KernelImpl, p dispatch.ProblemDesc, _ dispatch.Ctx) (dispatch.KernelChoice, error) {
	if !c.Libraries[impl.Library] {
		return dispatch.KernelChoice{}, fmt.Errorf("no rule for library %q", impl.Library)
	}
	return dispatch.NewKernelChoice(facts.Instance{Kernel: facts.KernelID(p.Kind), Split: 1}), nil
}
