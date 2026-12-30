// Original to blis. EXPERIMENTAL (DESIGN_R4 §2, Layer 5). Ports round 3's attention problems at
// vLLM 3b3ffc97 (88021c79a): step/recipes/vllm-0.35.0.py geometry (:248-281) and
// _fa3_attention_ops (:617-670). One varlen call over the decode and prefill rows is priced as a
// decode group and a prefill group at their mean shapes (round 3's split, guessed).

// Package attention registers the forward's attention role.
package attention

import (
	"fmt"
	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan/shapeflag"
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
	var bp, qp, kp, kpMax int64
	kdMax := int64(s.Decodes.Longest)
	alone := l.Shape.M == shapeflag.RowsAlone
	for _, r := range s.Prefill {
		n, c := int64(r.Scheduled), int64(r.Computed)
		if alone && c > 0 {
			bd, qd, kd, kdMax = bd+n, qd+n, kd+n*(c+n), max(kdMax, c+n)
			continue
		}
		if n <= queryWidth && c > 0 {
			bd, qd, kd, kdMax = bd+1, qd+n, kd+c+n, max(kdMax, c+n)
			continue
		}
		bp, qp, kp = bp+1, qp+n, kp+c+n
		kpMax = max(kpMax, c+n)
	}
	// Verifies by width totals: each is a listed request of Width rows on a computed context, so
	// a prefill-group member (Width is above queryWidth); its context sum is Context.
	if v := &s.Verifies; v.Count > 0 && alone {
		n := int64(v.RowWidth())
		bd, qd, kd = bd+int64(v.Count)*n, qd+int64(v.Count)*n, kd+n*v.Context
		kdMax = max(kdMax, int64(v.Longest))
	} else if v.Count > 0 {
		n := int64(v.RowWidth())
		if n <= queryWidth {
			return dst, fmt.Errorf("layer 5 (operators): verifies of width %d stated as wide rows", n)
		}
		bp, qp, kp = bp+int64(v.Count), qp+int64(v.Count)*n, kp+v.Context
		kpMax = max(kpMax, int64(v.Longest)) // Longest counts the verified rows, as c+n does
	}
	// The call's extents (round 3's _fa4_call): the longest group query (each group at its mean),
	// the longest key and the call's requests,
	// verifies stated by totals included.
	var wide [3]int64
	wide[0], wide[2] = 1, bd+bp
	if bd > 0 {
		wide[0], wide[1] = max(wide[0], mean(qd, bd)), max(mean(kd, bd), kdMax)
	}
	if bp > 0 {
		wide[0], wide[1] = max(wide[0], mean(qp, bp)), max(wide[1], kpMax)
	}
	var flags uint32
	if !l.Eager && s.Launch == plan.LaunchGraph {
		flags |= motifs.FlagGraph
	}
	if c := o.Plan.Graphs.Ceiling; c > 0 && int64(s.Tokens) <= int64(c) {
		flags |= motifs.FlagSplitCap
	}
	if l.Shape.Window > 0 {
		flags |= motifs.FlagWindowed | uint32(l.Shape.Window)<<motifs.WindowShift
	}
	verify := uint32(0)
	if l.Shape.M == shapeflag.MaskedVerify {
		if n, _, _ := forward.VerifiesOf(s); n > 0 && n == bp {
			verify = motifs.FlagMaskedVerify
		}
	}
	if groups := int64(l.Shape.N); groups > 1 && bp == int64(s.Verifies.Count) && (bd == 0 || bp == 0) { // no prompt tokens
		b, q, k, longest, f := bd, qd, kd, kdMax, flags
		if bp > 0 {
			b, q, k, longest, f = bp, qp, kp, kpMax, flags|verify
		}
		if groups = min(groups, b); groups > 1 {
			return grouped(o, l, b, mean(q, b), k, longest, groups, f, dst)
		}
	}
	add := func(b, q, k int64, flags uint32) {
		if b == 0 {
			return
		}
		var p op.Problem
		p.Row = o.Row(l)
		p.Desc = dispatch.ProblemDesc{Kind: dispatch.ProblemAttention, Shape: motif.Shape{
			Batch: b, M: mean(q, b), K: mean(k, b), N: int64(l.Shape.HeadDim),
			Groups: int64(l.Shape.Heads)<<16 | int64(l.Shape.KVHeads), In: l.Shape.Dtype, Out: l.Shape.Dtype, Flags: flags, Wide: wide,
			Spread: int64(l.Shape.Spread)}}
		dst = append(dst, p)
	}
	add(bd, qd, kd, flags)
	add(bp, qp, kp, flags|verify)
	return dst, nil
}

// grouped is an entry's attention in groups of requests by length (SGLang's trtllm_mha_backend.py _run_decode): the requests in
// order of their keys, cut into groups of equal count, one launch a group with its own longest request, and the launches that
// put the requests in that order and back. A step states its requests' keys by their count, sum and longest, so the lengths in
// order are taken as a line up to the longest, or, where the longest is over twice the mean, as the power of the rank that has
// both.
func grouped(o *forward.Lowerer, l *plan.LoweredLayer, b, rows, keys, longest, groups int64, flags uint32, dst []op.Problem) ([]op.Problem, error) {
	at, err := o.RowFor("pytorch", "at")
	if err != nil {
		return dst, err
	}
	copies := func(n, bytes int64) {
		var p op.Problem
		p.Row = at
		p.Desc = dispatch.ProblemDesc{Kind: dispatch.ProblemElementwise, Shape: motif.Shape{M: n, N: bytes, K: bytes, Batch: 1, Flags: flags & motifs.FlagGraph}}
		dst = append(dst, p)
	}
	const bf16, index = 2, 4
	width, each := rows*int64(l.Shape.Heads)*int64(l.Shape.HeadDim), l.Shape.K == shapeflag.GathersEachGroup
	if each {
		copies(b, b*index) // the sort
	} else {
		copies(b*width, b*width*bf16)
	}
	upTo, end := lengths(float64(keys)/float64(b), float64(longest))
	for from := int64(0); from < b; {
		n := b / groups
		if from < b%groups*(n+1) {
			n++
		}
		u, v := float64(from)/float64(b), float64(from+n)/float64(b)
		k := max(int64(math.RoundToEven((upTo(v)-upTo(u))*float64(b)/float64(n))), rows)
		if each {
			copies(n*width, n*width*bf16)
			copies(n, n*index)
			copies(n, n*index)
		}
		var p op.Problem
		p.Row = o.Row(l)
		p.Desc = dispatch.ProblemDesc{Kind: dispatch.ProblemAttention, Shape: motif.Shape{
			Batch: n, M: rows, K: k, N: int64(l.Shape.HeadDim), Groups: int64(l.Shape.Heads)<<16 | int64(l.Shape.KVHeads),
			In: l.Shape.Dtype, Out: l.Shape.Dtype, Flags: flags, Wide: [3]int64{rows, max(int64(math.RoundToEven(end(v))), k), n}}}
		dst = append(dst, p)
		if each {
			copies(n*width, n*width*bf16)
		}
		from += n
	}
	if !each {
		copies(b*width, b*width*bf16)
	}
	return dst, nil
}

// lengths is a step's requests in order of their keys, by the share of them that comes before: upTo is the keys of that share
// over all the requests, at the keys of the one there. Their mean and their longest are the step's.
func lengths(mean, longest float64) (upTo, at func(float64) float64) {
	if longest > mean+mean {
		a := longest/mean - 1
		return func(x float64) float64 { return mean * math.Pow(x, a+1) }, func(x float64) float64 { return longest * math.Pow(x, a) }
	}
	over := max(longest-mean, 0)
	rise := over + over
	least := mean - over
	return func(x float64) float64 { return x * (least + over*x) }, func(x float64) float64 { return least + rise*x }
}

func mean(sum, n int64) int64 { return int64(math.RoundToEven(float64(sum) / float64(n))) }

// class: layers of one window, head dim and verify form share their context prices, those with a relative bias apart.
func class(l *plan.LoweredLayer) int {
	c := l.Shape.K<<60 | l.Shape.N<<44 | l.Shape.M<<36 | l.Shape.Window<<12 | l.Shape.HeadDim
	if l.Shape.Spread > 0 {
		c |= 1 << 38
	}
	return c
}

func init() {
	forward.RegisterRole(plan.RoleAttention, forward.Role{Context: context, Class: class})
}
