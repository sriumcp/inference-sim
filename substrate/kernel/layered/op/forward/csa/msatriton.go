// Original to blis. EXPERIMENTAL (substrate/registry/experiments/invariance/DESIGN_R4.md §2, Layer 5).
// MiniMax-M3's block-sparse attention on compute capability 9.0, read from vLLM 93d8f834 vllm/models/minimax_m3/common/
// indexer.py (MiniMaxM3IndexerTritonImpl), common/sparse_attention.py (MiniMaxM3SparseTritonImpl) and common/ops.

package csa

import (
	"fmt"
	"math/bits"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan/shapeflag"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/dispatch"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/facts"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif"
	mcsa "github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/csa"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/op"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/op/forward"
)

// tritonScore is a prefill's index scores on the Triton kernel, hk index heads of keys of key bytes.
func tritonScore(s *op.Shape, sp *Spans, r facts.RowID, g uint32, hk, key int64) op.Problem {
	tiles, scored := queryTiles(s)
	index := int64(0)
	if key == keyBlock {
		index = facts.IndexFP8
	}
	return tagged(r, dispatch.ProblemAttention, mcsa.KernelTritonScore,
		motif.Shape{M: tiles * hk, K: scored * hk, Batch: sp.Rows * key, Groups: scoreQueryTile, N: index, Flags: g, Wide: [3]int64{cdiv(sp.Longest, keyBlock)}})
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

// tritonBlocks runs the Triton kernels of one block-sparse entry.
type tritonBlocks struct {
	r           facts.RowID
	g           uint32
	hq, hk, top int64
	entry, key  int64 // the bytes of a token's keys and values, and of its index key
	cache       int64 // facts.CacheFP8, or 0 for bf16
	index       int64 // facts.IndexFP8, or 0 for bf16
	maxContext  int64
	// The grids the decode launchers aim for, and whether the prompt's launchers are msatiled.go's.
	scoreGrid, topkGrid int64
	tiled               bool
}

func newTritonBlocks(o *forward.Lowerer, l *plan.LoweredLayer, r facts.RowID, g uint32) (tritonBlocks, error) {
	hq, hk, d, top := int64(l.Shape.Heads), int64(l.Shape.KVHeads), int64(l.Shape.HeadDim), int64(l.Shape.Window)
	b := tritonBlocks{r: r, g: g, hq: hq, hk: hk, top: top, key: int64(l.Shape.K), maxContext: int64(o.Plan.MaxContext), scoreGrid: scoreGrid, topkGrid: topkGrid}
	if b.tiled = l.Shape.M&shapeflag.TritonTiled != 0; b.tiled {
		b.scoreGrid, b.topkGrid = wideScoreGrid, wideTopKGrid
	}
	switch l.Shape.Dtype {
	case plan.DtypeBF16:
		b.entry = 4 * hk * d
	case plan.DtypeFP8:
		b.entry, b.cache = 2*hk*d, facts.CacheFP8
	}
	if b.key == d {
		b.index = facts.IndexFP8
	}
	if d != keyBlock || b.entry == 0 || top != topkChunks || b.key != d && b.key != 2*d {
		return b, fmt.Errorf("layer 5 (operators): block-sparse attention entry (layer %d): the Triton kernels are read for head dim %d, %d blocks "+
			"and bf16 or fp8 caches, not head dim %d, %d blocks, cache %q and index keys of %d bytes", l.Layer, keyBlock, topkChunks, d, top, l.Shape.Dtype, b.key)
	}
	return b, nil
}

// run appends a launch; linked is whether its launcher states a dependent launch (launch_pdl) behind a kernel that starts
// its dependents (gdc_launch_dependents).
func (b *tritonBlocks) run(dst []op.Problem, k facts.KernelID, one, two, ctas, steps, longest, read int64, linked bool) []op.Problem {
	flags := b.g
	if linked {
		flags |= mcsa.FlagLinked
	}
	if ctas > 0 {
		dst = append(dst, tagged(b.r, dispatch.ProblemAttention, k,
			motif.Shape{M: ctas, K: steps, Batch: read, Groups: one, N: two, Flags: flags, Wide: [3]int64{longest}}))
	}
	return dst
}

// score is the decode rows' index scores: reqs requests at their mean context.
func (b *tritonBlocks) score(dst []op.Problem, reqs, rows, ctx int64) []op.Problem {
	blocks := decodeBlocks(ctx, reqs)
	part := cdiv(blocks, splits(scoreChunks, b.scoreGrid, reqs))
	return b.run(dst, mcsa.KernelTritonScoreDecode, b.hk, nextPow2(rows/reqs)|b.index, reqs*cdiv(blocks, part), reqs*blocks, part, ctx*b.key, false)
}

// choose is the decode rows' top-k, in chunks and their merge. A chunk owns its share of the longest sequence's blocks,
// which inside a graph is the model's.
func (b *tritonBlocks) choose(dst []op.Problem, reqs, rows, ctx int64) []op.Problem {
	blocks := decodeBlocks(ctx, reqs)
	longest := blocks
	if m := cdiv(b.maxContext, keyBlock); b.g != 0 && m > longest {
		longest = m
	}
	chunks := splits(topkChunks, b.topkGrid, rows*b.hk)
	part := cdiv(longest, chunks)
	steps := blocks/part*cdiv(part, mcsa.TritonTopKTile) + cdiv(blocks%part, mcsa.TritonTopKTile)
	dst = b.run(dst, mcsa.KernelTritonTopKPartial, mcsa.TritonTopKTile, 0, rows*b.hk*chunks, rows*b.hk*steps, cdiv(min(part, blocks), mcsa.TritonTopKTile), 0, true)
	return b.run(dst, mcsa.KernelTritonTopKMerge, chunks*b.top, 0, rows*b.hk, 0, 0, 0, true)
}

// attend is the decode rows' attention, in chunks and their merge, both launched behind the top-k before them.
func (b *tritonBlocks) attend(dst []op.Problem, reqs, rows, ctx int64) []op.Problem {
	chunks := splits(b.top, attendGrid, rows*b.hk)
	selected := min(decodeBlocks(ctx, reqs), b.top)
	dst = b.run(dst, mcsa.KernelTritonAttendDecode, max(nextPow2(b.hq/b.hk), decodeHeads), b.cache, rows*b.hk*chunks, rows*b.hk*selected,
		min(cdiv(b.top, chunks), selected), min(ctx, rows*b.top*keyBlock)*b.entry, true)
	return b.run(dst, mcsa.KernelTritonAttendMerge, chunks, 0, rows*b.hq, 0, 0, 0, true)
}

// selectPrefill is the prefill rows' top-k, a program a row and index head, which sorts the blocks up to its own.
func (b *tritonBlocks) selectPrefill(dst []op.Problem, sp *Spans) []op.Problem {
	longest := cdiv(sp.Longest, keyBlock)
	sorts := sp.Tokens
	if longest > mcsa.TritonTopKTile {
		sorts = blocksIn(sp.Pairs, sp.Tokens, keyBlock*mcsa.TritonTopKTile)
	}
	return b.run(dst, mcsa.KernelTritonTopK, mcsa.TritonTopKTile, 0, sp.Tokens*b.hk, sorts*b.hk, cdiv(longest, mcsa.TritonTopKTile), 0, false)
}

// decodeBlocks is the index blocks of a request at the mean context.
func decodeBlocks(ctx, reqs int64) int64 { return max(cdiv(cdiv(ctx, reqs), keyBlock), 1) }

// blockTriton appends the launches: for decode rows the index scores, the top-k in chunks and its merge, the attention in
// chunks and its merge; for prefill rows the scores, the top-k and the attention.
func blockTriton(o *forward.Lowerer, l *plan.LoweredLayer, s *op.Shape, r facts.RowID, g uint32, dst []op.Problem) ([]op.Problem, error) {
	b, err := newTritonBlocks(o, l, r, g)
	if err != nil {
		return dst, err
	}
	reqs, rows, ctx, sp, lists := blockRows(s, b.top)
	if rows > 0 {
		dst = b.score(dst, reqs, rows, ctx)
		dst = b.choose(dst, reqs, rows, ctx)
		dst = b.attend(dst, reqs, rows, ctx)
	}
	if sp.Tokens > 0 && b.tiled {
		return b.prefillTiled(l, s, &sp, lists, dst), nil
	}
	if sp.Tokens > 0 {
		if l.Shape.Dtype != plan.DtypeBF16 {
			return dst, fmt.Errorf("layer 5 (operators): block-sparse attention entry (layer %d): the Triton prefill kernel is read for bf16 caches, not %q", l.Layer, l.Shape.Dtype)
		}
		longest := cdiv(sp.Longest, keyBlock)
		selected := sp.Long*b.top + blocksIn(sp.Read-sp.Long*b.top*keyBlock, sp.Tokens-sp.Long, keyBlock)
		dst = append(dst, tritonScore(s, &sp, r, g, b.hk, b.key))
		dst = b.selectPrefill(dst, &sp)
		dst = b.run(dst, mcsa.KernelTritonAttend, nextPow2(b.hq/b.hk), 0, sp.Tokens*b.hk, selected*b.hk, min(longest, b.top), min(sp.Rows, sp.Read)*b.entry, false)
	}
	return dst, nil
}
