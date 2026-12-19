// Original to blis. EXPERIMENTAL: a Layer 4 library for tests of the layers above it.

// Package dispatchtest is a fixed-rule library for tests: it lives under dispatch because only
// Layer 4 constructs a KernelChoice.
package dispatchtest

import (
	"fmt"

	"github.com/inference-sim/inference-sim/substrate/kernel/v2/dispatch"
	"github.com/inference-sim/inference-sim/substrate/kernel/v2/facts"
)

// Library chooses kernel Kernels[p.Kind] with config 1 for every problem of a kind it lists,
// and counts its calls (a memo test reads Calls).
type Library struct {
	ID      facts.Lib
	Kernels map[dispatch.ProblemKind]facts.KernelID
	Calls   int
}

// Lib is the library's ID.
func (l *Library) Lib() facts.Lib { return l.ID }

// Dispatch chooses by kind.
func (l *Library) Dispatch(p dispatch.ProblemDesc, ctx dispatch.DispatchCtx) (dispatch.KernelChoice, error) {
	l.Calls++
	k, ok := l.Kernels[p.Kind]
	if !ok {
		return dispatch.KernelChoice{}, fmt.Errorf("no rule for problem kind %d", p.Kind)
	}
	return dispatch.NewKernelChoice(dispatch.ChoiceSpec{Lib: l.ID, Kernel: k, Config: 1, Split: 1}), nil
}
