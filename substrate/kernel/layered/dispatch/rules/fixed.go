package rules

import (
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/dispatch"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/facts"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/motifs"
)

// Fixed is the rule of a row or problem kind with one kernel and no launch parameters to choose:
// the kernel's motif reads everything it needs from the problem.
func Fixed(k facts.KernelID) Rule {
	return func(*dispatch.Query, dispatch.Env) (dispatch.KernelChoice, error) {
		return dispatch.NewKernelChoice(facts.Instance{Kernel: k}), nil
	}
}

// Streaming is the engine-neutral rule set of the kernels that only stream: an elementwise problem
// runs the streaming motif, a copy the host-to-device copy, and a problem with no kind the host's
// actions outside any launch.
var Streaming = Set{ByKind: map[dispatch.ProblemKind]Rule{
	dispatch.ProblemElementwise: Fixed(motifs.KernelStream),
	dispatch.ProblemCopy:        Fixed(motifs.KernelH2D),
	dispatch.ProblemNone:        Fixed(motifs.KernelHost),
}}
