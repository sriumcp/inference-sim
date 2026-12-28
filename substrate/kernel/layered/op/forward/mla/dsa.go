// Original to blis. EXPERIMENTAL (substrate/registry/experiments/invariance/DESIGN_R4.md §2, Layer 5).

package mla

import (
	"math"

	"fmt"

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
// to the kernel as a request of its own, unless it is eager and every request's rows are few enough to attend whole
// (set_nsa_prefill_impl :2200-2232), which runs multi-head on the generated prefill kernel. On compute capability 9
// over a bf16 cache (:1741-1746 of server_args.py) a decode runs FlashAttention over the chosen rows (_forward_fa3), on 10
// where the launch names it the generated kernel, and a
// prefill FlashMLA's sparse kernel (_forward_flashmla_sparse), unless it attends whole (_forward_standard_mha).
//
// On SGLang's TileLang kernel (dsa_backend.py _forward_tilelang@c4af57ff) decodes, verifies and prefills all run it, on
// the queries joined with their empty rotary part, and on an index list filled up to whole blocks: a pooled index adds the
// pool's unfinished tokens to the chosen rows. An eager prefill whose requests are all few enough attends whole, as above; a
// captured one never does (set_dsa_prefill_impl forces it off: a replayed graph cannot branch on the lengths).
func sparse(o *forward.Lowerer, l *plan.LoweredLayer, s *op.Shape, dst []op.Problem) ([]op.Problem, error) {
	g, err := geometry(l)
	if err != nil {
		return dst, err
	}
	generated, tile := o.Stands(l, TRTRow.Library, TRTRow.Variant), o.Stands(l, TileLang[0], TileLang[1])
	bd, mean, sp := csa.Paged(s, g.reorder)
	// A captured prefill never attends whole: its graph cannot branch on the lengths.
	whole := s.Launch != plan.LaunchPiecewise && (!generated && !tile || bd == 0 && s.Launch == plan.LaunchEager)
	if whole && sp.Tokens > 0 && sp.Longest <= g.reorder && l.Shape.Format.PayloadBits > 0 {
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
	if tile {
		if dst, err = tileLang(o, l, g, bd, mean, &sp, gf, dst); err != nil {
			return dst, err
		}
		return append(dst, bmm(cb, t, g.vd, g.lat, g.hl, gf)), nil
	}
	if bd > 0 {
		ctx := min(mean, g.reorder)
		dst = append(dst, attn(o.Row(l), motif.Shape{Batch: bd, M: 1, K: ctx, N: g.lat, Groups: g.hl<<16 | 1, In: l.Shape.Dtype,
			Flags: gf | mm.FlagAbsorbed | uint32(g.rope)<<mm.DimShift, Wide: [3]int64{bd * ctx}}))
	}
	_, split := o.RowOK(FlashMLA[0], FlashMLA[1])
	if read := float64(sp.Read) / float64(max(sp.Tokens, 1)); sp.Tokens > 0 && generated && !split {
		dst = append(dst, attn(o.Row(l), motif.Shape{Batch: sp.Tokens, M: 1, K: int64(math.Ceil(read)), N: g.lat, Groups: g.hl<<16 | 1,
			In: l.Shape.Dtype, Flags: gf | mm.FlagAbsorbed | uint32(g.rope)<<mm.DimShift, Wide: [3]int64{sp.Rows}}))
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

// TileLang is SGLang's own sparse latent attention, and tileLangBlock the columns its index list is filled up to.
var TileLang = [2]string{"sglang", "dsa.tilelang[jit]"}

const tileLangBlock = 64

// tileLang is the launches between the queries' product and the output's on the TileLang row: the queries' join, the index
// list's padding and the attention of the step's paged rows and of its prefills. Rows of one request are taken to choose
// rows of the cache of their own, as many as the cache has.
func tileLang(o *forward.Lowerer, l *plan.LoweredLayer, g geom, bd, mean int64, sp *csa.Spans, gf uint32, dst []op.Problem) ([]op.Problem, error) {
	if g.rope != 0 {
		return dst, fmt.Errorf("layer 5 (operators): sparse attention entry (layer %d): TileLang's kernel is lowered without a rotary part, not with %d", l.Layer, g.rope)
	}
	at, err := rowOf(o, Aten)
	if err != nil {
		return dst, err
	}
	listed := g.reorder + csa.PoolOf(o) - 1
	cols := (listed + tileLangBlock - 1) / tileLangBlock * tileLangBlock
	run := func(t int64, distinct float64) {
		q := t * g.hl * g.lat
		dst = append(dst, ew(at, q, q*bf16, q*bf16, ccCopy, 0, gf))
		if cols != listed {
			dst = append(dst, ew(at, t*cols, t*listed*indexBytes, t*cols*indexBytes, ccCopy, 0, gf))
		}
		dst = append(dst, chosen(o.Row(l), dispatch.ProblemAttention, mcsa.KernelTileLangSparse,
			motif.Shape{M: t, N: g.hl, K: g.lat, Groups: cols, Batch: mcsa.Bits(distinct), Flags: gf}))
	}
	if bd > 0 {
		run(bd, float64(bd*max(min(mean, listed), 1)))
	}
	if sp.Tokens > 0 {
		run(sp.Tokens, float64(max(min(sp.Read, sp.Rows), 1)))
	}
	return dst, nil
}

const indexBytes = 4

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
func sparseKey(o *forward.Lowerer, l *plan.LoweredLayer, s *op.Shape) (op.ContextKey, bool) {
	k := int64(l.Shape.Window)
	bd, ctx, sp := csa.Paged(s, k)
	key := op.ContextKey{bd, min(ctx, k), sp.Tokens, sp.Read, 0, sp.Rows} // a prefill reads no row of the cache twice from memory
	if sp.Tokens > 0 && sp.Longest <= k {                                 // whole rows: the requests' mean shape, and the padding of the step's tokens
		key[4], key[6] = int64(len(s.Prefill)), 1
	}
	return key, true
}

func init() {
	forward.RegisterRole(plan.RoleDSAAttention, forward.Role{Context: sparse, Class: class, Key: sparseKey})
}
