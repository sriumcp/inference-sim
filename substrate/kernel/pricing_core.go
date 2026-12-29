package latencykernel

import (
	"math"
	"time"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/contracts/kernel"
	"github.com/inference-sim/inference-sim/substrate/contracts/spec/deployment"
	"github.com/inference-sim/inference-sim/substrate/contracts/spec/model"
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
			// the pool through NewLayered (the vLLM engine's kernel-model adapter, layered.go).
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
	// draftOK is whether both cores price verifies stated by width totals (DraftDecodeBounds).
	draftOK bool
	// perClass and stages are StepTimeInto's scratch, reused every step.
	perClass map[kernel.Class]time.Duration
	stages   []kernel.StageEstimate
	// countsEagerHost is whether the plan's forward states its own eager host work (LoweredLayer.EagerHost).
	countsEagerHost bool
	// issuePrefill and issueDecode are the host's times to issue one uncaptured kernel: θ's (layered.Core.EagerIssue) for
	// an engine that issues its forward on its scheduler thread, else today's. beforePrefill is the host's time before an
	// uncaptured prefill issues its first.
	issuePrefill, issueDecode, beforePrefill time.Duration
}

// AdmissionDemand is the layered core's admission price where its θ has the tokenizer terms
// (layered.Core.Admission): the encode is the Service a render worker holds, the interpreter-held
// passes the Serial part. The per-request Delay is θ's t_admit where it has one and today's
// host_admission_per_request otherwise. Without any of the terms it is today's, verbatim (R10).
func (l *Layered) AdmissionDemand(promptTokens int) kernel.HostDemand {
	d := l.Kernel.AdmissionDemand(promptTokens)
	if enc, ser, ok := l.core.Admission(promptTokens); ok {
		d.Service, d.Serial = enc, ser
	}
	if delay, ok := l.core.AdmissionDelay(); ok && !l.low.Host.AdmitsOnScheduler {
		d.Delay = delay
	}
	return d
}

// admissionStep is the admission time step b holds the scheduler for: the per-request delay, once for a step that finishes
// a prompt, however many it finishes. Zero where admission overlaps the steps (HostPlan.AdmitsOnScheduler).
func (l *Layered) admissionStep(b kernel.Batch) time.Duration {
	if !l.low.Host.AdmitsOnScheduler {
		return 0
	}
	for _, r := range b.Reqs {
		if r.PromptLen > 0 && r.Computed < r.PromptLen && r.Computed+r.Scheduled >= r.PromptLen {
			if delay, ok := l.core.AdmissionDelay(); ok {
				return delay
			}
			return l.admissionPerRequest
		}
	}
	return 0
}

// AdmissionOverhead is AdmissionDemand's total, so the two answers agree under either core.
func (l *Layered) AdmissionOverhead(promptTokens int) time.Duration {
	_, _, priced := l.core.Admission(promptTokens)
	if _, delayed := l.core.AdmissionDelay(); !priced && !delayed {
		return l.Kernel.AdmissionOverhead(promptTokens)
	}
	return l.AdmissionDemand(promptTokens).Total()
}

// NewLayered is today's core k with its step time priced by core.
func NewLayered(k *Kernel, core *layered.Core) *Layered {
	_, tok := k.DecodeBounds()
	// Today's drafting bounds equal its DecodeBounds when it does not draft; when it drafts,
	// DecodeBounds refuses and a caller states width totals against DraftDecodeBounds. Both
	// lists are today's drafting bounds followed by the layered core's, split at one place.
	tb, dok := k.DraftDecodeBounds()
	lb, lok := core.DecodeBounds()
	l := &Layered{Kernel: k, core: core, split: len(tb), ok: tok && lok, draftOK: dok && lok}
	l.bounds = append(append(l.bounds, tb...), lb...)
	for i := range k.low.Forward {
		l.countsEagerHost = l.countsEagerHost || len(k.low.Forward[i].EagerHostTerms()) > 0
	}
	l.issuePrefill, l.issueDecode = k.issueEager, k.issueEagerDecode
	if each, before, ok := core.EagerIssue(k.graph.Modality == model.ModalityMultimodal); ok && k.low.Host.AdmitsOnScheduler {
		l.issuePrefill, l.issueDecode, l.beforePrefill = each, each, before
	}
	if d := k.plan.Draft; d != nil {
		core.IssuesFirstPass(l.issueDecode * time.Duration(d.Kernels))
	}
	return l
}

// DraftDecodeBounds implements kernel.DraftTotaler over both cores: today's drafting bounds, then
// the layered core's, and whether both price width totals. Embedding alone would answer today's
// list only, and the layered core would read a misaligned part of Decodes.Bounded.
func (l *Layered) DraftDecodeBounds() ([]kernel.DecodeBound, bool) {
	return append([]kernel.DecodeBound(nil), l.bounds...), l.draftOK
}

// Clone is a kernel sharing l's cores and memo tables, with the layered core's own scratch.
func (l *Layered) Clone() *Layered {
	c := *l
	c.core = l.core.Clone()
	c.perClass, c.stages = nil, nil // a clone prices into its own scratch
	return &c
}

// Work is the layered core's work counters (layered.Work).
func (l *Layered) Work() layered.Work { return l.core.Work() }

// DecodeBounds is today's bounds, then the layered core's, and whether both price from totals.
func (l *Layered) DecodeBounds() ([]kernel.DecodeBound, bool) {
	return append([]kernel.DecodeBound(nil), l.bounds...), l.ok
}

// own is b with its bounded sums cut to today's (own(b, true)) or the layered core's.
func (l *Layered) own(b kernel.Batch, today bool) kernel.Batch {
	cut := func(xs []int64) []int64 {
		if len(xs) < l.split {
			return xs
		}
		if today {
			return xs[:l.split]
		}
		return xs[l.split:]
	}
	if !today && b.ExpertRankTokens == 0 {
		// The busiest expert-parallel rank today's core prices reaches the layered core as the
		// batch's drawn load (DESIGN_R4 §2.8.8): one busiest rank, two cores.
		b.ExpertRankTokens = l.expertRankRows(l.own(b, true))
	}
	b.Decodes.Bounded, b.Decodes.Rows = cut(b.Decodes.Bounded), cut(b.Decodes.Rows)
	if d := b.Decodes.Draft; d != nil && today {
		// Today's core prices the drafter's pass from these totals; the layered core does not read
		// them (op.Shape.Verifies), so only today's gets a copy, cut to its bounds.
		dd := *d
		dd.Bounded, dd.Rows = cut(d.Bounded), cut(d.Rows)
		b.Decodes.Draft = &dd
	}
	return b
}

// StepTime is the layered core's (DESIGN_R4 §5).
func (l *Layered) StepTime(b kernel.Batch) kernel.StepEstimate {
	e := l.core.StepTime(l.own(b, false))
	l.issue(b, &e)
	return e
}

// StepTimeInto is the layered core's, writing the per-resource breakdown into per as today's
// StepTimeInto does. It allocates nothing on a memo hit: the estimate's PerClass map and Stages
// are l's scratch, valid until l's next StepTimeInto (a caller that keeps them copies them).
func (l *Layered) StepTimeInto(b kernel.Batch, per map[kernel.Resource]time.Duration) kernel.StepEstimate {
	e := kernel.StepEstimate{PerResource: per, PerClass: l.perClass, Stages: l.stages}
	l.core.StepEstimateInto(l.own(b, false), &e)
	l.issue(b, &e)
	if e.PerClass != nil {
		l.perClass = e.PerClass
	}
	if e.Stages != nil {
		l.stages = e.Stages
	}
	return e
}

// issue adds to e the host time a step waits for beyond the device's work: admitting a prompt on the scheduler
// (admissionStep), and issuing an uncaptured forward (eagerIssueHost), where the registry states what one kernel's issue
// costs the engine and the engine's forward counts no eager host work itself.
func (l *Layered) issue(b kernel.Batch, e *kernel.StepEstimate) {
	issue, _ := l.hostIssue(b, e.Overlap)
	if issue <= 0 {
		return
	}
	e.Overlap, e.NoOverlap = e.Overlap+issue, e.NoOverlap+issue
	if e.PerResource != nil {
		e.PerResource[kernel.ResourceHost] += issue
	}
	if e.PerClass != nil {
		e.PerClass[kernel.ClassUncoveredHost] += issue
	}
}

// hostIssue is the host's time to launch b on a device that takes device for its kernels: the part they do not cover, and all.
func (l *Layered) hostIssue(b kernel.Batch, device time.Duration) (ahead, issued time.Duration) {
	ahead = l.admissionStep(b)
	issued = ahead
	if !l.countsEagerHost {
		own := l.own(b, true)
		ahead += l.eagerIssueAt(own, device, l.issuePrefill, l.issueDecode)
		issued += l.eagerIssueAt(own, 0, l.issuePrefill, l.issueDecode)
		if l.beforePrefill > 0 && l.prefillsEagerly(own) {
			ahead, issued = ahead+l.beforePrefill, issued+l.beforePrefill
		}
	}
	return ahead, issued
}

// HostIssue is the host time that StepTime(b) holds beyond the device's, and all the host's time to launch b. Both are zero for a
// step of decodes that replays its captured graphs.
func (l *Layered) HostIssue(b kernel.Batch) (ahead, issued time.Duration) {
	if _, issued = l.hostIssue(b, 0); issued <= 0 {
		return 0, 0
	}
	return l.hostIssue(b, l.core.StepTime(l.own(b, false)).Overlap)
}

// prefillsEagerly is whether b runs a prefill outside every captured graph.
func (l *Layered) prefillsEagerly(b kernel.Batch) bool {
	return !l.decodeGraphed(b) && (l.graphOther == graphModeEager || l.pastCapture(b))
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
	out := append(make([]kernel.CoefficientOrigin, 0, len(base)+len(th)), base...)
	if l.evenByDefault {
		for i := range out {
			if out[i].Set == KernelAssumptionSet && out[i].Name == routingImbalance {
				out[i].Scope = "balls-in-bins expectation: no routing resolution was supplied: the busiest expert-parallel rank is " +
					"priced by the expected maximum of independent routing of a step's tokens x top-k over the ranks: assumed, not measured"
			}
		}
	}
	return append(out, th...)
}

var _ kernel.Kernel = (*Layered)(nil)

// expertRankRows is the token-expert rows the busiest expert-parallel rank's experts receive in
// step b, exactly as today's core prices that rank (step.go priceLayers: the routed tokens, with
// the data-parallel funnel, times top-k times the rank's expert share, times routingAt's
// busiest-rank factor): the same balls-in-bins expectation or resolved routing profile, not a
// second model of it. 0 (evenly loaded) without expert parallelism or routed experts. It reads
// the step and never draws (INV-6).
func (k *Kernel) expertRankRows(b kernel.Batch) int {
	if k.layout.ExpertWidth <= 1 || (k.routing == nil && !k.ballsInBins && !k.evenByDefault) {
		return 0
	}
	for i := range k.plan.Layers {
		l := &k.plan.Layers[i]
		if l.ExpertFLOPsPerTokenPerExpert <= 0 || l.TopK <= 0 {
			continue
		}
		s := k.shapeOf(b)
		routed := s.tokensF * s.funnel
		tok, _ := k.routingAt(&s, routed, l.TopK)
		if k.evenByDefault {
			tok = ballsInBins(int(routed+0.5)*l.TopK, k.layout.ExpertWidth)
		}
		if k.routing == nil {
			tok = spreadBusiest(tok, k.geom(l).total, l.TopK, k.layout.ExpertWidth, l.RoutingSpread)
		}
		return int(math.Round(routed * float64(l.TopK) * k.geom(l).share * tok))
	}
	return 0
}
