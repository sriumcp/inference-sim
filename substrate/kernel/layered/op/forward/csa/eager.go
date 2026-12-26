// Original to blis. EXPERIMENTAL (substrate/registry/experiments/invariance/DESIGN_R4.md §2, Layer 5).

package csa

import (
	"fmt"
	"math"
	"sync"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/dispatch"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/op"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/op/forward"
)

// engineHost is the row the host's actions outside any launch run on (the engine's host row).
var engineHost = Row{"vllm", "engine-host"}

// OwnLaunches is the Shape.Window of an eager-host entry whose layer launches the same way in every step.
const OwnLaunches = 1

// eagerHost (plan.RoleEagerHost) is a layer's Python host work in a step that is not one CUDA graph:
// the sum of the entry's EagerHost terms whose conditions hold at the step, as one host problem on
// the step's launch channel (motifs.Host); nothing inside a graph. A drafter's entry states Shape.Window
// OwnLaunches: the drafter never replays the target's full graph, so its host work runs beside one too.
func eagerHost(o *forward.Lowerer, l *plan.LoweredLayer, s *op.Shape, dst []op.Problem) ([]op.Problem, error) {
	if s.Launch == plan.LaunchGraph && l.Shape.Window != OwnLaunches {
		return dst, nil
	}
	h, err := row(o, engineHost)
	if err != nil {
		return dst, err
	}
	n := eagerCount(l, max(o.Padded(&s.Counts), 1), geometryFor(o, s))
	if n.Ops+n.Views+n.Frames+n.Unrecorded == 0 {
		return dst, nil
	}
	var p op.Problem
	p.Row = h
	// Frames ride as frames, so a θ holding t_frame prices them there (waves.hostOps); without it the
	// sum is priced at t_pyop as before, to the bit (the counts are whole numbers).
	p.Desc = dispatch.ProblemDesc{Kind: dispatch.ProblemNone, Shape: motif.Shape{M: int64(math.Round(n.Ops)), HostViews: int64(math.Round(n.Views)),
		HostFrames: int64(math.Round(n.Frames)), HostUnrecorded: int64(math.Round(n.Unrecorded)), Groups: motif.HostStep}}
	return append(dst, p), nil
}

// eagerCount is the sum of l's EagerHost terms that hold at padded tokens t and geometry g.
func eagerCount(l *plan.LoweredLayer, t int64, g Geometry) plan.HostCount {
	var n plan.HostCount
	for _, h := range l.EagerHostTerms() {
		switch {
		case h.MinTokens > 0 && t < int64(h.MinTokens), h.MaxTokens > 0 && t > int64(h.MaxTokens),
			h.Prefill && g.Bp == 0, h.Decode && g.Bd == 0:
			continue
		}
		c := h.Count
		if h.PerChunk > 0 {
			c = c.Scale(float64((g.Bp + int64(h.PerChunk) - 1) / int64(h.PerChunk)))
		}
		n = n.Add(c)
	}
	return n
}

// eagerKey: the padded tokens and whether the step has decode rows and its prefill rows.
func eagerKey(o *forward.Lowerer, _ *plan.LoweredLayer, s *op.Shape) (op.ContextKey, bool) {
	g := geometryFor(o, s)
	return op.ContextKey{o.Padded(&s.Counts), min(g.Bd, 1), g.Bp}, true
}

// eagerClass is one class per distinct shape and list of terms.
func eagerClass(l *plan.LoweredLayer) int {
	eagerMu.Lock()
	defer eagerMu.Unlock()
	k := fmt.Sprint(l.Shape, l.EagerHostTerms())
	c, ok := eagerClasses[k]
	if !ok {
		c = len(eagerClasses)
		eagerClasses[k] = c
	}
	return c
}

var (
	eagerMu      sync.Mutex
	eagerClasses = map[string]int{}
)

func init() {
	forward.RegisterRole(plan.RoleEagerHost, forward.Role{Context: eagerHost, Class: eagerClass, Key: eagerKey})
}
