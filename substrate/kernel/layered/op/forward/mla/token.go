// Original to blis. EXPERIMENTAL (substrate/registry/experiments/invariance/DESIGN_R4.md §2, Layer 5).
// The attention over the rows csa's token index chose, as vLLM 3b3ffc97 runs it
// (vllm/models/deepseek_v32/attention.py:535-752 _sparse_indexer_and_attn, vllm/model_executor/layers/mla.py forward,
// vllm/model_executor/layers/attention/sparse_mla_attention.py forward_mqa,
// vllm/v1/attention/backends/mla/{flashmla,flashattn_mla,flashinfer_mla}_sparse.py, flashinfer_mla_sparse_sm90.py, vllm/v1/attention/ops/shardq.py).

package mla

import (
	"fmt"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan/shapeflag"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/dispatch"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/facts"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif"
	mcoll "github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/coll"
	mcsa "github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/csa"
	mm "github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/mla"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/motifs"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/op"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/op/forward"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/op/forward/csa"
)

const ccQuant = 4 // operations of an element's scaling and conversion to fp8

// VLLMFA3 is FlashAttention 3 as vLLM builds it.
var VLLMFA3 = [2]string{"vllm-flash-attn", "_vllm_fa3_C.fwd"}

// tokenRows is one call of the sparse kernel: its rows with the query heads they bring to this rank, the cached rows they
// read in all, and how many different ones they can choose among.
type tokenRows struct{ rows, heads, read, distinct int64 }

// tokenAttention (plan.RoleTokenAttention) is a layer's attention between its queries' preparation and its output projection:
// the absorbed queries, the kernel and the values' projection. Shape as RoleMLAAttention, but Window the top-k, Format
// kv_b_proj's and Experts shapeflag's TokenRanks and bits; row FlashMLA's, FlashAttention 3's or FlashInfer's.
//
// Decodes and long prompts alike hand the kernel one row a token over the rows chosen for it. FlashMLA's fp8 kernel walks
// the whole list, the places left empty included ("V3.2 does not support dynamic topk length" on SM90), and pads the heads
// to 64 or 128. FlashAttention 3 reads the rows that count (seqused_k). FlashInfer's two kernels take the chosen rows as pages
// of one row: on compute capability 9 packed into one list for the works its host planned (TokenPlanned), on 10 the generated
// one, whose queries a launch turns to fp8 first.
//
// Where the ranks split a step's long prompts (csa.TokenStep.Splits), each rank sends every other the queries of its heads,
// attends its own tokens with every head, and sends the outputs back; the decodes stay split by heads, in a call of their
// own. Prompts that all fit in the top-k attend whole, through the dense latent path, beside the decodes' call.
//
// Rows of one request are taken to choose cached rows of their own, as many as the request has.
func tokenAttention(o *forward.Lowerer, l *plan.LoweredLayer, s *op.Shape, dst []op.Problem) ([]op.Problem, error) {
	g, err := geometry(l)
	if err != nil {
		return dst, err
	}
	cb, err := rowOf(o, Cublas)
	if err != nil {
		return dst, err
	}
	at, err := rowOf(o, Aten)
	if err != nil {
		return dst, err
	}
	var full, piece uint32 // whether the break's launches, and those the pieces around it hold, replay a graph
	if !l.Eager {
		if s.Launch == plan.LaunchGraph {
			full = motifs.FlagGraph
		}
		if s.Launch != plan.LaunchEager {
			piece = motifs.FlagGraph
		}
	}
	ranks := int64(l.Shape.Experts & shapeflag.TokenRanks)
	t := csa.TokenStepOf(o, s, g.reorder)
	d, p, whole := &t.Decode, &t.Prompt, t.Whole(g.reorder)
	sparse := d.Tokens
	if !whole {
		sparse += p.Tokens
	}
	// A captured piece absorbs every token's query, whatever the break does with it (_should_prepare_mqa_query).
	// Beside prompts that attend whole, the decodes' are absorbed in the break.
	if piece != 0 && whole {
		dst = append(dst, bmm(cb, d.Tokens+p.Tokens, g.lat, g.nope, g.hl, piece))
		piece = full
	}
	if sparse > 0 {
		dst = append(dst, bmm(cb, sparse, g.lat, g.nope, g.hl, piece))
	}
	qk := g.lat + g.rope
	call := func(c tokenRows) {
		if err == nil {
			dst, err = tokenKernel(o, l, g, c, p.Tokens == 0, full, dst)
		}
	}
	planned := l.Shape.Experts&shapeflag.TokenPlanned != 0
	generated := !planned && o.Stands(l, TRTRow.Library, TRTRow.Variant)
	queries := plan.DtypeBF16
	if generated && l.Shape.Dtype == plan.DtypeFP8 && sparse > 0 { // _decode_concat_quant_fp8_op
		tr, err := o.RowFor(csa.Triton.Library, csa.Triton.Variant)
		if err != nil {
			return dst, err
		}
		q := sparse * g.hl * qk
		queries = plan.DtypeFP8
		dst = append(dst, ew(tr, q, q*bf16, q, ccQuant, 0, full))
	}
	mean := func(r *csa.Spans) tokenRows {
		return tokenRows{rows: r.Tokens, heads: g.hl, read: r.Read, distinct: min(r.Read, r.Rows)}
	}
	switch {
	case t.Splits(ranks, g.reorder):
		own := csa.Share(p.Tokens, ranks)
		if q := sparse * g.hl * qk; g.rope > 0 {
			dst = append(dst, ew(at, q, q*bf16, q*bf16, ccCopy, 0, full)) // the queries' two parts joined
		}
		if dst, err = push(o, dst, own, g.hl*qk, ranks, queries, full); err != nil {
			return dst, err
		}
		if d.Tokens > 0 {
			call(mean(d))
		}
		read := csa.Share(p.Read, ranks)
		call(tokenRows{rows: own, heads: g.hl * ranks, read: read, distinct: min(read, p.Rows)})
		if err != nil {
			return dst, err
		}
		if dst, err = push(o, dst, own, g.hl*g.lat, ranks, plan.DtypeBF16, full); err != nil {
			return dst, err
		}
		if n := d.Tokens * g.hl * g.lat; n > 0 {
			dst = append(dst, ew(at, n, n*bf16, n*bf16, ccCopy, 0, full))
		}
	case sparse > 0:
		c := mean(d)
		if !whole {
			c.rows, c.read, c.distinct = c.rows+p.Tokens, c.read+p.Read, c.distinct+min(p.Read, p.Rows)
		}
		if _, flash := flashMLA(o, l); flash {
			q := sparse * g.hl * qk
			dst = append(dst, ew(at, q, q*bf16, q*bf16, ccCopy, 0, full)) // concat_mla_q
		}
		call(c)
	}
	if err != nil {
		return dst, err
	}
	if sparse > 0 {
		dst = append(dst, bmm(cb, sparse, g.vd, g.lat, g.hl, full))
	}
	if !whole {
		return dst, nil
	}
	prompts := op.Shape{Counts: s.Counts, DecodeThreshold: s.DecodeThreshold}
	prompts.Launch = plan.LaunchEager
	width := int64(max(o.Plan.Drafts.Chain, 0) + 1)
	for _, r := range s.Prefill {
		if int64(r.Scheduled) > width || r.Computed == 0 {
			prompts.Prefill = append(prompts.Prefill, r)
		}
	}
	return attention(o, l, &prompts, true, dst)
}

// flashMLA is FlashMLA's row where l names it.
func flashMLA(o *forward.Lowerer, l *plan.LoweredLayer) (facts.RowID, bool) {
	return o.Row(l), o.Stands(l, FlashMLA[0], FlashMLA[1])
}

// tokenKernel is one call c of the sparse kernel, after the launch that turns the chosen rows into cache rows. In a step that
// only decodes, a layer that reads an earlier one's choice finds them turned (SparseMLAIndexGroup).
func tokenKernel(o *forward.Lowerer, l *plan.LoweredLayer, g geom, c tokenRows, decodes bool, gf uint32, dst []op.Problem) ([]op.Problem, error) {
	tr, err := o.RowFor(csa.Triton.Library, csa.Triton.Variant)
	if err != nil {
		return dst, err
	}
	at, err := rowOf(o, Aten)
	if err != nil {
		return dst, err
	}
	remaps := !decodes || l.Shape.Experts&shapeflag.TokenRemapped == 0
	if remaps {
		dst = append(dst, chosen(tr, dispatch.ProblemElementwise, mcsa.KernelConvertIndex, motif.Shape{M: c.rows, N: g.reorder, Flags: gf}))
	}
	qk := g.lat + g.rope
	mean := max(motifs.Cdiv(c.read, c.rows), 1)
	switch {
	case l.Shape.Experts&shapeflag.TokenPlanned != 0:
		if l.Shape.Dtype != plan.DtypeBF16 {
			return dst, fmt.Errorf("layer 5 (operators): token attention entry (layer %d): FlashInfer's planned kernel is lowered over a bf16 cache, not %s", l.Layer, l.Shape.Dtype)
		}
		listed := c.rows * mean
		return append(dst, ew(tr, listed, listed*indexBytes, listed*indexBytes, 1, 0, gf), // _pack_topk_indices
			chosen(o.Row(l), dispatch.ProblemAttention, mcsa.KernelPlannedMLA, motif.Shape{M: c.rows, N: mean, K: qk, Groups: c.heads, Batch: qk * bf16,
				Coll: motif.Collective{Bytes: c.distinct}, Flags: gf})), nil
	case o.Stands(l, TRTRow.Library, TRTRow.Variant):
		return append(dst, attn(o.Row(l), motif.Shape{Batch: c.rows, M: 1, K: mean, N: g.lat, Groups: c.heads<<16 | 1,
			In: l.Shape.Dtype, Flags: gf | mm.FlagAbsorbed | uint32(g.rope)<<mm.DimShift, Wide: [3]int64{c.distinct}})), nil
	}
	fm, flash := flashMLA(o, l)
	if !flash {
		return append(dst, attn(o.Row(l), motif.Shape{Batch: c.rows, M: 1, K: mean, N: g.lat, Groups: c.heads<<16 | 1,
			In: l.Shape.Dtype, Flags: gf | mm.FlagAbsorbed | mm.FlagSplitCap | uint32(g.rope)<<mm.DimShift, Wide: [3]int64{c.distinct}})), nil
	}
	if l.Shape.Dtype != plan.DtypeFP8 {
		return dst, fmt.Errorf("layer 5 (operators): token attention entry (layer %d): FlashMLA's row reads an fp8 cache, not %s", l.Layer, l.Shape.Dtype)
	}
	heads := int64(flashMLAHeads)
	if c.heads > heads {
		heads = 2 * flashMLAHeads
	}
	if c.heads < heads { // new_zeros, then the copy of the heads there are
		part := c.rows * c.heads * qk
		dst = append(dst, ew(at, c.rows*heads*qk, 0, c.rows*heads*qk*bf16, 0, 0, gf), ew(at, part, part*bf16, part*bf16, ccCopy, 0, gf))
	}
	return append(dst, chosen(fm, dispatch.ProblemAttention, mcsa.KernelFMLADecode, motif.Shape{M: c.rows, N: g.reorder, K: qk, Groups: heads,
		Batch: FP8Record(g.lat, g.rope), Coll: motif.Collective{Bytes: c.distinct}, Flags: gf})), nil
}

// FP8Record is a cached token's bytes in vLLM's fp8_ds_mla: the latent row in fp8, an fp32 scale for every 128 of it, and the
// rotary part in bf16 (656 at 512 and 64).
func FP8Record(lat, rope int64) int64 { return lat + lat/128*4 + rope*bf16 }

// push is one exchange of rows' parts of width elements of type d between ranks ranks.
func push(o *forward.Lowerer, dst []op.Problem, rows, width, ranks int64, d plan.Dtype, gf uint32) ([]op.Problem, error) {
	tr, err := o.RowFor(csa.Triton.Library, csa.Triton.Variant)
	if err != nil {
		return dst, err
	}
	var x op.Problem
	x.Row = tr
	elem := bf16
	if d == plan.DtypeFP8 {
		elem = 1
	}
	x.Desc = dispatch.ProblemDesc{Kind: dispatch.ProblemCollective, Shape: motif.Shape{M: rows, N: width, In: d, Out: d,
		Flags: gf | mcoll.FlagTokenPush, Coll: motif.Collective{Group: int32(ranks), Bytes: rows * ranks * width * elem}}}
	return append(dst, x), nil
}

// tokenKey is what tokenAttention reads of a step.
func tokenKey(o *forward.Lowerer, l *plan.LoweredLayer, s *op.Shape) (op.ContextKey, bool) {
	t := csa.TokenStepOf(o, s, int64(l.Shape.Window))
	return op.ContextKey{t.Decode.Tokens, t.Decode.Read, t.Decode.Rows, t.Prompt.Tokens, t.Prompt.Read, t.Prompt.Rows, t.Prompt.Longest, t.Prompts}, true
}

func init() {
	forward.RegisterRole(plan.RoleTokenAttention, forward.Role{Context: tokenAttention, Class: csa.ClassOf, Key: tokenKey})
}
