// Original to blis. EXPERIMENTAL (substrate/registry/experiments/invariance/DESIGN_R4.md §2, Layer 5).
// Compressed sparse attention where every new token is a query row of its own, a prompt's too: SGLang's DeepSeek-V4 backend
// (python/sglang/srt/layers/attention/deepseek_v4_backend.py and dsv4/indexer.py@v0.5.12) runs one paged logits launch, one
// top-k launch and FlashMLA's sparse decode over the rows of a decode, a verify and a prefill alike. It gathers no keys, and
// its top-k writes the indices the attention reads (jit_kernel/csrc/deepseek_v4/topk_v2.cuh@v0.5.12).

package csa

import (
	"math"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/dispatch"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/facts"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif"
	mcsa "github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/csa"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/op"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/op/forward"
)

// Up to topkClusters rows, each row's top-k runs on a cluster of its own (topk_v2.cuh kNumClusters, kClusterSize).
const topkClusters = 15

// tokenRow is a step's rows: how many, the sum of their positions, and the requests they belong to.
type tokenRow struct{ rows, keys, reqs int64 }

func rowsOf(s *op.Shape) tokenRow {
	sp, n := SpansOf(s, 0), int64(s.Decodes.Count)
	return tokenRow{rows: n + sp.Tokens, keys: int64(s.Decodes.Context) + sp.Pairs, reqs: n + int64(len(s.Prefill)) + int64(s.Verifies.Count)}
}

// readAtMost is the sum over the step's rows of the positions each reads, at most k.
func readAtMost(s *op.Shape, k int64) int64 {
	read := SpansOf(s, k).Read
	if n := int64(s.Decodes.Count); n > 0 {
		read += min(n*k, int64(s.Decodes.Context))
	}
	return read
}

// tokenRowsIndex is the paged logits and the top-k; q states the indexer's heads, head dim and graph, keys its keys' flag,
// split the kernel's (splitKeys).
func tokenRowsIndex(s *op.Shape, logits, topk facts.RowID, q motif.Shape, keys, split uint32, k int64) []op.Problem {
	r := rowsOf(s)
	if r.rows == 0 {
		return nil
	}
	mean := math.Max(div(r.keys, indexRatio*r.rows), 1)
	q.M, q.Batch = r.rows, int64(math.Ceil(mean))
	if r.reqs < r.rows { // a request's rows read the same keys
		q.Groups = r.reqs
	}
	pick := tagged(topk, dispatch.ProblemReduction, mcsa.KernelTopKPerRow, motif.Shape{M: r.rows, N: k, Batch: mcsa.Bits(mean), Flags: q.Flags})
	if r.rows <= topkClusters {
		pick = tagged(topk, dispatch.ProblemReduction, mcsa.KernelTopKCoop, motif.Shape{M: r.rows, N: k, K: q.Batch, Batch: coopWide, Flags: q.Flags})
	}
	q.Flags |= keys | split
	return []op.Problem{tagged(logits, dispatch.ProblemAttention, mcsa.KernelMQAPaged, q), pick}
}

// tokenRowsAttention is FlashMLA's sparse decode over the rows, each reading its window of w tokens and its compressed
// records: all of them at ratio r, or the index's k. q states the head dim, the padded heads, the cache bytes and the graph.
func tokenRowsAttention(s *op.Shape, row facts.RowID, q motif.Shape, w, r, k int64) []op.Problem {
	n := rowsOf(s)
	if n.rows == 0 {
		return nil
	}
	sp := SpansOf(s, 0)
	// the distinct tokens read: each request's window behind its first new token and those after it, and its records
	unique := min(n.reqs*w+sp.Tokens, int64(s.Decodes.Context)+sp.Rows)
	kt := int64(rup64(div(readAtMost(s, w), n.rows)))
	if r > 0 {
		records := n.keys
		if k > 0 {
			records = readAtMost(s, r*k)
		}
		if records >= r*n.rows { // at least one record a row
			kt += int64(rup64(div(records, r*n.rows)))
		}
		unique += (int64(s.Decodes.Context) + sp.Rows) / r
	}
	q.M, q.N, q.Coll = n.rows, kt, motif.Collective{Bytes: unique}
	return []op.Problem{tagged(row, dispatch.ProblemAttention, mcsa.KernelFMLADecode, q)}
}

// A lone prompt of at least so many new tokens is scored over its keys gathered from the cache's pages
// (SGLANG_OPT_DSV4_NONPAGED_INDEXER_MIN_QUERY_TOKENS).
const unpagedTokens = 8192

// prompt is the requests of a step that are no decode or verify: how many, and what they read at most k keys' tokens a row.
type prompt struct {
	reqs int64
	sp   Spans
}

// parted is a step's decodes and verifies, which are query rows of their own (nil: it has none), and its prompts, for
// shapeflag.PromptRows. SGLang schedules the two apart unless it is told to mix them.
func parted(o *forward.Lowerer, s *op.Shape, k int64) (*op.Shape, prompt) {
	width := queryWidth + int64(max(o.Plan.Drafts.Chain, 0))
	p := prompt{sp: spansPast(s, k, width)}
	for _, r := range s.Prefill {
		if int64(r.Scheduled) > width || r.Computed == 0 {
			p.reqs++
		}
	}
	verifies := s.Verifies.Count
	if verifies > 0 && int64(s.Verifies.RowWidth()) > width {
		p.reqs, verifies = p.reqs+int64(verifies), 0
	}
	switch {
	case p.reqs == 0:
		return s, p
	case s.Decodes.Count == 0 && verifies == 0 && p.reqs >= int64(len(s.Prefill)):
		return nil, p
	}
	rows := &op.Shape{Counts: s.Counts, Decodes: s.Decodes}
	if verifies > 0 {
		rows.Verifies = s.Verifies
	}
	for _, r := range s.Prefill {
		if int64(r.Scheduled) <= width && r.Computed > 0 {
			rows.Prefill = append(rows.Prefill, r)
		}
	}
	return rows, p
}

// promptIndex is the index over a step's prompts (dsv4/indexer.py forward_c4_indexer@v0.5.17). One prompt of many tokens has
// its keys gathered from their pages, then scored by DeepGEMM's kernel for keys that lie together, which multiplies two of its
// rows at once; it leaves the rows that keep every key unscored, and takes no 4-bit keys and no captured graph. Any other
// prompt runs the paged logits, a row a token. The attention wants each row's choice by its place in the request, which the
// first top-k kernel writes (topk_transform_512), a program a row.
func promptIndex(p prompt, eager bool, gather, logits, topk facts.RowID, q motif.Shape, keys uint32, k int64) []op.Problem {
	n := p.sp.Tokens
	if n == 0 {
		return nil
	}
	var dst []op.Problem
	pick := q.Flags
	q.M, q.Flags = n, q.Flags|keys
	if held := p.sp.Rows / indexRatio; p.reqs == 1 && n >= unpagedTokens && eager && keys == 0 {
		moved := held * keyRecord(q.K, keys)
		dst = append(dst, ew(gather, moved, moved, moved, 1, 0, pick))
		if p.sp.Long > 0 {
			q.Batch, q.Groups = meanOf(p.sp.LongPairs, n*indexRatio), mcsa.Bits(float64(held))
			dst = append(dst, tagged(logits, dispatch.ProblemAttention, mcsa.KernelMQARagged, q))
		}
	} else {
		q.Batch = int64(math.Ceil(math.Max(div(p.sp.Pairs, indexRatio*n), 1)))
		if p.reqs < n {
			q.Groups = p.reqs
		}
		dst = append(dst, tagged(logits, dispatch.ProblemAttention, mcsa.KernelMQAPaged, q))
	}
	if p.sp.Long > 0 {
		return append(dst, tagged(topk, dispatch.ProblemReduction, mcsa.KernelFastTopK, motif.Shape{M: p.sp.Long, N: k, Batch: meanOf(p.sp.LongPairs, p.sp.Long*indexRatio), Flags: pick}))
	}
	return append(dst, tagged(topk, dispatch.ProblemReduction, mcsa.KernelTopKPerRow, motif.Shape{M: n, N: k, Batch: meanOf(p.sp.Pairs, indexRatio*n), Flags: pick}))
}

// promptRowsKey is what the three roles read of a step under shapeflag.PromptRows: a step of rows alone has their key, one of
// prompts alone its own, and a mixed step none.
func promptRowsKey(o *forward.Lowerer, l *plan.LoweredLayer, s *op.Shape) (op.ContextKey, bool) {
	rows, p := parted(o, s, int64(l.Shape.M)*indexRatio)
	if p.reqs == 0 {
		return tokenRowsKey(l, s), true
	}
	if rows != nil {
		return op.ContextKey{}, false
	}
	g := geometryFor(o, s)
	return op.ContextKey{-p.reqs, p.sp.Tokens, p.sp.Pairs, p.sp.Long, p.sp.LongPairs, p.sp.Rows, g.Sqp, g.Skp, g.Pfx, o.Padded(&s.Counts)}, true
}

// tokenRowsKey is what the three roles read of a step in this form.
func tokenRowsKey(l *plan.LoweredLayer, s *op.Shape) op.ContextKey {
	n, sp := rowsOf(s), SpansOf(s, 0)
	return op.ContextKey{n.rows, n.keys, n.reqs, int64(s.Decodes.Count), int64(s.Decodes.Context), sp.Tokens, sp.Rows,
		readAtMost(s, int64(l.Shape.Window)), readAtMost(s, int64(l.Shape.K)*int64(l.Shape.M))}
}
