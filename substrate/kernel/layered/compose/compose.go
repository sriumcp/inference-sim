// Original to blis. EXPERIMENTAL (substrate/registry/experiments/invariance/DESIGN_R4.md §2, the
// composer; §10 finding 19). It generalizes the round-3 step-IR evaluator's composition
// (the vLLM engine's expstep package, price: max(G, H + chain, update) at 88021c79a), which is
// this composer's one-stage, one-segment case; composer_parity_test.go in expstep holds the two
// bitwise equal there.

// Package compose is the layered core's step composer, engine-neutral. A step is a sequence of
// pipeline stages; a stage a sequence of segments (a layer, or a serial host action); a segment
// a set of priced terms, each on a lane. Lanes of one segment overlap, so a segment costs the
// maximum over its lanes of each lane's sum; segments in a stage run one after another, so a
// stage costs the sum of its segments: Σ over segments of max over lanes, never max over lanes of
// Σ (which assumes every layer overlaps every other). Stages run in sequence too, and the
// StepEstimate's stage figures sum to the step's exactly.
//
// The composer adds and compares priced terms only: it holds no time constant, and its one
// conversion to a time.Duration is Layer 1's (theta.Duration), per stage, so the stage sums are
// exact in integer nanoseconds.
package compose

import (
	"fmt"
	"math"
	"time"

	"github.com/inference-sim/inference-sim/substrate/contracts/kernel"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/theta"
)

// MaxLanes bounds the lanes of one segment.
const MaxLanes = 8

// Term is one priced term: its lane, the resource it occupies, the class it reports under and
// its price in seconds (non-negative, finite).
type Term struct {
	Lane     uint8
	Resource kernel.Resource
	Class    kernel.Class
	Price    float64
}

// Program is a step's terms in order, with the boundaries of its segments and stages. Its zero
// value is an empty program; Reset empties it and keeps its storage, so a pricer reuses one.
type Program struct {
	terms    []Term
	segEnd   []int // terms[segEnd[i-1]:segEnd[i]] is segment i
	stageEnd []int // segments [stageEnd[j-1], stageEnd[j]) are stage j
}

// Reset empties p.
func (p *Program) Reset() { p.terms, p.segEnd, p.stageEnd = p.terms[:0], p.segEnd[:0], p.stageEnd[:0] }

// Add appends t to the open segment.
func (p *Program) Add(t Term) {
	if t.Lane >= MaxLanes {
		panic(fmt.Sprintf("compose: lane %d is outside the %d a segment may use", t.Lane, MaxLanes))
	}
	if !(t.Price >= 0) || math.IsInf(t.Price, 0) {
		panic(fmt.Sprintf("compose: term %+v is not a finite non-negative price", t))
	}
	p.terms = append(p.terms, t)
}

// EndSegment closes the open segment; an empty one is dropped.
func (p *Program) EndSegment() {
	if n := len(p.segEnd); n > 0 && p.segEnd[n-1] == len(p.terms) || n == 0 && len(p.terms) == 0 {
		return
	}
	p.segEnd = append(p.segEnd, len(p.terms))
}

// AddSerial appends t as a segment of its own: a term nothing overlaps, such as a host action
// the plan says runs while the device waits.
func (p *Program) AddSerial(t Term) {
	p.EndSegment()
	p.Add(t)
	p.EndSegment()
}

// EndStage closes the open segment and the open stage; an empty stage is dropped.
func (p *Program) EndStage() {
	p.EndSegment()
	if n := len(p.stageEnd); n > 0 && p.stageEnd[n-1] == len(p.segEnd) || n == 0 && len(p.segEnd) == 0 {
		return
	}
	p.stageEnd = append(p.stageEnd, len(p.segEnd))
}

// Composer evaluates programs. It owns scratch, so one pricer uses it at a time.
type Composer struct {
	stages []stageSum
}

type stageSum struct{ overlap, noOverlap float64 }

// Seconds is the step's Overlap and NoOverlap in seconds, unrounded: the sum over stages of the
// stage figures, each the sum over its segments (of the max over lanes, of all terms). p's
// open segment and stage are closed first.
func (c *Composer) Seconds(p *Program) (overlap, noOverlap float64) {
	c.sum(p)
	for _, s := range c.stages {
		overlap += s.overlap
		noOverlap += s.noOverlap
	}
	return overlap, noOverlap
}

func (c *Composer) sum(p *Program) {
	p.EndStage()
	c.stages = c.stages[:0]
	seg := 0
	for _, end := range p.stageEnd {
		var s stageSum
		for ; seg < end; seg++ {
			lo := 0
			if seg > 0 {
				lo = p.segEnd[seg-1]
			}
			var lane [MaxLanes]float64
			var used uint16
			for _, t := range p.terms[lo:p.segEnd[seg]] {
				lane[t.Lane] += t.Price
				used |= 1 << t.Lane
				s.noOverlap += t.Price
			}
			m, first := 0.0, true
			for l := 0; l < MaxLanes; l++ {
				if used&(1<<l) == 0 {
					continue
				}
				if first {
					m, first = lane[l], false
				} else {
					m = math.Max(m, lane[l])
				}
			}
			s.overlap += m
		}
		c.stages = append(c.stages, s)
	}
}

// resources is the order Bottleneck breaks ties in.
var resources = []kernel.Resource{kernel.ResourceSM, kernel.ResourceHBM, kernel.ResourceNVLink, kernel.ResourceNIC,
	kernel.ResourcePCIe, kernel.ResourceCopyEngine, kernel.ResourceHost}

// Estimate is the StepEstimate of p: Overlap and NoOverlap as the sums of the stages' figures,
// each stage rounded to the nanosecond once, so the stages sum to the step exactly; Stages where
// p has more than one stage; PerResource and PerClass as the rounded sums of their terms; and
// Bottleneck the resource with the most time (ties to the first of SM, HBM, NVLink, NIC, PCIe,
// copy engine, host). trust is the trust of the θ the prices used.
func (c *Composer) Estimate(p *Program, trust kernel.Trust) kernel.StepEstimate {
	c.sum(p)
	e := kernel.StepEstimate{Trust: trust}
	if len(c.stages) > 1 {
		e.Stages = make([]kernel.StageEstimate, len(c.stages))
	}
	for i, s := range c.stages {
		st := kernel.StageEstimate{Overlap: theta.Duration(s.overlap), NoOverlap: theta.Duration(s.noOverlap)}
		e.Overlap += st.Overlap
		e.NoOverlap += st.NoOverlap
		if e.Stages != nil {
			e.Stages[i] = st
		}
	}
	perRes := map[kernel.Resource]float64{}
	perClass := map[kernel.Class]float64{}
	for _, t := range p.terms {
		perRes[t.Resource] += t.Price
		perClass[t.Class] += t.Price
	}
	if len(perRes) > 0 {
		e.PerResource = make(map[kernel.Resource]time.Duration, len(perRes))
		var most time.Duration = -1
		for _, r := range resources {
			if v, ok := perRes[r]; ok {
				d := theta.Duration(v)
				e.PerResource[r] = d
				if d > most {
					most, e.Bottleneck = d, r
				}
			}
		}
		for r := range perRes {
			if _, ok := e.PerResource[r]; !ok {
				panic(fmt.Sprintf("compose: a term occupies resource %q, which the contract does not name", r))
			}
		}
	}
	for cl, v := range perClass {
		if d := theta.Duration(v); d > 0 {
			if e.PerClass == nil {
				e.PerClass = map[kernel.Class]time.Duration{}
			}
			e.PerClass[cl] = d
		}
	}
	return e
}
