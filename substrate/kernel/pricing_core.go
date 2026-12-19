package latencykernel

import (
	"time"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/contracts/kernel"
	"github.com/inference-sim/inference-sim/substrate/contracts/spec/deployment"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered"
)

// checkPricingCore honours the deployment's pricing block (DESIGN_R4 D4). The standard core, the
// default, is k itself and nothing changes. The layered core (substrate/kernel/layered) is built
// over k's inputs; until workstream W4 supplies its Layers 2-5, building it refuses, naming the
// first missing layer, and the run stops: there is no fallback.
//
// W4's hook: build the layers, then return NewLayered(k, core) as the pool's kernel.Kernel (both
// engines construct their kernel through NewGrouped).
func checkPricingCore(in Inputs, k *Kernel) error {
	if in.Deployment == nil || in.Deployment.PricingCore() != deployment.PricingLayered {
		return nil
	}
	var p *plan.PoolPlan
	if in.Lowered != nil {
		p = &in.Lowered.Plan
		if len(p.Forward) > 0 {
			// The engine lowered a forward and assembles the core's Layers 2-5 itself, then prices
			// the pool through NewLayered (engines/vllm/core/kernelmodel/layered.go).
			return nil
		}
	}
	_, err := layered.New(layered.Inputs{Plan: p, Chip: in.Chip, Fabric: in.Fabric, Theta: in.Layered})
	return err
}

// Layered is a pool's kernel under the layered pricing core: today's core, embedded, so every
// method the engines call or type-assert (the Kernel contract and the optional interfaces:
// WindowRings, stageMemorist, admissionReserver, preSnapshotReporter, captureSizer, graphResolver,
// verifiedDrafter, flopper, evidencer, RecordSelected, kernel.DecodeTotaler) is today's, verbatim
// (DESIGN_R4 §5), except step time, which is the layered core's. TestLayeredForwardsWhatEnginesAssert
// enumerates what the engines assert and holds this type to it.
//
// The two cores sum steady decoders over different bounds, so DecodeBounds declares today's
// followed by the layered core's, and each core reads its own part of a batch's
// Decodes.Bounded. A pool prices decoders from totals only where both cores can.
type Layered struct {
	*Kernel
	core   *layered.Core
	split  int // len(today's bounds): Decodes.Bounded[:split] is today's, [split:] the layered core's
	bounds []kernel.DecodeBound
	ok     bool
}

// NewLayered is today's core k with its step time priced by core.
func NewLayered(k *Kernel, core *layered.Core) *Layered {
	tb, tok := k.DecodeBounds()
	lb, lok := core.DecodeBounds()
	l := &Layered{Kernel: k, core: core, split: len(tb), ok: tok && lok}
	l.bounds = append(append(l.bounds, tb...), lb...)
	return l
}

// Clone is a kernel sharing l's cores and memo tables, with the layered core's own scratch.
func (l *Layered) Clone() *Layered {
	c := *l
	c.core = l.core.Clone()
	return &c
}

// DecodeBounds is today's bounds, then the layered core's, and whether both price from totals.
func (l *Layered) DecodeBounds() ([]kernel.DecodeBound, bool) {
	return append([]kernel.DecodeBound(nil), l.bounds...), l.ok
}

// own is b with its bounded sums cut to today's (own(b, true)) or the layered core's.
func (l *Layered) own(b kernel.Batch, today bool) kernel.Batch {
	if bd := b.Decodes.Bounded; len(bd) >= l.split {
		if today {
			b.Decodes.Bounded = bd[:l.split]
		} else {
			b.Decodes.Bounded = bd[l.split:]
		}
	}
	return b
}

// StepTime is the layered core's (DESIGN_R4 §5).
func (l *Layered) StepTime(b kernel.Batch) kernel.StepEstimate {
	return l.core.StepTime(l.own(b, false))
}

// StepTimeInto is the layered core's, writing the per-resource breakdown into per as today's
// StepTimeInto does.
func (l *Layered) StepTimeInto(b kernel.Batch, per map[kernel.Resource]time.Duration) kernel.StepEstimate {
	e := kernel.StepEstimate{PerResource: per}
	l.core.StepEstimateInto(l.own(b, false), &e)
	return e
}

// StepFLOPs is today's, over today's bounded sums.
func (l *Layered) StepFLOPs(b kernel.Batch) float64 { return l.Kernel.StepFLOPs(l.own(b, true)) }

// VerifiedDrafts is today's, over today's bounded sums.
func (l *Layered) VerifiedDrafts(b kernel.Batch) []int {
	return l.Kernel.VerifiedDrafts(l.own(b, true))
}

// Provenance is today's coefficients and the θ entries the layered core prices with, in a new
// slice (today's is shared by every clone and must not be appended to).
func (l *Layered) Provenance() []kernel.CoefficientOrigin {
	base, th := l.Kernel.Provenance(), l.core.Origins()
	out := make([]kernel.CoefficientOrigin, 0, len(base)+len(th))
	return append(append(out, base...), th...)
}

var _ kernel.Kernel = (*Layered)(nil)
