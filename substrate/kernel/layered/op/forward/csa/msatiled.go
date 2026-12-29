// Original to blis. EXPERIMENTAL (substrate/registry/experiments/invariance/DESIGN_R4.md §2, Layer 5).
// MiniMax-M3's Triton block-sparse attention on compute capability 9.0 as vLLM launches it from 3b3ffc97 on, where that
// differs from 93d8f834 (msatriton.go): the grids over which common/ops/index_topk.py splits the blocks, and the prompt's
// attention of nvidia/ops/sparse_prefill.py (_gqa_sparse_fwd_tiled_kernel).

package csa

import (
	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	mcsa "github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/csa"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/op"
)

const (
	wideScoreGrid   = 4096 // minimax_m3_index_decode_score TARGET_GRID
	wideTopKGrid    = 512  // minimax_m3_index_decode TOPK_TARGET_GRID
	promptScoreGrid = 1056 // minimax_m3_index_score score_target_grid on compute capability 9.0
	promptTile      = 16   // sparse_prefill.py _PREFILL_TILE_Q
	attendWarpRows  = 16   // num_warps: one for each of these query rows, 4 to 16
	attendLoads     = 3    // a step's page number, then its keys, and its values once the softmax is taken
)

// tileWalk is a prompt attention's programs for one key head, the blocks they walk together and those of the longest.
type tileWalk struct{ tiles, blocks, longest int64 }

// add counts times requests of n new rows after c computed ones: full tiles of promptTile rows and a shorter last one, each
// walking the blocks its rows select, or all that its last row sees where they are fewer. twice collects the tiles that walk
// all they see (blocksIn's rounding over positions that are a multiple of a tile, or anywhere for a last tile).
func (a *tileWalk) add(top, c, n, times int64, twice *int64) {
	full := n / promptTile
	most := union(promptTile, top, 1<<halfWord)              // the distinct blocks a tile's rows select, where they see so many
	short := min(max((most*keyBlock-c)/promptTile, 0), full) // full tiles whose last row sees no more than those
	a.tiles += times * full
	a.blocks += times * (full - short) * most
	*twice += times * (2*(short*c+promptTile*(short*(short+1)/2)) + short*(keyBlock-promptTile))
	if full > 0 {
		a.longest = max(a.longest, min(most, cdiv(c+full*promptTile, keyBlock)))
	}
	if rest := n - full*promptTile; rest > 0 {
		a.tiles += times
		most = union(rest, top, 1<<halfWord)
		if c+n > most*keyBlock {
			a.blocks += times * most
		} else {
			*twice += times * (2*(c+n) + keyBlock - 1)
		}
		a.longest = max(a.longest, min(most, cdiv(c+n, keyBlock)))
	}
}

// tileWalkOf is the step's prompt tiles, verifies stated by totals at their mean context as Spans counts them.
func tileWalkOf(s *op.Shape, top int64) tileWalk {
	var a tileWalk
	var twice int64
	for _, r := range s.Prefill {
		a.add(top, int64(r.Computed), int64(r.Scheduled), 1, &twice)
	}
	if n, w := int64(s.Verifies.Count), int64(s.Verifies.RowWidth()); n > 0 {
		computed := int64(s.Verifies.Context) - n*w
		a.add(top, computed/n, w, n-computed%n, &twice)
		if r := computed % n; r > 0 {
			a.add(top, computed/n+1, w, r, &twice)
		}
	}
	a.blocks += cdiv(twice, 2*keyBlock)
	return a
}

// scoreSplit is the parts a prompt's score launch cuts every tile's blocks into: what its grid leaves for a tile, the longest
// request's tiles counted for each.
func scoreSplit(s *op.Shape, lists, hk, longest int64) int64 {
	width := int64(0)
	for _, r := range s.Prefill {
		width = max(width, int64(r.Scheduled))
	}
	if s.Verifies.Count > 0 {
		width = max(width, int64(s.Verifies.RowWidth()))
	}
	return max(1, min(cdiv(longest, keyBlock), promptScoreGrid/max(1, cdiv(width, scoreQueryTile)*lists*hk)))
}

// scorePrograms is the programs of a prompt's score launch with blocks to score, for one key head: a tile's blocks, up to its
// last row's, in split parts of one size but the last.
func scorePrograms(s *op.Shape, split int64) int64 {
	programs := int64(0)
	add := func(c, n, times int64) {
		for q := min(scoreQueryTile, n); ; q = min(q+scoreQueryTile, n) {
			blocks := cdiv(c+q, keyBlock)
			programs += times * cdiv(blocks, cdiv(blocks, split))
			if q == n {
				return
			}
		}
	}
	for _, r := range s.Prefill {
		add(int64(r.Computed), int64(r.Scheduled), 1)
	}
	if n, w := int64(s.Verifies.Count), int64(s.Verifies.RowWidth()); n > 0 {
		add(int64(s.Verifies.Context)/n-w, w, n)
	}
	return programs
}

// attendTiled is the prompt's attention: a program a tile of rows and key head, which walks the union of its rows' blocks,
// one after another with nothing prefetched, and multiplies its rows by each block's keys and values in bf16.
func (b *tritonBlocks) attendTiled(l *plan.LoweredLayer, sp *Spans, a tileWalk) op.Problem {
	d, group := int64(l.Shape.HeadDim), nextPow2(b.hq/b.hk)
	rows := promptTile * group
	size := b.entry / (attendProducts * b.hk * d)
	step := attendProducts * keyBlock * d * size
	flags := b.g | mcsa.FlagSoftmax
	if size == 1 {
		flags |= mcsa.FlagUnpacked
	}
	// The tiles of both products lie in shared memory in bf16: the queries, the weights, the keys and the values.
	held := bf16*(rows*(d+keyBlock)+attendProducts*keyBlock*d) - step
	walked := a.blocks * b.hk
	return loopOn(b.r, mcsa.TileLoop{Units: a.tiles * b.hk, Steps: walked, Longest: a.longest,
		Rows: rows, Cols: keyBlock, Depth: d, Products: attendProducts,
		Threads: min(16, max(4, rows/attendWarpRows)) * warpThreads, Stages: 1, Held: cdiv(held, 1024), Loads: attendLoads,
		StepBytes: step, Bytes: min(sp.Rows*b.entry, walked*step) + 2*sp.Tokens*b.hq*d*bf16, Dtype: plan.DtypeBF16, Flags: flags})
}

// prefillTiled appends a prompt's launches: the scores in parts, the top-k and the attention in tiles.
func (b *tritonBlocks) prefillTiled(l *plan.LoweredLayer, s *op.Shape, sp *Spans, lists int64, dst []op.Problem) []op.Problem {
	split, score := scoreSplit(s, lists, b.hk, sp.Longest), tritonScore(s, sp, b.r, b.g, b.hk, b.key)
	score.Desc.Shape.M, score.Desc.Shape.Wide[0] = scorePrograms(s, split)*b.hk, cdiv(score.Desc.Shape.Wide[0], split)
	dst = append(dst, score)
	dst = b.selectPrefill(dst, sp)
	return append(dst, b.attendTiled(l, sp, tileWalkOf(s, b.top)))
}

// tiledKey is blockSparseKey where TritonTiled is set.
func tiledKey(l *plan.LoweredLayer, s *op.Shape, reqs, rows, ctx int64, sp *Spans, lists int64) op.ContextKey {
	tiles, scored := queryTiles(s)
	a := tileWalkOf(s, int64(l.Shape.Window))
	split := scoreSplit(s, max(lists, 1), int64(l.Shape.KVHeads), max(sp.Longest, 1))
	return op.ContextKey{reqs<<halfWord | rows, ctx, sp.Tokens<<halfWord | a.tiles, sp.Pairs, a.blocks<<halfWord | split, a.longest<<halfWord | scorePrograms(s, split), sp.Longest, sp.Rows,
		tiles<<halfWord | lists, scored}
}
