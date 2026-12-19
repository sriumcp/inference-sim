// Original to blis. EXPERIMENTAL (substrate/registry/experiments/invariance/DESIGN_R4.md §2, the
// step composer). Moved and generalized from the experimental step-IR evaluator (expstep.go
// price and waves.go seq, at commit 88021c79a), which evaluates step/compose.py's form
// max(G, H + chain, update) and stepmodel.price_launches_ref's stream overlap; the operation
// order is kept so the move is bitwise (pinned by that evaluator's fixtures, which now run here).

// Package compose is the step composer: the engine-neutral evaluator of a step program. For each
// segment it sums the priced shares that land on it in program order, adds its host actions
// (count x θ term), starts it when its predecessors have finished, and the step ends when the
// last segment does: the max-plus form over streams, waves and host terms. Its arithmetic is on
// priced terms only, so the no-time-constant rule (P1) exempts it.
package compose

import (
	"fmt"
	"math"

	"github.com/inference-sim/inference-sim/substrate/kernel/v2/hw"
	"github.com/inference-sim/inference-sim/substrate/kernel/v2/motif"
	"github.com/inference-sim/inference-sim/substrate/kernel/v2/price"
	"github.com/inference-sim/inference-sim/substrate/kernel/v2/program"
)

// Seq prices launches that run in series on one stream (stepmodel price_launches with a single
// alternative on stream 0): G = sum(t - h), H = sum(h), h each launch's host share, in order.
func Seq(e *hw.Hardware, ls []motif.Work) (G, H float64) {
	for i := range ls {
		t := price.Seconds(e, &ls[i])
		h := price.Host(e, &ls[i])
		G += t - h
		H += h
	}
	return G, H
}

// MaxStreams bounds the streams one operator's launches run on.
const MaxStreams = 8

// Launch is one priced launch of an operator: its stream and its device and host shares.
type Launch struct {
	Stream       uint8
	Device, Host float64
}

// Streams composes one operator's priced launches (stepmodel.price_launches_ref): each stream
// sums its device shares in order; streams other than 0 run concurrently with stream 0, so the
// device share is max(stream 0, the longest other); the host share is the sum of all.
func Streams(ls []Launch) (G, H float64) {
	var acc [MaxStreams]float64
	side := false
	for _, l := range ls {
		if int(l.Stream) >= MaxStreams {
			panic(fmt.Sprintf("compose: stream %d is outside the %d an operator may use", l.Stream, MaxStreams))
		}
		acc[l.Stream] += l.Device
		H += l.Host
		side = side || l.Stream != 0
	}
	G = acc[0]
	if side {
		s := 0.0
		for i := 1; i < MaxStreams; i++ {
			s = math.Max(s, acc[i])
		}
		G = math.Max(G, s)
	}
	return G, H
}

// Step evaluates a step program's segments and host actions. It owns scratch, so it is used by
// one pricer at a time (Clone gives another).
type Step struct {
	segs   []program.Segment
	host   [program.NumModes][]program.HostAction
	sink   []bool
	finish []float64
}

// NewStep is the evaluator of p's segments and host actions.
func NewStep(p *program.StepProgram) (*Step, error) {
	if err := p.Validate(); err != nil {
		return nil, err
	}
	s := &Step{segs: p.Segments, host: p.Host, sink: make([]bool, len(p.Segments)), finish: make([]float64, len(p.Segments))}
	for i := range s.sink {
		s.sink[i] = true
	}
	for _, g := range p.Segments {
		for _, a := range g.After {
			s.sink[a] = false
		}
	}
	return s, nil
}

// Clone is a Step with its own scratch.
func (s *Step) Clone() *Step {
	c := *s
	c.finish = make([]float64, len(s.finish))
	return &c
}

// Seconds is the step's duration: dur holds each segment's priced shares, summed in program order
// (it is changed: the host actions of mode are added to it, in order). A segment finishes at the
// latest finish of its predecessors plus its duration; the step at the latest finish of a segment
// nothing follows.
func (s *Step) Seconds(e *hw.Hardware, mode program.Mode, B int64, dur []float64) float64 {
	if len(dur) != len(s.segs) {
		panic(fmt.Sprintf("compose: %d segment durations for a program of %d segments", len(dur), len(s.segs)))
	}
	fB := float64(B)
	for _, a := range s.host[mode] {
		dur[a.Seg] += (a.Count.Const + a.Count.PerRequest*fB) * e.Seconds(a.Term)
	}
	t := 0.0
	first := true
	for i, g := range s.segs {
		st := 0.0
		for j, a := range g.After {
			if j == 0 {
				st = s.finish[a]
			} else {
				st = math.Max(st, s.finish[a])
			}
		}
		fin := dur[i]
		if len(g.After) > 0 {
			fin = st + dur[i]
		}
		s.finish[i] = fin
		if s.sink[i] {
			if first {
				t, first = fin, false
			} else {
				t = math.Max(t, fin)
			}
		}
	}
	return t
}
