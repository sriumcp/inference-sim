// Original to blis. EXPERIMENTAL (substrate/registry/experiments/invariance/DESIGN_R4.md §2, Layer 5).

package mla

import (
	"fmt"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/dispatch"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif"
	mcsa "github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/csa"
	mm "github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/mla"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/motifs"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/op"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/op/forward"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/op/forward/csa"
)

// sparse is plan.RoleDSAAttention: the latent attention that reads at most Shape.Window chosen cache rows a token, on
// FlashInfer's generated kernel (SGLang v0.5.12 nsa_backend.py _forward_trtllm :2052-2176). A prefill hands every token to
// the kernel as a request of its own, so no row runs multi-head and nothing is concatenated.
func sparse(o *forward.Lowerer, l *plan.LoweredLayer, s *op.Shape, dst []op.Problem) ([]op.Problem, error) {
	g, err := geometry(l)
	if err != nil {
		return dst, err
	}
	if !o.Stands(l, TRTRow.Library, TRTRow.Variant) {
		return dst, fmt.Errorf("layer 5 (operators): dsa attention entry (layer %d) runs on %s %s; only FlashInfer's generated kernel is lowered",
			l.Layer, l.KernelImpl.Library, l.KernelImpl.Variant)
	}
	cb, err := rowOf(o, Cublas)
	if err != nil {
		return dst, err
	}
	var gf uint32
	if !l.Eager && s.Launch == plan.LaunchGraph {
		gf = motifs.FlagGraph
	}
	bd, sp := int64(s.Decodes.Count), csa.SpansOf(s, g.reorder)
	t := bd + sp.Tokens
	dst = append(dst, bmm(cb, t, g.lat, g.nope, g.hl, gf))
	if bd > 0 {
		ctx := min(roundEven(s.Decodes.Context, bd), g.reorder)
		dst = append(dst, attn(o.Row(l), motif.Shape{Batch: bd, M: 1, K: ctx, N: g.lat, Groups: g.hl<<16 | 1, In: l.Shape.Dtype,
			Flags: gf | mm.FlagAbsorbed | uint32(g.rope)<<mm.DimShift}))
	}
	if sp.Tokens > 0 {
		var p op.Problem
		p.Row = o.Row(l)
		p.Desc = dispatch.ProblemDesc{Kind: dispatch.ProblemReduction, Shape: motif.Shape{M: sp.Tokens, N: g.hl,
			Batch: mcsa.Bits(float64(sp.Read) / float64(sp.Tokens)), Flags: gf | mcsa.Tag(mcsa.KernelTRTSparse)}}
		dst = append(dst, p)
	}
	return append(dst, bmm(cb, t, g.vd, g.lat, g.hl, gf)), nil
}

// sparseKey is what sparse reads of a step.
func sparseKey(_ *forward.Lowerer, l *plan.LoweredLayer, s *op.Shape) (op.ContextKey, bool) {
	bd, ctx, k := int64(s.Decodes.Count), int64(0), int64(l.Shape.Window)
	if bd > 0 {
		ctx = min(roundEven(s.Decodes.Context, bd), k)
	}
	sp := csa.SpansOf(s, k)
	return op.ContextKey{bd, ctx, sp.Tokens, sp.Read}, true
}

func init() {
	forward.RegisterRole(plan.RoleDSAAttention, forward.Role{Context: sparse, Class: class, Key: sparseKey})
}
