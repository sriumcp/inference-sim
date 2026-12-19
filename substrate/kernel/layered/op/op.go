// Original to blis. EXPERIMENTAL (substrate/registry/experiments/invariance/DESIGN_R4.md §2,
// Layer 5, §3).

// Package op is Layer 5 of the layered step-pricing core: operators. It turns one of the plan's
// lowered layers (plan.LoweredLayer: primitive, shape, kernel row, collective) and the step's
// shape into the problems the layer's kernels run, each on a stream. Shape arithmetic only: no
// time, no θ, no engine vocabulary.
package op

import (
	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/contracts/kernel"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/dispatch"
)

// Shape is the step as the operators see it. Decodes are the batch's exact totals and bounds
// (kernel.DecodeTotals), never a per-request list, so an operator's work is computed from
// totals in time independent of the number of running requests and their context lengths
// (DESIGN_R4 §3; macro-stepping calls the kernel once per event-free window). Prefill holds the
// requests the batch lists one by one (chunks and non-steady decodes).
type Shape struct {
	// Tokens is the batch's token count; Padded the count the launches run at
	// (Batch.PadTokens where the step is padded to a capture size, else Tokens).
	Tokens, Padded int
	// Requests is the batch's request count.
	Requests int
	// Decodes is the batch's steady decoders as totals. Its Bounded slice is shared with the
	// batch and read-only.
	Decodes kernel.DecodeTotals
	// Prefill is the batch's listed requests, shared with the batch and read-only.
	Prefill []kernel.ReqShape
}

// ShapeOf is the step shape of b. It reads b.Decodes as totals and walks only b.Reqs.
func ShapeOf(b kernel.Batch) Shape {
	s := Shape{Tokens: b.Tokens(), Requests: b.Requests(), Decodes: b.Decodes, Prefill: b.Reqs}
	s.Padded = s.Tokens
	if b.PadTokens > s.Padded {
		s.Padded = b.PadTokens
	}
	return s
}

// Problem is one problem a layer runs: its descriptor and the stream it runs on (0 the main
// compute stream; streams overlap within the layer). TokenCount marks a problem whose descriptor
// depends on the step only through counts already in it (padded tokens, requests, a drawn
// statistic), so its price may be memoized by descriptor; an attention problem, whose cost
// depends on the context totals, is not (DESIGN_R4 §3: no attention memo).
type Problem struct {
	Desc       dispatch.ProblemDesc
	Stream     uint8
	TokenCount bool
}

// Lowerer is Layer 5's interface: Lower(the plan's layer, the step shape) -> problems, appended
// to dst in launch order. A primitive it has no rule for is an error naming Layer 5.
type Lowerer interface {
	Lower(layer *plan.LoweredLayer, s *Shape, dst []Problem) ([]Problem, error)
}
