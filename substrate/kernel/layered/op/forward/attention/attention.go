// Original to blis. EXPERIMENTAL (DESIGN_R4 §2, Layer 5). Ports round 3's attention problems at
// vLLM 3b3ffc97 (88021c79a): step/recipes/vllm-0.35.0.py geometry (:248-281) and
// _fa3_attention_ops (:617-670). One varlen call over the decode and prefill rows is priced as a
// decode group and a prefill group at their mean shapes (round 3's split, guessed).

// Package attention registers the forward's attention role.
package attention

import (
	"fmt"
	"math"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/dispatch"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/motifs"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/op"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/op/forward"
)

// queryWidth is the decode classifier's query width without speculation (round 3's q, 1 + k).
const queryWidth = 1

// context lowers a layer's attention over the step's requests: a request is a decode iff it
// schedules at most queryWidth tokens on a context it has computed (round 3's geometry, which
// also counts a last prefill chunk that short as a decode). Each group runs at its mean query and
// key lengths, rounded half to even. Attention is captured only in a full graph.
func context(o *forward.Lowerer, l *plan.LoweredLayer, s *op.Shape, dst []op.Problem) ([]op.Problem, error) {
	bd, kd := int64(s.Decodes.Count), s.Decodes.Context
	qd := int64(s.Decodes.Count)
	var bp, qp, kp int64
	for _, r := range s.Prefill {
		n, c := int64(r.Scheduled), int64(r.Computed)
		if n <= queryWidth && c > 0 {
			bd, qd, kd = bd+1, qd+n, kd+c+n
			continue
		}
		bp, qp, kp = bp+1, qp+n, kp+c+n
	}
	// Verifies by width totals: each is a listed request of Width rows on a computed context, so
	// a prefill-group member (Width is above queryWidth); its context sum is Context.
	if v := &s.Verifies; v.Count > 0 {
		n := int64(v.RowWidth())
		if n <= queryWidth {
			return dst, fmt.Errorf("layer 5 (operators): verifies of width %d stated as wide rows", n)
		}
		bp, qp, kp = bp+int64(v.Count), qp+int64(v.Count)*n, kp+v.Context
	}
	var flags uint32
	if !l.Eager && s.Launch == plan.LaunchGraph {
		flags |= motifs.FlagGraph
	}
	if c := o.Plan.Graphs.Ceiling; c > 0 && int64(s.Tokens) <= int64(c) {
		flags |= motifs.FlagSplitCap
	}
	flags |= uint32(l.Shape.Window) << motifs.WindowShift
	add := func(b, q, k int64) {
		if b == 0 {
			return
		}
		var p op.Problem
		p.Row = o.Row(l)
		p.Desc = dispatch.ProblemDesc{Kind: dispatch.ProblemAttention, Shape: motif.Shape{
			Batch: b, M: mean(q, b), K: mean(k, b), N: int64(l.Shape.HeadDim),
			Groups: int64(l.Shape.Heads)<<16 | int64(l.Shape.KVHeads), In: l.Shape.Dtype, Out: l.Shape.Dtype, Flags: flags}}
		dst = append(dst, p)
	}
	add(bd, qd, kd)
	add(bp, qp, kp)
	return dst, nil
}

func mean(sum, n int64) int64 { return int64(math.RoundToEven(float64(sum) / float64(n))) }

// class: layers of one window share their context prices.
func class(l *plan.LoweredLayer) int { return l.Shape.Window }

func init() {
	forward.RegisterRole(plan.RoleAttention, forward.Role{Context: context, Class: class})
}
