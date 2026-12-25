// Original to blis. EXPERIMENTAL (substrate/registry/experiments/invariance/DESIGN_R4.md §2, Layer 5).

package mla

import (
	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/dispatch"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/facts"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif"
	mcsa "github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/csa"
	mm "github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/mla"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/motifs"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/op"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/op/forward"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/op/forward/csa"
)

// sparse is plan.RoleDSAAttention: the latent attention that reads at most Shape.Window chosen cache rows a token.
//
// On FlashInfer's generated kernel (SGLang v0.5.12 nsa_backend.py _forward_trtllm :2052-2176) a prefill hands every token
// to the kernel as a request of its own, so no row runs multi-head and nothing is concatenated. On compute capability 9
// over a bf16 cache (:1741-1746 of server_args.py) a decode runs FlashAttention over the chosen rows (_forward_fa3) and a
// prefill FlashMLA's sparse kernel (_forward_flashmla_sparse), unless every request's rows are few enough to attend whole,
// which runs multi-head (set_nsa_prefill_impl, _forward_standard_mha).
func sparse(o *forward.Lowerer, l *plan.LoweredLayer, s *op.Shape, dst []op.Problem) ([]op.Problem, error) {
	g, err := geometry(l)
	if err != nil {
		return dst, err
	}
	generated := o.Stands(l, TRTRow.Library, TRTRow.Variant)
	bd, mean, sp := csa.Paged(s, g.reorder)
	if !generated && sp.Tokens > 0 && sp.Longest <= g.reorder && l.Shape.Format.PayloadBits > 0 {
		return attention(o, l, s, true, dst)
	}
	cb, err := rowOf(o, Cublas)
	if err != nil {
		return dst, err
	}
	var gf uint32
	if !l.Eager && s.Launch == plan.LaunchGraph {
		gf = motifs.FlagGraph
	}
	t := bd + sp.Tokens
	dst = append(dst, bmm(cb, t, g.lat, g.nope, g.hl, gf))
	if bd > 0 {
		ctx := min(mean, g.reorder)
		dst = append(dst, attn(o.Row(l), motif.Shape{Batch: bd, M: 1, K: ctx, N: g.lat, Groups: g.hl<<16 | 1, In: l.Shape.Dtype,
			Flags: gf | mm.FlagAbsorbed | uint32(g.rope)<<mm.DimShift}))
	}
	if read := float64(sp.Read) / float64(max(sp.Tokens, 1)); sp.Tokens > 0 && generated {
		dst = append(dst, chosen(o.Row(l), dispatch.ProblemReduction, mcsa.KernelTRTSparse,
			motif.Shape{M: sp.Tokens, N: g.hl, Batch: mcsa.Bits(read), Flags: gf}))
	} else if sp.Tokens > 0 {
		fm, err := rowOf(o, FlashMLA)
		if err != nil {
			return dst, err
		}
		at, err := rowOf(o, Aten)
		if err != nil {
			return dst, err
		}
		// The queries' parts joined, and copied into the heads the kernel takes; every token walks the whole list, whose
		// unused places are masked.
		qk, heads := g.lat+g.rope, (g.hl+flashMLAHeads-1)/flashMLAHeads*flashMLAHeads
		q := t * g.hl * qk
		dst = append(dst, ew(at, q, q*bf16, q*bf16, ccCopy, 0, gf))
		if heads != g.hl {
			dst = append(dst, ew(at, t*heads*qk, q*bf16, (t*heads*qk+q)*bf16, ccCopy, 0, gf))
		}
		dst = append(dst, chosen(fm, dispatch.ProblemAttention, mcsa.KernelFMLAPrefill, motif.Shape{M: 1, N: sp.Tokens, K: qk, Groups: heads,
			Batch: mcsa.Bits(float64(g.reorder)), Coll: motif.Collective{Bytes: mcsa.Bits(read)}, Flags: gf}))
	}
	return append(dst, bmm(cb, t, g.vd, g.lat, g.hl, gf)), nil
}

// FlashMLA's row, and the multiple of heads its SM90 kernels take.
var FlashMLA = [2]string{csa.FlashMLA.Library, csa.FlashMLA.Variant}

const flashMLAHeads = 64

func chosen(row facts.RowID, kind dispatch.ProblemKind, k facts.KernelID, s motif.Shape) op.Problem {
	var p op.Problem
	p.Row = row
	s.Flags |= mcsa.Tag(k)
	p.Desc = dispatch.ProblemDesc{Kind: kind, Shape: s}
	return p
}

// sparseKey is what sparse reads of a step.
func sparseKey(_ *forward.Lowerer, l *plan.LoweredLayer, s *op.Shape) (op.ContextKey, bool) {
	k := int64(l.Shape.Window)
	bd, ctx, sp := csa.Paged(s, k)
	key := op.ContextKey{bd, min(ctx, k), sp.Tokens, sp.Read}
	if sp.Tokens > 0 && sp.Longest <= k { // whole rows: the requests' mean shape, and the padding of the step's tokens
		key[4], key[5], key[6] = int64(len(s.Prefill)), sp.Rows, 1
	}
	return key, true
}

func init() {
	forward.RegisterRole(plan.RoleDSAAttention, forward.Role{Context: sparse, Class: class, Key: sparseKey})
}
