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
)

// TokenRows is the Shape.KVHeads of a sparse indexer, sparse attention or sparse metadata entry whose rows are the step's
// new tokens, whichever request brings them.
const TokenRows = 1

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

// tokenRowsIndex is the paged logits and the top-k; q states the indexer's heads, head dim and graph.
func tokenRowsIndex(s *op.Shape, logits, topk facts.RowID, q motif.Shape, k int64) []op.Problem {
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

// tokenRowsKey is what the three roles read of a step in this form.
func tokenRowsKey(l *plan.LoweredLayer, s *op.Shape) op.ContextKey {
	n, sp := rowsOf(s), SpansOf(s, 0)
	return op.ContextKey{n.rows, n.keys, n.reqs, int64(s.Decodes.Count), int64(s.Decodes.Context), sp.Tokens, sp.Rows,
		readAtMost(s, int64(l.Shape.Window)), readAtMost(s, int64(l.Shape.K)*int64(l.Shape.M))}
}
