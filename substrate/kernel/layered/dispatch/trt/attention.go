// Original to blis. EXPERIMENTAL (substrate/registry/experiments/invariance/DESIGN_R4.md §2, Layer 4).

package trt

import (
	"fmt"

	"github.com/inference-sim/inference-sim/substrate/kernel/layered/dispatch"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/facts"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/mla"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/motifs"
)

// Attention is the generated kernel (fmhaSm100*) for any attention problem.
func Attention(q *dispatch.Query, _ dispatch.Env) (dispatch.KernelChoice, error) {
	if q.Desc.Kind != dispatch.ProblemAttention {
		return dispatch.KernelChoice{}, fmt.Errorf("layer 4 (trt attention): problem kind %d", q.Desc.Kind)
	}
	k := motifs.KernelTRTAttention
	if f := q.Desc.Shape.Flags; f&mla.FlagMLA != 0 {
		if k = mla.KernelTRTPrefill; f&mla.FlagAbsorbed != 0 {
			k = mla.KernelTRTDecode
		}
	}
	return dispatch.NewKernelChoice(facts.Instance{Kernel: k}), nil
}
