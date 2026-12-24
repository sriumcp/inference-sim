// Original to blis. EXPERIMENTAL (substrate/registry/experiments/invariance/DESIGN_R4.md §2, Layer 5).
// DeepSeek sparse attention's indexer over an uncompressed cache, read from SGLang v0.5.12
// python/sglang/srt/layers/attention/nsa/nsa_indexer.py (forward_cuda :1119-1349, _forward_cuda_k_only :756-796,
// _get_topk_paged :434-552, _get_topk_ragged :574-754).

package csa

import (
	"fmt"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/dispatch"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/facts"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif"
	mcsa "github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/csa"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/op"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/op/forward"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/op/forward/linear"
)

// The rows the indexer runs beside its entry's own (DeepGEMM's).
var (
	dsaCublas = Row{"cublas", "cublasLtMatmul[precompiled]"}
	dsaTopK   = Row{"vllm-csrc", "_C_stable_libtorch[other]"}
)

// keyWords is a cached indexer key in 4-byte words: 128 fp8 elements and an fp32 scale.
const keyWords = 33

// Spans is what the sparse attention reads of a step's prefill requests: the new tokens, the sums over them of the rows
// each may read (its position) and of the rows it reads (at most k), the tokens past k with their positions' sum, the
// longest request, and the requests' cached and new rows together.
type Spans struct{ Tokens, Pairs, Read, Long, LongPairs, Longest, Rows int64 }

// SpansOf is the step's Spans at top-k k.
func SpansOf(s *op.Shape, k int64) Spans {
	var g Spans
	tri := func(a, b int64) int64 { return (b*(b+1) - a*(a+1)) / 2 } // the positions after a, through b
	add := func(c, n, times int64) {
		end, cut := c+n, max(c, min(k, c+n))
		g.Tokens += times * n
		g.Pairs += times * tri(c, end)
		g.Read += times * (tri(c, cut) + (end-cut)*k)
		g.Long += times * (end - cut)
		g.LongPairs += times * tri(cut, end)
		g.Longest = max(g.Longest, end)
		g.Rows += times * end
	}
	for _, r := range s.Prefill {
		add(int64(r.Computed), int64(r.Scheduled), 1)
	}
	// Verifies stated by totals: every sum is linear in a request's context where the contexts lie on one side of k, so
	// requests at the mean context and one more at the next give the sums of the same requests listed.
	if n, w := int64(s.Verifies.Count), int64(s.Verifies.RowWidth()); n > 0 {
		computed := int64(s.Verifies.Context) - n*w
		add(computed/n, w, n-computed%n)
		if r := computed % n; r > 0 {
			add(computed/n+1, w, r)
		}
		g.Longest = max(g.Longest, int64(s.Verifies.Longest))
	}
	return g
}

func meanOf(sum, n int64) int64 { return mcsa.Bits(div(sum, n)) }

// dsaIndexer (RoleDSAIndexer). Shape: Heads and HeadDim the indexer's, M the top-k, N the query latent width its query
// projection reads, K the hidden size, Format the query projection's weights. A step that decodes runs the paged logits
// whatever the context; a prefill step whose requests all fit in the top-k only projects and stores its keys.
func dsaIndexer(o *forward.Lowerer, l *plan.LoweredLayer, s *op.Shape, dst []op.Problem) ([]op.Problem, error) {
	nh, hd, k, ql, h := int64(l.Shape.Heads), int64(l.Shape.HeadDim), int64(l.Shape.M), int64(l.Shape.N), int64(l.Shape.K)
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
	g, bd := attnGraph(l, s.Launch), int64(s.Decodes.Count)
	sp := SpansOf(s, k)
	t := max(o.Padded(&s.Counts), 1)
	dense := func(r facts.RowID, n, d int64) op.Problem {
		var p op.Problem
		p.Row = r
		p.Desc = dispatch.ProblemDesc{Kind: dispatch.ProblemGEMM, Shape: motif.Shape{M: t, N: n, K: d, In: plan.DtypeBF16, Out: plan.DtypeBF16, Flags: g}}
		return p
	}
	// The key: its projection, layer norm, rotary embedding, quantization and cache write.
	dst = append(dst, dense(cb, hd, h), ew(at, t*hd, t*hd*bf16, t*hd*bf16, 1, 0, g), ew(at, t*hd, t*hd*bf16, t*keyWords*fp32, 1, 0, g))
	if bd == 0 && sp.Longest <= k {
		return dst, nil
	}
	if l.Shape.Format == linear.FP8Block128 {
		if dst, err = linear.FP8GEMM(o, linear.FP8Row(o), t, nh*hd, ql, g, dst); err != nil {
			return dst, err
		}
	} else {
		dst = append(dst, dense(cb, nh*hd, ql))
	}
	dst = append(dst, dense(cb, nh, h), ew(at, t*nh*hd, t*nh*hd*bf16, t*nh*keyWords*fp32, 1, 0, g))
	if bd > 0 {
		ctx := max(s.Decodes.Context/bd, 1)
		dst = append(dst, tagged(dg, dispatch.ProblemAttention, mcsa.KernelMQAPaged, motif.Shape{M: bd, N: nh, K: hd, Batch: ctx, Flags: g}))
		if ctx > k {
			dst = append(dst, tagged(tk, dispatch.ProblemReduction, mcsa.KernelFastTopK, motif.Shape{M: bd, N: k, Batch: mcsa.Bits(div(ctx, 1)), Flags: g}))
		}
	}
	if sp.Tokens > 0 {
		words := sp.Rows * keyWords
		dst = append(dst,
			ew(at, words, words*fp32, words*fp32, 1, 0, g), // the cached keys gathered from their pages
			tagged(dg, dispatch.ProblemAttention, mcsa.KernelMQARagged, motif.Shape{M: sp.Tokens, N: nh, K: hd,
				Batch: meanOf(sp.Pairs, sp.Tokens), Groups: mcsa.Bits(div(sp.Rows, 1)), Flags: g}))
		if sp.Long > 0 {
			dst = append(dst, tagged(tk, dispatch.ProblemReduction, mcsa.KernelFastTopK, motif.Shape{M: sp.Long, N: k, Batch: meanOf(sp.LongPairs, sp.Long), Flags: g}))
		}
		// The result's fill and the copy of the chosen rows into it (_get_topk_ragged topk_result).
		dst = append(dst, ew(at, sp.Tokens*k, 0, sp.Tokens*k*fp32, 1, 0, g), ew(at, sp.Tokens*k, sp.Tokens*k*fp32, sp.Tokens*k*fp32, 1, 0, g))
	}
	return dst, nil
}

// dsaKey: the padded tokens, the decode rows and their mean context, and the prefill's Spans.
func dsaKey(o *forward.Lowerer, _ *plan.LoweredLayer, s *op.Shape) (op.ContextKey, bool) {
	k := dsaTop(o)
	sp, bd := SpansOf(s, k), int64(s.Decodes.Count)
	ctx := int64(0)
	if bd > 0 {
		ctx = max(s.Decodes.Context/bd, 1)
	}
	return op.ContextKey{o.Padded(&s.Counts), bd, ctx, sp.Tokens, sp.Pairs, sp.Long, sp.LongPairs, sp.Longest, sp.Rows}, true
}

// dsaTop is the plan's top-k, one for the model.
func dsaTop(o *forward.Lowerer) int64 {
	for i := range o.Plan.Forward {
		if o.Plan.Forward[i].Role == plan.RoleDSAIndexer {
			return int64(o.Plan.Forward[i].Shape.M)
		}
	}
	return 0
}

func init() {
	forward.RegisterRole(plan.RoleDSAIndexer, forward.Role{Context: dsaIndexer, Class: classOf, Key: dsaKey})
}
