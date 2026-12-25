// Original to blis. EXPERIMENTAL (substrate/registry/experiments/invariance/DESIGN_R4.md §2, Layer 5).
// MiniMax-M3's block-sparse attention on compute capability 9.0, read from vLLM 93d8f834 vllm/models/minimax_m3/common/
// indexer.py (MiniMaxM3IndexerTritonImpl), common/sparse_attention.py (MiniMaxM3SparseTritonImpl) and common/ops.

package csa

import (
	"fmt"
	"math/bits"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/dispatch"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/facts"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif"
	mcsa "github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/csa"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/op"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/op/forward"
)

// TritonBlocks is the entry's Shape.M where Triton kernels run the attention and its index (compute capability 9.0).
const TritonBlocks = 2

// TritonScore is the entry's Shape.M where the MSA library attends and a Triton kernel scores a prefill's blocks (compute
// capability 10.0 before indexer_msa.py).
const TritonScore = 3

// tritonScore is a prefill's index scores on the Triton kernel, hk index heads of keys of key bytes.
func tritonScore(s *op.Shape, sp *Spans, r facts.RowID, g uint32, hk, key int64) op.Problem {
	tiles, scored := queryTiles(s)
	return tagged(r, dispatch.ProblemAttention, mcsa.KernelTritonScore,
		motif.Shape{M: tiles * hk, K: scored * hk, Batch: sp.Rows * key, Groups: scoreQueryTile, Flags: g, Wide: [3]int64{cdiv(sp.Longest, keyBlock)}})
}

// The launchers' grids (common/ops at 93d8f834). A decode launch splits a row's blocks over as many CTAs as keep its grid
// at the target, a power of two of them.
const (
	scoreQueryTile = 64 // minimax_m3_index_score BLOCK_SIZE_Q
	scoreGrid      = 512
	scoreChunks    = 256
	topkGrid       = 64
	topkChunks     = 16
	attendGrid     = 256
	decodeHeads    = 16 // the least BLOCK_SIZE_H of _gqa_sparse_decode_kernel
)

func cdiv(a, b int64) int64 { return (a + b - 1) / b }

func nextPow2(x int64) int64 { return 1 << bits.Len64(uint64(max(x, 1)-1)) }

// splits is the launchers' chunk count: the largest power of two within most and grid over the rows.
func splits(most, grid, rows int64) int64 {
	return 1 << (bits.Len64(uint64(max(1, min(most, grid/max(1, rows))))) - 1)
}

// queryTiles is the prefill score's query tiles and the blocks they score, each those up to its last row's. A full tile
// ends on a tile's edge, from a computed length that is whole blocks; a shorter one ends anywhere in a block.
func queryTiles(s *op.Shape) (tiles, blocks int64) {
	var twice int64                                 // twice the last rows' positions, rounded up to a block on average
	add := func(computed, scheduled, times int64) { // computed is the sum over the times requests
		n, full := cdiv(scheduled, scoreQueryTile), scheduled/scoreQueryTile
		tiles += times * n
		twice += 2*(computed*n+times*(scoreQueryTile*(n*(n-1)/2)+scheduled)) + times*(full*(keyBlock-scoreQueryTile)+(n-full)*(keyBlock-1))
	}
	for _, r := range s.Prefill {
		add(int64(r.Computed), int64(r.Scheduled), 1)
	}
	if n, w := int64(s.Verifies.Count), int64(s.Verifies.RowWidth()); n > 0 {
		add(int64(s.Verifies.Context)-n*w, w, n)
	}
	return tiles, cdiv(twice, 2*keyBlock)
}

// blocksIn is the sum of ceil(x / unit) over n extents x of sum total, their remainders spread evenly over the unit (whole
// prompts give it exactly). It is linear in the extents, so verifies stated by totals give what the same rows listed do.
func blocksIn(sum, n, unit int64) int64 { return cdiv(2*sum+n*(unit-1), 2*unit) }

// blockTriton appends the launches: for decode rows the index scores, the top-k in chunks and its merge, the attention in
// chunks and its merge; for prefill rows the scores, the top-k and the attention.
func blockTriton(o *forward.Lowerer, l *plan.LoweredLayer, s *op.Shape, r facts.RowID, g uint32, dst []op.Problem) ([]op.Problem, error) {
	hq, hk, d, top := int64(l.Shape.Heads), int64(l.Shape.KVHeads), int64(l.Shape.HeadDim), int64(l.Shape.Window)
	size, key := int64(l.Shape.Dtype.Bits()/8), int64(l.Shape.K)
	if d != keyBlock || l.Shape.Dtype != plan.DtypeBF16 || key != size*d || top != topkChunks {
		return dst, fmt.Errorf("layer 5 (operators): block-sparse attention entry (layer %d): the Triton kernels are read for head dim %d, %d blocks "+
			"and bf16 caches, not head dim %d, %d blocks, cache %q and index keys of %d bytes", l.Layer, keyBlock, topkChunks, d, top, l.Shape.Dtype, key)
	}
	run := func(k facts.KernelID, a, b, ctas, steps, longest, read int64) {
		dst = append(dst, tagged(r, dispatch.ProblemAttention, k,
			motif.Shape{M: ctas, K: steps, Batch: read, Groups: a, N: b, Flags: g, Wide: [3]int64{longest}}))
	}
	entry := 2 * hk * d * size // a token's keys and values
	reqs, rows, ctx, sp, _ := blockRows(s, top)
	if rows > 0 {
		// Every request at the mean context.
		blocks := max(cdiv(cdiv(ctx, reqs), keyBlock), 1)
		part := cdiv(blocks, splits(scoreChunks, scoreGrid, reqs))
		run(mcsa.KernelTritonScoreDecode, hk, nextPow2(rows/reqs), reqs*cdiv(blocks, part), reqs*blocks, part, ctx*key)

		// A chunk of the top-k owns its share of the longest sequence's blocks, which inside a graph is the model's.
		longest := blocks
		if m := cdiv(int64(o.Plan.MaxContext), keyBlock); g != 0 && m > longest {
			longest = m
		}
		chunks := splits(topkChunks, topkGrid, rows*hk)
		part = cdiv(longest, chunks)
		steps := blocks/part*cdiv(part, mcsa.TritonTopKTile) + cdiv(blocks%part, mcsa.TritonTopKTile)
		run(mcsa.KernelTritonTopKPartial, mcsa.TritonTopKTile, 0, rows*hk*chunks, rows*hk*steps, cdiv(min(part, blocks), mcsa.TritonTopKTile), 0)
		run(mcsa.KernelTritonTopKMerge, chunks*top, 0, rows*hk, 0, 0, 0)

		chunks = splits(top, attendGrid, rows*hk)
		selected := min(blocks, top)
		run(mcsa.KernelTritonAttendDecode, max(nextPow2(hq/hk), decodeHeads), 0, rows*hk*chunks, rows*hk*selected,
			min(cdiv(top, chunks), selected), min(ctx, rows*top*keyBlock)*entry)
		run(mcsa.KernelTritonAttendMerge, chunks, 0, rows*hq, 0, 0, 0)
	}
	if sp.Tokens > 0 {
		longest := cdiv(sp.Longest, keyBlock)
		// A row's top-k sorts the blocks up to its own.
		sorts := sp.Tokens
		if longest > mcsa.TritonTopKTile {
			sorts = blocksIn(sp.Pairs, sp.Tokens, keyBlock*mcsa.TritonTopKTile)
		}
		selected := sp.Long*top + blocksIn(sp.Read-sp.Long*top*keyBlock, sp.Tokens-sp.Long, keyBlock)
		dst = append(dst, tritonScore(s, &sp, r, g, hk, key))
		run(mcsa.KernelTritonTopK, mcsa.TritonTopKTile, 0, sp.Tokens*hk, sorts*hk, cdiv(longest, mcsa.TritonTopKTile), 0)
		run(mcsa.KernelTritonAttend, nextPow2(hq/hk), 0, sp.Tokens*hk, selected*hk, min(longest, top), min(sp.Rows, sp.Read)*entry)
	}
	return dst, nil
}
