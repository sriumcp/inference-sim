// Original to blis. EXPERIMENTAL (substrate/registry/experiments/invariance/DESIGN_R4.md §1, §2,
// §5, D4).

// Package layered is the layered step-pricing core: a second implementation of the
// kernel.Kernel contract's step pricing, selected by a deployment's pricing block
// (deployment.PricingLayered, D4) and otherwise never constructed. Today's core
// (substrate/kernel) and its coefficients are untouched (R10).
//
// It consumes what today's core consumes: the engine's lowering (plan.PoolPlan, Layer 6), the
// batch (kernel.Batch, with its steady decoders as exact totals and bounds) and the catalog's
// chip (hardware.Chip). It emits the full kernel.StepEstimate. For each of the plan's layers,
//
//	L5 op.Lowerer        the layer and the step's shape -> problems, each on a stream
//	L4 dispatch.Chooser  the plan's kernel row, a problem, the context -> a kernel instance
//	L2 facts.Source      the row's source hash, arch, toolchain, instance -> compiled facts
//	L3 motif.Coster      instance, shape, facts, chip -> work vector; motif.Pricer: work, θ -> s
//	L1 theta             θ, from the registry's coefficients/layered namespace
//
// and the composer (compose) sums the stages of the maxima over each layer's streams. The
// methods that are not step time (memory, tiers, P/D transfer, host overheads, provenance and
// the resolution) are today's core's, called unchanged (DESIGN_R4 §5).
//
// A missing layer is refused at construction, naming it; there is no fallback to today's core.
// Pricing reads only the batch's totals and its listed requests: steady decoders cost time
// independent of their number and their context lengths, which macro-stepping relies on
// (BenchmarkSteadyDecode).
package layered

import (
	"fmt"
	"time"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/contracts/kernel"
	"github.com/inference-sim/inference-sim/substrate/contracts/spec/coefficient"
	"github.com/inference-sim/inference-sim/substrate/contracts/spec/deployment"
	"github.com/inference-sim/inference-sim/substrate/contracts/spec/hardware"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/compose"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/dispatch"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/facts"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/memo"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/op"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/theta"
)

// Layers are the implementations of Layers 2-5 for one deployment. Workstream W4 supplies them
// (shared libraries under this package's dispatch subpackages, an engine's own kernels under
// engines/<e>/kernels).
type Layers struct {
	Facts    facts.Source     // L2
	Costs    motif.Coster     // L3
	Prices   motif.Pricer     // L3
	Dispatch dispatch.Chooser // L4
	Ops      op.Lowerer       // L5
}

// Inputs are what the layered core is built from.
type Inputs struct {
	// Base is today's core for the same pool: the source of every method that is not step time.
	Base kernel.Kernel
	// Plan is the engine's lowering of the pool (Layer 6).
	Plan *plan.PoolPlan
	// Chip and Fabric are the catalog's; Fabric is nil on one node (Layer 1).
	Chip   *hardware.Chip
	Fabric *hardware.Fabric
	// Theta are the coefficient sets of the registry's layered namespace (theta.Load).
	Theta []*coefficient.Set
	// Graph and Options are the dispatch context the plan resolved (Layer 4's Ctx).
	Graph   dispatch.GraphMode
	Options uint64
	Layers  Layers
}

// MissingLayerError is the refusal of a deployment that selects the layered core without a
// layer it needs.
type MissingLayerError struct {
	Layer int    // 1-6
	What  string // the interface or input
}

func (e *MissingLayerError) Error() string {
	return fmt.Sprintf("the layered pricing core (pricing: {core: %s}) has no layer %d (%s) for this deployment; "+
		"it does not fall back to the standard core", deployment.PricingLayered, e.Layer, e.What)
}

// New builds the layered core, refusing the first missing input from the lowest layer the
// pricing path needs upward (Layers 6, then 2-5, then θ).
func New(in Inputs) (*Core, error) {
	switch {
	case in.Base == nil:
		return nil, fmt.Errorf("the layered pricing core needs the standard core for the methods that are not step time (DESIGN_R4 §5)")
	case in.Plan == nil:
		return nil, &MissingLayerError{6, "the engine's lowering, plan.PoolPlan"}
	case in.Chip == nil:
		return nil, &MissingLayerError{1, "the catalog chip"}
	case in.Layers.Facts == nil:
		return nil, &MissingLayerError{2, "compiled facts, facts.Source"}
	case in.Layers.Costs == nil:
		return nil, &MissingLayerError{3, "kernel cost, motif.Coster"}
	case in.Layers.Prices == nil:
		return nil, &MissingLayerError{3, "kernel price, motif.Pricer"}
	case in.Layers.Dispatch == nil:
		return nil, &MissingLayerError{4, "within-backend dispatch, dispatch.Chooser"}
	case in.Layers.Ops == nil:
		return nil, &MissingLayerError{5, "operators, op.Lowerer"}
	}
	th, err := theta.Resolve(in.Theta, theta.Target{Chip: in.Chip, Fabric: in.Fabric})
	if err != nil {
		return nil, err
	}
	return &Core{shared: &shared{in: in, theta: th, ctx: dispatch.Ctx{Arch: in.Chip.ComputeCapability, Graph: in.Graph, Options: in.Options}}}, nil
}

// shared is what every clone of a core reads and none writes.
type shared struct {
	in    Inputs
	theta *theta.Theta
	ctx   dispatch.Ctx
}

// Core is the layered core for one pool. It implements kernel.Kernel. It owns scratch and
// memos, so one pricer uses it at a time; Clone gives another that shares the immutable parts.
type Core struct {
	*shared
	prog     compose.Program
	comp     compose.Composer
	problems []op.Problem
	choices  memo.Cache[choiceKey, dispatch.KernelChoice]
	facts    memo.Cache[facts.Key, facts.KernelFacts]
	priced   memo.Cache[pricedKey, motif.Priced]
}

type choiceKey struct {
	layer int
	desc  dispatch.ProblemDesc
}

type pricedKey struct {
	layer int
	desc  dispatch.ProblemDesc
}

var _ kernel.Kernel = (*Core)(nil)

// Clone is a core sharing c's plan, θ and layers, with its own scratch and memos.
func (c *Core) Clone() *Core { return &Core{shared: c.shared} }

// hostLane is the composer lane of host shares: it overlaps the device streams of its layer.
const hostLane = compose.MaxLanes - 1

// StepTime prices one forward pass over b (DESIGN_R4 §2): for each of the plan's layers, in
// order, its problems are dispatched, costed and priced, and placed on their streams; a change
// of pipeline stage closes a stage. A layer that cannot answer is a defect of the layers the
// construction accepted, so it panics naming the layer.
func (c *Core) StepTime(b kernel.Batch) kernel.StepEstimate {
	shape := op.ShapeOf(b)
	c.prog.Reset()
	stage := 0
	for i := range c.in.Plan.Layers {
		l := &c.in.Plan.Layers[i]
		if l.Stage != stage {
			c.prog.EndStage()
			stage = l.Stage
		}
		var err error
		c.problems, err = c.in.Layers.Ops.Lower(l, &shape, c.problems[:0])
		if err != nil {
			panic(fmt.Errorf("layer 5 (operators): plan layer %d (%s): %w", l.Layer, l.Primitive, err))
		}
		for _, p := range c.problems {
			pr := c.price(i, l, p)
			if p.Stream >= hostLane {
				panic(fmt.Errorf("layer 5 (operators): plan layer %d puts a problem on stream %d; streams 0-%d are the device's", l.Layer, p.Stream, hostLane-1))
			}
			c.prog.Add(compose.Term{Lane: p.Stream, Resource: pr.Resource, Class: pr.Class, Price: pr.Device})
			if pr.Host > 0 {
				c.prog.Add(compose.Term{Lane: hostLane, Resource: kernel.ResourceHost, Class: kernel.ClassUncoveredHost, Price: pr.Host})
			}
		}
		c.prog.EndSegment()
	}
	return c.comp.Estimate(&c.prog, c.theta.Trust())
}

// price is one problem's price: dispatched, its facts found, costed and priced. A token-count
// problem's price is memoized by its descriptor; any other (attention, which depends on the
// context totals) is priced afresh.
func (c *Core) price(layer int, l *plan.LoweredLayer, p op.Problem) motif.Priced {
	compute := func(pricedKey) (motif.Priced, error) {
		choose := func(choiceKey) (dispatch.KernelChoice, error) {
			return c.in.Layers.Dispatch.Choose(l.KernelImpl, p.Desc, c.ctx)
		}
		var ch dispatch.KernelChoice
		var err error
		if p.TokenCount { // a bounded key set: one per padded count
			ch, err = c.choices.Get(choiceKey{layer, p.Desc}, choose)
		} else { // keyed by context totals, unbounded: never remembered (DESIGN_R4 §3)
			ch, err = choose(choiceKey{})
		}
		if err != nil {
			return motif.Priced{}, fmt.Errorf("layer 4 (dispatch): %w", err)
		}
		key := ch.FactsKey(l.KernelImpl, c.ctx.Arch)
		f, err := c.facts.Get(key, c.in.Layers.Facts.Facts)
		if err != nil {
			return motif.Priced{}, err
		}
		w, err := c.in.Layers.Costs.Cost(ch.Instance(), p.Desc.Shape, f, c.in.Chip)
		if err != nil {
			return motif.Priced{}, fmt.Errorf("layer 3 (cost): %w", err)
		}
		return c.in.Layers.Prices.Price(w, c.in.Chip, c.theta), nil
	}
	var pr motif.Priced
	var err error
	if p.TokenCount {
		pr, err = c.priced.Get(pricedKey{layer, p.Desc}, compute)
	} else {
		pr, err = compute(pricedKey{})
	}
	if err != nil {
		panic(fmt.Errorf("plan layer %d (%s): %w", l.Layer, l.Primitive, err))
	}
	return pr
}

// Provenance is today's core's coefficients and the θ entries the layered core prices with.
func (c *Core) Provenance() []kernel.CoefficientOrigin {
	return append(c.in.Base.Provenance(), c.theta.Origins()...)
}

// The methods below are today's core's, unchanged (DESIGN_R4 §5).

func (c *Core) FixedBytes() kernel.MemoryBreakdown { return c.in.Base.FixedBytes() }
func (c *Core) SequenceFixedBytes() int64          { return c.in.Base.SequenceFixedBytes() }
func (c *Core) SequenceVariableBytes(tokens int) int64 {
	return c.in.Base.SequenceVariableBytes(tokens)
}
func (c *Core) Resolved() kernel.Resolution        { return c.in.Base.Resolved() }
func (c *Core) Deployment() deployment.Pool        { return c.in.Base.Deployment() }
func (c *Core) OutputTokenOverhead() time.Duration { return c.in.Base.OutputTokenOverhead() }
func (c *Core) CompletionOverhead() time.Duration  { return c.in.Base.CompletionOverhead() }
func (c *Core) AdmissionOverhead(prompt int) time.Duration {
	return c.in.Base.AdmissionOverhead(prompt)
}
func (c *Core) AdmissionDemand(prompt int) kernel.HostDemand {
	return c.in.Base.AdmissionDemand(prompt)
}
func (c *Core) TierTime(tier string, dir kernel.Direction, bytes int64, queueDepth int) time.Duration {
	return c.in.Base.TierTime(tier, dir, bytes, queueDepth)
}
func (c *Core) TierTimeBuffered(tier string, dir kernel.Direction, bytes int64, queueDepth int) time.Duration {
	return c.in.Base.TierTimeBuffered(tier, dir, bytes, queueDepth)
}
func (c *Core) PDTransferTime(tokens int, from, to kernel.Placement) time.Duration {
	return c.in.Base.PDTransferTime(tokens, from, to)
}
func (c *Core) PDTransferDemand(tokens int, from, to kernel.Placement) kernel.TransferDemand {
	return c.in.Base.PDTransferDemand(tokens, from, to)
}
