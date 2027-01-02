// Original to blis. EXPERIMENTAL (substrate/registry/experiments/invariance/DESIGN_R4.md §2, Layer 5).
// DeepSeek sparse attention's indexer over an uncompressed cache, read from SGLang v0.5.12
// python/sglang/srt/layers/attention/nsa/nsa_indexer.py (forward_cuda :1119-1349, _forward_cuda_k_only :756-796,
// _get_topk_paged :434-552, _get_topk_ragged :574-754).

package csa

import (
	"fmt"
	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan/shapeflag"
	"math"
	"math/bits"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/contracts/kernel"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/dispatch"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/facts"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif"
	mcsa "github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/csa"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/motifs"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/op"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/op/forward"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/op/forward/linear"
)

// The rows the indexer runs beside its entry's own (DeepGEMM's).
var (
	dsaCublas = Row{"cublas", "cublasLtMatmul[precompiled]"}
	dsaTopK   = Row{"vllm-csrc", "_C_stable_libtorch[other]"}
)

// dualStreamTokens is DUAL_STREAM_TOKEN_THRESHOLD.
const dualStreamTokens = 1024

// keyWords is a cached indexer key in 4-byte words: 128 fp8 elements and an fp32 scale.
const keyWords = 33

// Spans is what the sparse attention reads of a step's prefill requests: the new tokens, the sums over them of the rows
// each may read (its position) and of the rows it reads (at most k), the tokens past k with their positions' sum, the
// longest request, the requests' cached and new rows together, and Cells, the sum over the tokens of their request's whole length.
type Spans struct{ Tokens, Pairs, Read, Long, LongPairs, Longest, Rows, Cells int64 }

// add counts times requests of n new tokens after c computed ones, at top-k k.
func (g *Spans) add(k, c, n, times int64) {
	tri := func(a, b int64) int64 { return (b*(b+1) - a*(a+1)) / 2 } // the positions after a, through b
	end, cut := c+n, max(c, min(k, c+n))
	g.Tokens += times * n
	g.Pairs += times * tri(c, end)
	g.Read += times * (tri(c, cut) + (end-cut)*k)
	g.Long += times * (end - cut)
	g.LongPairs += times * tri(cut, end)
	g.Longest = max(g.Longest, end)
	g.Rows += times * end
	g.Cells += times * n * end
}

// addTotals counts requests stated by width totals, each a verify of w rows. Every sum is linear in a request's context where
// the contexts lie on one side of k, so requests at the mean context and one more at the next give the sums of the same
// requests listed.
func (g *Spans) addTotals(k int64, v *kernel.DecodeTotals, w int64) {
	n := int64(v.Count)
	if n <= 0 {
		return
	}
	computed := int64(v.Context) - n*w
	g.add(k, computed/n, w, n-computed%n)
	if r := computed % n; r > 0 {
		g.add(k, computed/n+1, w, r)
	}
	g.Longest = max(g.Longest, int64(v.Longest))
}

// SpansOf is the step's Spans at top-k k.
func SpansOf(s *op.Shape, k int64) Spans { return spansPast(s, k, 0) }

// spansPast is SpansOf over the requests that are no decode of at most width new tokens on a computed context (geometryAt).
func spansPast(s *op.Shape, k, width int64) Spans {
	var g Spans
	for _, r := range s.Prefill {
		if int64(r.Scheduled) > width || r.Computed == 0 {
			g.add(k, int64(r.Computed), int64(r.Scheduled), 1)
		}
	}
	if w := int64(s.Verifies.RowWidth()); w > width {
		g.addTotals(k, &s.Verifies, w)
	}
	return g
}

// Paged is the rows a step's paged logits and absorbed attention run, with their mean context, and the Spans of its prefills.
// A decode brings one row. A speculative verify brings its drafts and its last token, each a row of its own with its own
// length (metadata.get_seqlens_expanded); SGLang schedules no prefill beside verifies.
func Paged(s *op.Shape, k int64) (rows, ctx int64, sp Spans) {
	if n, w, listed := forward.VerifiesOf(s); n > 0 && listed == len(s.Prefill) {
		sum := int64(s.Verifies.Context)
		for _, r := range s.Prefill {
			sum += int64(r.Computed + r.Scheduled)
		}
		rows, ctx = n*w+int64(s.Decodes.Count), sum*w+int64(s.Decodes.Context)
	} else {
		rows, ctx, sp = int64(s.Decodes.Count), int64(s.Decodes.Context), SpansOf(s, k)
	}
	if rows > 0 {
		ctx = int64(math.RoundToEven(div(ctx, rows)))
	}
	return rows, ctx, sp
}

func meanOf(sum, n int64) int64 { return mcsa.Bits(div(sum, n)) }

// dsaIndexer (RoleDSAIndexer). Shape: Heads and HeadDim the indexer's, M the top-k, N the query latent width its query
// projection reads, K the hidden size, Format the query projection's weights, KVHeads the tokens one cached key pools
// (SGLang's kpool indexer, layers/attention/dsa/dsa_indexer_kpool.py@v0.5.22; at most 1: every token has a key), Window what the engine's release does (IndexSplitScale,
// IndexPagedTopK, IndexRaggedTopK, IndexPairedRows, IndexSplitKeys). A step that decodes runs the paged logits
// whatever the context; a prefill step whose requests all fit in the top-k only projects and stores its keys.
func dsaIndexer(o *forward.Lowerer, l *plan.LoweredLayer, s *op.Shape, dst []op.Problem) ([]op.Problem, error) {
	nh, hd, k, ql, h := int64(l.Shape.Heads), int64(l.Shape.HeadDim), int64(l.Shape.M), int64(l.Shape.N), int64(l.Shape.K)
	pool := max(int64(l.Shape.KVHeads), 1)
	if nh <= 0 || hd <= 0 || k <= 0 || ql <= 0 || h <= 0 {
		return dst, fmt.Errorf("layer 5 (operators): dsa indexer entry (layer %d): heads %d, head dim %d, top-k %d, query width %d, hidden %d", l.Layer, nh, hd, k, ql, h)
	}
	cb, err := row(o, dsaCublas)
	if err != nil {
		return dst, err
	}
	at, err := row(o, Aten)
	if err != nil {
		return dst, err
	}
	tk, err := row(o, dsaTopK)
	if err != nil {
		return dst, err
	}
	dg, err := o.RowFor(linear.DeepGEMMRow.Library, linear.DeepGEMMRow.Variant)
	if err != nil {
		return dst, err
	}
	g := attnGraph(l, s.Launch)
	bd, ctx, sp := Paged(s, k)
	t := max(o.Padded(&s.Counts), 1)
	dense := func(r facts.RowID, n, d int64) op.Problem {
		var p op.Problem
		p.Row = r
		p.Desc = dispatch.ProblemDesc{Kind: dispatch.ProblemGEMM, Shape: motif.Shape{M: t, N: n, K: d, In: plan.DtypeBF16, Out: plan.DtypeBF16, Flags: g}}
		return p
	}
	hadamard := int64(bits.Len64(uint64(hd)) - 1) // additions an element takes in a fast transform of length hd
	// A captured step of few tokens makes its keys on the auxiliary stream while its queries run (enable_dual_stream), and
	// the pool's gate on a third (dsa_indexer_kpool.py compress_gate_stream).
	var keys, gate uint8
	if motifs.Graph(&motif.Shape{Flags: g}) != 0 && t <= dualStreamTokens {
		keys, gate = 1, 2
	}
	part := l.Shape.Window & shapeflag.IndexPart >> shapeflag.IndexPartShift
	runs := func(p int) bool { return part == 0 || part == p }
	on := func(lane uint8, ps ...op.Problem) {
		for i := range ps {
			ps[i].Stream = lane
		}
		dst = append(dst, ps...)
	}
	// The key: its projection, its layer norm, its Hadamard rotation (rotate_activation), its quantization with the cache write.
	if runs(shapeflag.IndexProjections) {
		on(keys, dense(cb, hd, h), ew(at, t*hd, t*hd*bf16, t*hd*bf16, 1, 0, g))
	}
	if pool > 1 {
		// The pool's gate, a score per key element, and its softmax-weighted sum with the pool's earlier tokens, which the
		// kernel that quantizes and writes the key takes (kpool_fp8_index.py).
		on(gate, dense(cb, hd, h))
		on(keys, ew(at, t*hd, 2*2*t*hd*bf16, t*keyWords*fp32/pool, 5, 1, g))
	} else {
		if runs(shapeflag.IndexRotations) {
			on(keys, ew(at, t*hd, t*hd*bf16, t*hd*bf16, hadamard, 0, g))
		}
		if runs(shapeflag.IndexStore) {
			on(keys, ew(at, t*hd, t*hd*bf16, t*keyWords*fp32, 1, 0, g))
		}
	}
	if bd == 0 && sp.Longest <= k {
		return dst, nil
	}
	switch {
	case !runs(shapeflag.IndexProjections):
	case l.Shape.Format == linear.FP8Block128:
		if dst, err = linear.FP8GEMM(o, linear.FP8Row(o), t, nh*hd, ql, g, dst); err != nil {
			return dst, err
		}
	default:
		dst = append(dst, dense(cb, nh*hd, ql))
	}
	// The head weights (_project_and_scale_head_gates): their projection and its scale. A pooled index has no rotary embedding
	// and casts the projection's input to fp32; without a pool the rotary embedding turns queries and keys in one launch.
	if pool > 1 {
		dst = append(dst, ew(at, t*h, t*h*bf16, t*h*fp32, 0, 0, g))
	} else if runs(shapeflag.IndexRotations) {
		dst = append(dst, ew(at, t*(nh+1)*hd, t*(nh+1)*hd*bf16, t*(nh+1)*hd*bf16, 3, 0, g))
	}
	if runs(shapeflag.IndexProjections) {
		dst = append(dst, dense(cb, nh, h), ew(at, t*nh, t*nh*fp32, t*nh*fp32, 1, 0, g))
	}
	if runs(shapeflag.IndexRotations) {
		dst = append(dst, ew(at, t*nh*hd, t*nh*hd*bf16, t*nh*hd*bf16, hadamard, 0, g)) // the queries' rotation
	}
	if runs(shapeflag.IndexStore) {
		dst = append(dst, ew(at, t*nh*hd, t*nh*hd*bf16, t*nh*keyWords*fp32, 1, 0, g)) // the queries' quantization (act_quant)
	}
	if !runs(shapeflag.IndexScores) {
		return dst, nil
	}
	dst = append(dst, ew(at, t*nh, 2*t*nh*fp32, t*nh*fp32, 1, 0, g)) // _apply_q_scale_and_softmax_scale
	if l.Shape.Window&shapeflag.IndexSplitScale != 0 {
		dst = append(dst, ew(at, t*nh, t*nh*fp32, t*nh*fp32, 1, 0, g))
	}
	if bd > 0 {
		length := max(ctx/pool, 1)
		paged := motif.Shape{M: bd, N: nh, K: hd, Batch: length, Flags: g}
		if reqs := requests(s); l.Shape.Window&shapeflag.IndexPairedRows != 0 && reqs < bd {
			paged.Groups = reqs
			paged.Flags |= mcsa.FlagPairedRows
		}
		if l.Shape.Window&shapeflag.IndexSplitKeys != 0 {
			paged.Flags |= mcsa.FlagSplitKeys
		}
		dst = append(dst, tagged(dg, dispatch.ProblemAttention, mcsa.KernelMQAPaged, paged))
		if ctx > k {
			switch {
			case l.Shape.Window&shapeflag.IndexPagedTopK == 0:
				dst = append(dst, tagged(tk, dispatch.ProblemReduction, mcsa.KernelFastTopK, motif.Shape{M: bd, N: k / pool, Batch: mcsa.Bits(div(length, 1)), Flags: g}))
			case bd <= topkClusters:
				dst = append(dst, tagged(tk, dispatch.ProblemReduction, mcsa.KernelTopKCoop, motif.Shape{M: bd, N: k / pool, K: length, Batch: coopWide, Flags: g}))
			default:
				dst = append(dst, tagged(tk, dispatch.ProblemReduction, mcsa.KernelTopKPerRow, motif.Shape{M: bd, N: k / pool, Batch: mcsa.Bits(div(length, 1)), Flags: g}))
			}
		}
	}
	if sp.Tokens > 0 {
		words := sp.Rows * keyWords / pool
		dst = append(dst,
			ew(at, words, words*fp32, words*fp32, 1, 0, g), // the cached keys gathered from their pages
			tagged(dg, dispatch.ProblemAttention, mcsa.KernelMQARagged, motif.Shape{M: sp.Tokens, N: nh, K: hd,
				Batch: meanOf(sp.Pairs, sp.Tokens*pool), Groups: mcsa.Bits(div(sp.Rows, pool)), Flags: g}))
		if sp.Long > 0 {
			pick := mcsa.KernelFastTopK
			if l.Shape.Window&shapeflag.IndexRaggedTopK != 0 {
				pick = mcsa.KernelTopKPerRow
			}
			dst = append(dst, tagged(tk, dispatch.ProblemReduction, pick, motif.Shape{M: sp.Long, N: k / pool, Batch: meanOf(sp.LongPairs, sp.Long*pool), Flags: g}))
		}
		// The result's fill and the copy of the chosen rows into it (_get_topk_ragged topk_result).
		dst = append(dst, ew(at, sp.Tokens*k, 0, sp.Tokens*k*fp32, 1, 0, g), ew(at, sp.Tokens*k, sp.Tokens*k*fp32, sp.Tokens*k*fp32, 1, 0, g))
	}
	return dst, nil
}

// dsaKey: the padded tokens, the paged rows and their mean context, the prefill's Spans, and the rows' requests.
func dsaKey(o *forward.Lowerer, _ *plan.LoweredLayer, s *op.Shape) (op.ContextKey, bool) {
	bd, ctx, sp := Paged(s, dsaTop(o))
	return op.ContextKey{o.Padded(&s.Counts), bd, ctx, sp.Tokens, sp.Pairs, sp.Long, sp.LongPairs, sp.Longest, sp.Rows, requests(s)}, true
}

// indexer is the plan's first sparse attention index, one shape for the model.
func indexer(o *forward.Lowerer) plan.PrimitiveShape {
	for i := range o.Plan.Forward {
		if o.Plan.Forward[i].Role == plan.RoleDSAIndexer {
			return o.Plan.Forward[i].Shape
		}
	}
	return plan.PrimitiveShape{}
}

// dsaTop is the plan's top-k.
func dsaTop(o *forward.Lowerer) int64 { return int64(indexer(o).M) }

// PoolOf is the tokens one cached key of the plan's index pools, at least 1.
func PoolOf(o *forward.Lowerer) int64 { return max(int64(indexer(o).KVHeads), 1) }

func init() {
	forward.RegisterRole(plan.RoleDSAIndexer, forward.Role{Context: dsaIndexer, Class: classOf, Key: dsaKey})
}
