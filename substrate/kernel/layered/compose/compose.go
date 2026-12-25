// Original to blis. EXPERIMENTAL (substrate/registry/experiments/invariance/DESIGN_R4.md §2, the
// composer; §4, stream and host overlap). It generalizes the round-3 step-IR evaluator's
// composition (the vLLM engine's expstep package, price: max(G, H + chain, update) at 88021c79a):
// round 3 is one stage whose device chain G is a sum of per-operator segments, with H + chain on
// the step-wide host channel and update on the update channel. Reworked after the W2 review
// (findings 9 and 15): host overlap is step-wide where the plan's launches run ahead, segments
// are the plan's model layers, and evaluation allocates nothing.

// Package compose is the layered core's step composer, engine-neutral. A step is a sequence of
// pipeline stages. Within a stage:
//
//   - the device chain is a sequence of segments (one model layer of the plan, with every
//     primitive and micro-batch the layer runs), each a set of terms on device lanes (streams).
//     Lanes of one segment overlap, so a segment costs the maximum over its lanes of each lane's
//     sum, and at least, when it has more than one lane, the sum of its terms' holds on the SMs
//     (Term.SM: concurrent kernels share the SMs, so overlap cannot exceed what they leave free);
//     segments run one after another: the chain is Σ over segments of max over lanes
//     (never max over lanes of Σ, which would overlap every layer with every other). Shared-expert
//     overlap, DeepEP's communication beside compute and two-batch overlap are lanes of a segment;
//   - the host channel and the update channel are asynchronous and step-wide: their terms are
//     summed and overlap the whole device chain (the host launching ahead of the device, the
//     scheduler's update beside the forward pass);
//   - serial terms run alone (a host that blocks on every launch, a synchronisation).
//
// A stage costs max(device chain, host, update) + serial; stages run in sequence, and the
// StepEstimate's stage figures sum to the step's exactly. NoOverlap is the sum of every term.
//
// A program is evaluated as it is built (a streaming accumulator: no term is stored), and a
// memoized part of a step (its token-count prices) is added as precomputed Sums, so a step costs
// in proportion to its segments and the terms that are not memoized.
//
// The composer adds and compares priced terms only: it holds no time constant, and its one
// conversion to a time.Duration is Layer 1's (theta.Duration), per stage, so the stage sums are
// exact in integer nanoseconds.
package compose

import (
	"fmt"
	"math"
	"math/bits"
	"time"

	"github.com/inference-sim/inference-sim/substrate/contracts/kernel"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/theta"
)

// MaxLanes bounds the device lanes (streams) of one segment.
const MaxLanes = 8

// Channel is where a term runs.
type Channel uint8

// The channels.
const (
	// Device: a device stream (Term.Lane) of the open segment.
	Device Channel = iota
	// Host: the step-wide asynchronous host channel.
	Host
	// Update: the step-wide asynchronous update channel.
	Update
	// Serial: a term that runs alone.
	Serial
	numChannels
)

// Resources are the contract's resources, in the order Bottleneck breaks ties in; a term names
// one by its index.
var Resources = [...]kernel.Resource{kernel.ResourceSM, kernel.ResourceHBM, kernel.ResourceNVLink, kernel.ResourceNIC,
	kernel.ResourcePCIe, kernel.ResourceCopyEngine, kernel.ResourceHost}

// Classes are the contract's kernel classes; a term names one by its index.
var Classes = [...]kernel.Class{kernel.ClassUncoveredHost, kernel.ClassGroupedMoE, kernel.ClassMLAAttention,
	kernel.ClassOtherAttention, kernel.ClassDenseGEMM, kernel.ClassElementwise, kernel.ClassCollectives,
	kernel.ClassKVTransfer}

// ResourceIndex is r's index in Resources.
func ResourceIndex(r kernel.Resource) (uint8, error) {
	for i, x := range Resources {
		if x == r {
			return uint8(i), nil
		}
	}
	return 0, fmt.Errorf("compose: resource %q is not one the contract names", r)
}

// ClassIndex is c's index in Classes.
func ClassIndex(c kernel.Class) (uint8, error) {
	for i, x := range Classes {
		if x == c {
			return uint8(i), nil
		}
	}
	return 0, fmt.Errorf("compose: class %q is not one the contract names", c)
}

// Term is one priced term: its channel, its lane (Device terms), the resource and class it
// reports under (indices into Resources and Classes) and its price in seconds (non-negative,
// finite). SM is a device term's hold on the SMs in seconds of the whole device (motif.Priced.SM;
// non-negative, finite, 0 elsewhere).
type Term struct {
	Chan     Channel
	Lane     uint8
	Resource uint8
	Class    uint8
	Price    float64
	SM       float64
}

// Check refuses a term that names no channel, lane, resource or class, or whose price is not
// finite and non-negative.
func (t Term) Check() {
	if t.Chan >= numChannels || t.Lane >= MaxLanes || int(t.Resource) >= len(Resources) || int(t.Class) >= len(Classes) {
		panic(fmt.Sprintf("compose: term %+v names no channel, lane, resource or class", t))
	}
	if !(t.Price >= 0) || math.IsInf(t.Price, 0) || !(t.SM >= 0) || math.IsInf(t.SM, 0) {
		panic(fmt.Sprintf("compose: term %+v is not a finite non-negative price", t))
	}
}

// Segment is one segment's device lane sums, the lanes used, and its device terms' SM holds.
type Segment struct {
	Lanes [MaxLanes]float64
	Used  uint16
	SM    float64
}

// Sums are a part of a program summed ahead: per segment its lanes; per stage its channels and
// its no-overlap sum; and the part's per-resource and per-class sums. A memoized part of a step is
// stored as Sums and added with AddSums, in the same order a program would add its terms.
type Sums struct {
	Segs     []Segment
	SegStage []int32
	Stage    []StagePart
	PerRes   [len(Resources)]float64
	PerClass [len(Classes)]float64
	HasRes   uint16
}

// StagePart is one stage's channel sums and its no-overlap sum.
type StagePart struct {
	Chan      [numChannels]float64
	NoOverlap float64
}

// Open opens segment seg of stage stage, and every segment and stage before it, empty.
func (s *Sums) Open(seg, stage int) {
	for len(s.Segs) <= seg {
		s.Segs = append(s.Segs, Segment{})
		s.SegStage = append(s.SegStage, int32(stage))
	}
	for len(s.Stage) <= stage {
		s.Stage = append(s.Stage, StagePart{})
	}
}

// Add adds t to segment seg of stage stage (segments and stages numbered from 0, in order; a new
// index opens it).
func (s *Sums) Add(seg, stage int, t Term) {
	t.Check()
	s.Open(seg, stage)
	if t.Chan == Device {
		s.Segs[seg].Lanes[t.Lane] += t.Price
		s.Segs[seg].Used |= 1 << t.Lane
		s.Segs[seg].SM += t.SM
	} else {
		s.Stage[stage].Chan[t.Chan] += t.Price
	}
	s.Stage[stage].NoOverlap += t.Price
	s.PerRes[t.Resource] += t.Price
	s.PerClass[t.Class] += t.Price
	s.HasRes |= 1 << t.Resource
}

// Reset empties s and keeps its storage.
func (s *Sums) Reset() {
	*s = Sums{Segs: s.Segs[:0], SegStage: s.SegStage[:0], Stage: s.Stage[:0]}
}

// Add adds t's device lane and SM hold to g, as Sums.Add adds them to its segment.
func (g *Segment) Add(t Term) {
	if t.Chan == Device {
		g.Lanes[t.Lane] += t.Price
		g.Used |= 1 << t.Lane
		g.SM += t.SM
	}
}

// Same is whether g and h are the same to the bit.
func (g *Segment) Same(h *Segment) bool {
	if g.Used != h.Used || math.Float64bits(g.SM) != math.Float64bits(h.SM) {
		return false
	}
	for u := g.Used; u != 0; u &= u - 1 {
		if l := bits.TrailingZeros16(u); math.Float64bits(g.Lanes[l]) != math.Float64bits(h.Lanes[l]) {
			return false
		}
	}
	return true
}

// AddTotals adds checked terms ts, in order, to every sum of stage stage but the segments' (Add
// less its segment): a segment that repeats an earlier one's terms adds them here alone.
func (s *Sums) AddTotals(stage int, ts []Term) {
	for len(s.Stage) <= stage {
		s.Stage = append(s.Stage, StagePart{})
	}
	st := &s.Stage[stage]
	no, res := st.NoOverlap, s.HasRes
	for i := range ts {
		t := &ts[i]
		if t.Chan != Device {
			st.Chan[t.Chan] += t.Price
		}
		no += t.Price
		s.PerRes[t.Resource] += t.Price
		s.PerClass[t.Class] += t.Price
		res |= 1 << t.Resource
	}
	st.NoOverlap, s.HasRes = no, res
}

// Program is a step being composed: it sums terms as they are added. Its zero value is an empty
// program; Reset empties it and keeps its storage, so a pricer reuses one.
type Program struct {
	lane   [MaxLanes]float64
	used   uint16
	sm     float64 // the open segment's SM holds
	open   bool    // a segment or stage has terms
	device float64
	// awaited is the open stage's device time that ends before the host's work starts (HostAwaits).
	awaited  float64
	ch       [numChannels]float64
	no       float64
	stageHas bool
	stages   []stageSum
	perRes   [len(Resources)]float64
	perClass [len(Classes)]float64
	hasRes   uint16
}

type stageSum struct{ overlap, noOverlap float64 }

// Reset empties p.
func (p *Program) Reset() {
	st := p.stages[:0]
	*p = Program{stages: st}
}

// Add adds t to the open segment (its channel decides how it overlaps).
func (p *Program) Add(t Term) {
	t.Check()
	p.add(t)
}

func (p *Program) add(t Term) {
	if t.Chan == Device {
		p.lane[t.Lane] += t.Price
		p.used |= 1 << t.Lane
		p.sm += t.SM
	} else {
		p.ch[t.Chan] += t.Price
	}
	p.no += t.Price
	p.perRes[t.Resource] += t.Price
	p.perClass[t.Class] += t.Price
	p.hasRes |= 1 << t.Resource
	p.open = true
}

// AddSegment adds segment seg of s to the open segment, and its stage's channels and no-overlap
// sum when first is true (the stage's first segment from s).
func (p *Program) AddSegment(s *Sums, seg int, first bool) {
	g := &s.Segs[seg]
	for u := g.Used; u != 0; u &= u - 1 {
		l := bits.TrailingZeros16(u)
		p.lane[l] += g.Lanes[l]
	}
	p.used |= g.Used
	p.sm += g.SM
	if first {
		st := &s.Stage[s.SegStage[seg]]
		for c := Host; c < numChannels; c++ {
			p.ch[c] += st.Chan[c]
		}
		p.no += st.NoOverlap
	}
	p.open = true
}

// AddSegmentLanes adds segment seg of s's device lanes to the open segment (no stage channels).
func (p *Program) AddSegmentLanes(s *Sums, seg int) {
	g := &s.Segs[seg]
	for u := g.Used; u != 0; u &= u - 1 {
		l := bits.TrailingZeros16(u)
		p.lane[l] += g.Lanes[l]
	}
	p.used |= g.Used
	p.sm += g.SM
	p.open = true
}

// AddStage adds stage stage of s's channels and no-overlap sum to the open stage.
func (p *Program) AddStage(s *Sums, stage int) {
	st := &s.Stage[stage]
	for c := Host; c < numChannels; c++ {
		p.ch[c] += st.Chan[c]
	}
	p.no += st.NoOverlap
	p.open = true
}

// AddTimes adds t as n identical segments' term would be: a device term to the open segment's
// lane once (EndSegmentTimes scales the segment), every other sum n times.
func (p *Program) AddTimes(t Term, n float64) {
	t.Check()
	if t.Chan == Device {
		p.lane[t.Lane] += t.Price
		p.used |= 1 << t.Lane
		p.sm += t.SM
	} else {
		p.ch[t.Chan] += n * t.Price
	}
	v := n * t.Price
	p.no += v
	p.perRes[t.Resource] += v
	p.perClass[t.Class] += v
	p.hasRes |= 1 << t.Resource
	p.open = true
}

// AddTotals adds s's per-resource and per-class sums to the step's.
func (p *Program) AddTotals(s *Sums) {
	for i := range p.perRes {
		p.perRes[i] += s.PerRes[i]
	}
	for i := range p.perClass {
		p.perClass[i] += s.PerClass[i]
	}
	p.hasRes |= s.HasRes
}

// EndSegment closes the open segment: its cost is the max over its used lanes, bounded below by
// its SM holds when more than one lane is used (segmentCost).
func (p *Program) EndSegment() {
	if p.used != 0 {
		p.device += p.segmentCost()
	}
	if p.open {
		p.stageHas = true
	}
	p.lane, p.used, p.sm, p.open = [MaxLanes]float64{}, 0, 0, false
}

// EndSegmentTimes closes the open segment as n identical segments: n times its cost.
func (p *Program) EndSegmentTimes(n float64) {
	if p.used != 0 {
		p.device += n * p.segmentCost()
	}
	if p.open {
		p.stageHas = true
	}
	p.lane, p.used, p.sm, p.open = [MaxLanes]float64{}, 0, 0, false
}

// segmentCost is the open segment's cost: the max over its used lanes, the streams overlapping;
// with more than one lane, at least the sum of its terms' SM holds (resource conservation: the
// kernels share the device's SMs, so no overlap makes the segment shorter than the SM time they
// need). One lane is its sum, whose terms' holds never exceed it.
func (p *Program) segmentCost() float64 {
	m, first := 0.0, true
	for u := p.used; u != 0; u &= u - 1 {
		v := p.lane[bits.TrailingZeros16(u)]
		if first {
			m, first = v, false
		} else {
			m = math.Max(m, v)
		}
	}
	if bits.OnesCount16(p.used) > 1 {
		m = math.Max(m, p.sm)
	}
	return m
}

// EndStage closes the open segment and the open stage; an empty stage is dropped.
func (p *Program) EndStage() {
	p.EndSegment()
	if p.stageHas {
		p.stages = append(p.stages, stageSum{overlap: math.Max(math.Max(p.device, p.awaited+p.ch[Host]), p.ch[Update]) + p.ch[Serial], noOverlap: p.no})
	}
	p.device, p.awaited, p.ch, p.no, p.stageHas = 0, 0, [numChannels]float64{}, 0, false
}

// DeviceSeconds is the device time of the open stage's closed segments.
func (p *Program) DeviceSeconds() float64 { return p.device }

// HostAwaits states that the open stage's host work starts only after seconds of its device time have passed: it runs
// beside the rest alone.
func (p *Program) HostAwaits(seconds float64) { p.awaited = seconds }

// Composer evaluates programs. It is stateless; it remains a type so a pricer holds one.
type Composer struct{}

// Seconds is the step's Overlap and NoOverlap in seconds, unrounded. p's open segment and stage
// are closed first.
func (c *Composer) Seconds(p *Program) (overlap, noOverlap float64) {
	p.EndStage()
	for _, s := range p.stages {
		overlap += s.overlap
		noOverlap += s.noOverlap
	}
	return overlap, noOverlap
}

// Estimate is the StepEstimate of p, in new maps (EstimateInto reuses a caller's).
func (c *Composer) Estimate(p *Program, trust kernel.Trust) kernel.StepEstimate {
	var e kernel.StepEstimate
	c.EstimateInto(p, trust, &e)
	return e
}

// EstimateInto writes the StepEstimate of p into e, reusing e's maps and stage slice: Overlap and
// NoOverlap as the sums of the stages' figures, each stage rounded to the nanosecond once, so the
// stages sum to the step exactly; Stages where p has more than one stage (nil otherwise);
// PerResource and PerClass as the rounded sums of their terms (a class with no time absent); and
// Bottleneck the resource with the most time (ties to the first of Resources). trust is the trust
// of the θ the prices used.
func (c *Composer) EstimateInto(p *Program, trust kernel.Trust, e *kernel.StepEstimate) {
	p.EndStage()
	stages, perRes, perClass := e.Stages[:0], e.PerResource, e.PerClass
	clear(perRes)
	clear(perClass)
	*e = kernel.StepEstimate{Trust: trust}
	for _, s := range p.stages {
		st := kernel.StageEstimate{Overlap: theta.Duration(s.overlap), NoOverlap: theta.Duration(s.noOverlap)}
		e.Overlap += st.Overlap
		e.NoOverlap += st.NoOverlap
		if len(p.stages) > 1 {
			stages = append(stages, st)
		}
	}
	if len(p.stages) > 1 {
		e.Stages = stages
	}
	if p.hasRes != 0 {
		if perRes == nil {
			perRes = make(map[kernel.Resource]time.Duration, len(Resources))
		}
		var most time.Duration = -1
		for i, r := range Resources {
			if p.hasRes&(1<<i) == 0 {
				continue
			}
			d := theta.Duration(p.perRes[i])
			perRes[r] = d
			if d > most {
				most, e.Bottleneck = d, r
			}
		}
		e.PerResource = perRes
	}
	for i, cl := range Classes {
		if d := theta.Duration(p.perClass[i]); d > 0 {
			if perClass == nil {
				perClass = make(map[kernel.Class]time.Duration, len(Classes))
			}
			perClass[cl] = d
		}
	}
	if len(perClass) > 0 {
		e.PerClass = perClass
	}
}
