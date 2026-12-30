// Original to blis. EXPERIMENTAL (substrate/registry/experiments/invariance/DESIGN_R4.md §2, Layer 5).
// Attention over the tokens a pooled index selects, as vLLM runs it from the cache's own pages (Qwen Sparse Attention), read
// from vLLM 3b3ffc97 vllm/models/qwen4_exp/nvidia: ops/qsa_prepare.py (the one launch that prepares a step's rows),
// ops/qsa_indexer.py (the scores and the choice of pools), ops/qsa.py (the attention of decoding rows, and on compute
// capability 9 a prompt's) and ops/qsa_flashinfer.py (a prompt's on 10). A verify's rows are decoding rows.

package csa

import (
	"fmt"
	"math"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan/shapeflag"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/dispatch"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif"
	mcsa "github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/csa"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/motifs"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/op"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/op/forward"
)

// PagesFlashInfer is the row of FlashInfer's kernels: the sampled top-k, and the attention of a prompt's grouped rows.
var PagesFlashInfer = Row{"flashinfer", "BatchPrefillWithPagedKVCacheWrapper[fa2]"}

// The launchers' geometry.
const (
	pageScoreKeys, pageScoreStages = 64, 2           // BLOCK_N and STAGES (qsa_indexer.py), and the attention's num_stages (qsa.py:955)
	pageScoreThreads               = 2 * warpThreads // num_warps, decode
	pagePromptRows, pagePromptKeys = 64, 64 * 16     // TILE_R; BLOCK_N x K_TILES
	pagePromptThreads              = 4 * warpThreads // num_warps, prefill
	pageLogitBytes                 = 512 << 20       // VLLM_SPARSE_INDEXER_MAX_LOGITS_MB (envs.py)
	pageCoopRows, pageCoopFew      = 64, 8           // _topk: cooperative_topk up to 64 rows; 8 CTAs a row up to 8 rows, else 4
	pageCoopNarrow                 = 4               //
	pageMergeOps                   = 6               // a partial's weight and sum, then the output gate's product
	groupRows                      = 8               // GROUP_SIZE (qsa_flashinfer.py:18)
	groupKeys, groupStages         = 128, 2          // TILE_SIZE_KV; the loaded tiles
	groupThreads                   = 256             //
	groupLeastRows                 = 64              // the least query tile of the bf16 recipe (SparseLaunch.use_keeps_mma_ab)
	gateOps                        = 4               // a sigmoid gate's product, beside the sigmoid
	indexBytes                     = 4               // an int32 index
)

// unionGrowth is how the union of the selections of g adjacent rows of a request grows: g to this power, which FlashInfer
// states of real indexer top-k (prims_ts/_q_token_kv_block_sparse_policy.py:255-259@v0.7.6.post1).
var unionGrowth = motifs.Ratio(48, 100)

// union is the distinct tokens rows adjacent rows of a request select, k each of the length tokens they may read.
func union(rows, k, length int64) int64 {
	if rows <= 1 || length <= k {
		return min(k, length)
	}
	return min(int64(math.Ceil(float64(k)*math.Pow(float64(rows), unionGrowth))), length)
}

// pageRows is a step as these launchers split it: decoding rows with their mean context and requests, and the prompts' spans.
func pageRows(o *forward.Lowerer, s *op.Shape, k int64) (Geometry, Spans) {
	return geometryFor(o, s), spansPast(s, k, queryWidth+int64(max(o.Plan.Drafts.Chain, 0)))
}

// pageIndexKey and pageAttentionKey are what the two operators read of a step.
func pageIndexKey(o *forward.Lowerer, l *plan.LoweredLayer, s *op.Shape) op.ContextKey {
	g, sp := pageRows(o, s, 1)
	key := op.ContextKey{o.Padded(&s.Counts), g.Bd, g.Ctxd, g.Reqs, sp.Tokens, sp.Cells, sp.Pairs, sp.Longest, sp.Rows, 0}
	if reused(l, s) {
		key[len(key)-1] = 1
	}
	return key
}

func pageAttentionKey(o *forward.Lowerer, l *plan.LoweredLayer, s *op.Shape) op.ContextKey {
	g, sp := pageRows(o, s, int64(l.Shape.M))
	return op.ContextKey{g.Bd, g.Ctxd, g.Reqs, sp.Tokens, sp.Read, sp.Pairs, sp.Longest, sp.Rows, g.Bp}
}

// tilesPerProgram is the tiles of columns one program of a decode's scores walks (_decode_tiles_per_program).
func tilesPerProgram(programs int64) int64 {
	switch {
	case programs < 16384:
		return 1
	case programs < 32768:
		return 2
	case programs < 131072:
		return 4
	}
	return 8
}

// sampledParts is the programs a row of FlashInfer's sampled top-k is split over, of rows rows of columns scores
// (kernels/gvr2_topk_host.py route: the clustered register family up to 131072 columns, else the streaming one).
func sampledParts(rows, columns int64) int64 {
	quads, free := columns/4, 148/max(rows, 1)
	if quads <= 4096 {
		return 1
	}
	if quads <= 32768 {
		for _, vec := range []int64{1, 2, 4} {
			parts := nextPow2(cdiv(quads, 1024*vec))
			if parts <= min(free, 8) && parts >= 2 && (parts < 8 || rows <= 15) {
				return parts
			}
		}
	}
	if rows <= 32 {
		parts := int64(1)
		for parts*2 <= min(free, cdiv(quads, 1024), 8) {
			parts *= 2
		}
		if parts == 8 && rows > 15 {
			parts = 4
		}
		return parts
	}
	if rows <= 74 && quads >= 16384 {
		return 2
	}
	return 1
}

// pageTopK is the choice of k of a mean of length scores in each of rows rows, whose buffer has columns columns.
func pageTopK(o *forward.Lowerer, l *plan.LoweredLayer, rows, k, columns int64, length float64, g uint32) (op.Problem, error) {
	length = math.Max(length, 1)
	if l.Shape.Window&shapeflag.SampledTopK != 0 {
		fi, err := row(o, PagesFlashInfer)
		return tagged(fi, dispatch.ProblemReduction, mcsa.KernelTopKSampled, motif.Shape{M: rows, N: k, Batch: mcsa.Bits(length), Groups: sampledParts(rows, columns), Flags: g}), err
	}
	st, err := row(o, dsaTopK)
	if err != nil {
		return op.Problem{}, err
	}
	if rows <= pageCoopRows {
		parts := int64(pageCoopNarrow)
		if rows <= pageCoopFew {
			parts = coopWide
		}
		return tagged(st, dispatch.ProblemReduction, mcsa.KernelTopKCoop, motif.Shape{M: rows, N: k, K: int64(math.Ceil(length)), Batch: parts, Flags: g}), nil
	}
	return tagged(st, dispatch.ProblemReduction, mcsa.KernelTopKPerRow, motif.Shape{M: rows, N: k, Batch: mcsa.Bits(length), Flags: g}), nil
}

// pageIndex is pooledIndex with ScoresPages. Shape: Heads, HeadDim, KVHeads (a pool's tokens), M (the pools chosen) and Dtype as
// there; N the tokens a row of the block table covers, K the bytes a token's preparation reads and Experts those it writes.
// The scores and the choice run where the selection is not reused; the preparation always.
func pageIndex(o *forward.Lowerer, l *plan.LoweredLayer, s *op.Shape, dst []op.Problem) ([]op.Problem, error) {
	nh, hd, pool, k := int64(l.Shape.Heads), int64(l.Shape.HeadDim), int64(l.Shape.KVHeads), int64(l.Shape.M)
	table, read, written, size := int64(l.Shape.N), int64(l.Shape.K), int64(l.Shape.Experts), int64(l.Shape.Dtype.Bits()/8)
	if nh <= 0 || hd <= 0 || pool <= 0 || k <= 0 || table < pool || read <= 0 || written <= 0 || size <= 0 {
		return dst, fmt.Errorf("layer 5 (operators): paged index entry (layer %d): %d heads x %d, pools of %d, top %d of a table of %d tokens, %d and %d bytes, keys %q",
			l.Layer, nh, hd, pool, k, table, read, written, l.Shape.Dtype)
	}
	tr, err := row(o, Triton)
	if err != nil {
		return dst, err
	}
	g := attnGraph(l, s.Launch)
	d, sp := pageRows(o, s, 1)
	t := max(o.Padded(&s.Counts), 1)
	dst = append(dst, ew(tr, t*read/bf16, t*read, t*written, normRopeOps, 0, g))
	if reused(l, s) {
		return dst, nil
	}
	columns := cdiv(table, pool)
	if d.Bd > 0 {
		visible := max(d.Ctxd/pool, 1)
		width := max(cdiv(d.Bd, max(d.Reqs, 1)), 1) // the rows of a request, scored together
		each := tilesPerProgram(d.Reqs * cdiv(columns, pageScoreKeys))
		tiles, depth := d.Reqs*cdiv(visible, pageScoreKeys), hd
		dst = append(dst, loopOn(o.Row(l), mcsa.TileLoop{Units: d.Reqs * cdiv(columns, pageScoreKeys*each), Steps: tiles, Longest: min(each, cdiv(visible, pageScoreKeys)),
			Rows: nextPow2(max(nh*width, attendHeads)), Cols: pageScoreKeys, Depth: depth, Products: gemmProducts, Threads: pageScoreThreads, Stages: pageScoreStages,
			StepBytes: pageScoreKeys * hd * size, Bytes: d.Reqs*visible*hd*size + d.Bd*(nh*hd*bf16+visible*fp32), Dtype: plan.DtypeBF16, Flags: g | mcsa.FlagRectified | mcsa.FlagSyncTiles}))
		pick, err := pageTopK(o, l, d.Bd, k, columns, div(d.Ctxd, pool), g)
		if err != nil {
			return dst, err
		}
		dst = append(dst, pick)
	}
	if sp.Tokens == 0 {
		return dst, nil
	}
	wide := rup64(div(sp.Longest, pool))
	columns = max(int64(wide), 64)
	chunk := max(pageLogitBytes/(columns*fp32), 1)
	for at := int64(0); at < sp.Tokens; at += chunk {
		rows := min(chunk, sp.Tokens-at)
		part := func(sum int64) int64 { return int64(math.Ceil(div(sum, sp.Tokens) * float64(rows))) }
		cells := part(sp.Cells) / pool // every row of a tile is scored over its request's pools
		units := max(cdiv(rows, pagePromptRows), 1) * cdiv(columns, pagePromptKeys)
		steps := max(cdiv(cells, pagePromptRows*pageScoreKeys), 1)
		dst = append(dst, loopOn(o.Row(l), mcsa.TileLoop{Units: units, Steps: steps, Longest: min(cdiv(columns, pageScoreKeys), pagePromptKeys/pageScoreKeys),
			Rows: pagePromptRows * nh, Cols: pageScoreKeys, Depth: hd, Products: gemmProducts, Threads: pagePromptThreads, Stages: pageScoreStages,
			StepBytes: pageScoreKeys * hd * size, Bytes: min(sp.Rows/pool, steps*pageScoreKeys)*hd*size + rows*nh*hd*bf16 + cells*fp32, Dtype: plan.DtypeBF16, Flags: g | mcsa.FlagRectified}))
		pick, err := pageTopK(o, l, rows, k, columns, div(sp.Pairs, sp.Tokens*pool), g)
		if err != nil {
			return dst, err
		}
		dst = append(dst, pick)
	}
	return dst, nil
}

// splitTile is the keys of a step, the parts of a row's tokens and the warps of vLLM's split attention for programs rows and
// key heads (_select_sm90_config and _select_sm100_config, bf16; ops/qsa.py:603-656@3b3ffc97).
type splitTile struct{ upTo, keys, parts, warps int64 }

var (
	splitTiles9  = []splitTile{{32, 64, 64, 2}, {64, 32, 16, 1}, {256, 32, 8, 1}, {2048, 32, 4, 1}}
	splitTiles10 = []splitTile{{24, 64, 64, 2}, {32, 32, 16, 1}, {64, 32, 8, 1}, {128, 32, 4, 1}, {256, 32, 8, 1}, {512, 64, 4, 2}, {2048, 64, 1, 2}}
	splitDecode  = splitTile{math.MaxInt64, 64, 1, 2}
	splitPrompt  = splitTile{math.MaxInt64, 32, 1, 1}
)

func splitTileAt(programs int64, blackwell, prompt bool) splitTile {
	tiles := splitTiles9
	if blackwell {
		tiles = splitTiles10
	}
	for _, t := range tiles {
		if programs <= t.upTo {
			return t
		}
	}
	if prompt {
		return splitPrompt
	}
	return splitDecode
}

// pageAttention is selectedAttention with SelectPages or SelectPagesGrouped: Shape as there, M the widest selection a row reads and N the tokens a
// pool holds.
// The entry's row is vLLM's split attention, one program a row, key head and part of its tokens, and a merge where there are
// parts; either applies the output gate. The grouped rows of a prompt run on FlashInfer's kernel, whose routes one launch
// writes, between a launch that clears each request's unfinished pool and one that applies the gate.
func pageAttention(o *forward.Lowerer, l *plan.LoweredLayer, s *op.Shape, dst []op.Problem) ([]op.Problem, error) {
	hq, hkv, d, k, pool := int64(l.Shape.Heads), int64(l.Shape.KVHeads), int64(l.Shape.HeadDim), int64(l.Shape.M), int64(l.Shape.N)
	size := int64(l.Shape.Dtype.Bits() / 8)
	if hq <= 0 || hkv <= 0 || hq%hkv != 0 || d <= 0 || k <= 0 || pool <= 0 || size <= 0 || l.Shape.Window > shapeflag.SelectPagesGrouped {
		return dst, fmt.Errorf("layer 5 (operators): paged attention entry (layer %d): %d/%d heads x %d over %d tokens of %q, variant %d", l.Layer, hq, hkv, d, k, l.Shape.Dtype, l.Shape.Window)
	}
	tr, err := row(o, Triton)
	if err != nil {
		return dst, err
	}
	grouped := l.Shape.Window == shapeflag.SelectPagesGrouped
	g := attnGraph(l, s.Launch)
	rows, sp := pageRows(o, s, k)
	pair, heads := attendProducts*hkv*d*size, hq/hkv
	// split is n rows that read tokens tokens together, the longest longest, of which the device holds distinct.
	split := func(n, tokens, longest, distinct int64, prompt bool) {
		t := splitTileAt(n*hkv, grouped, prompt)
		parts := min(t.parts, cdiv(k, t.keys))
		steps := n * cdiv(cdiv(tokens, n), t.keys)
		longest = cdiv(longest, t.keys)
		units := n * hkv * parts
		out := n * hq * d * bf16
		bytes := distinct*pair + out + n*(k/pool)*indexBytes // the queries and the chosen pools
		if parts == 1 {
			bytes += 2 * out // the gate, and the gated output
		} else {
			bytes += n * hq * parts * (d + 1) * fp32
		}
		dst = append(dst, loopOn(o.Row(l), mcsa.TileLoop{Units: units, Steps: max(steps*hkv, 1), Longest: max(cdiv(longest, parts), 1),
			Rows: max(nextPow2(heads), attendHeads), Cols: t.keys, Depth: d, Products: attendProducts, Threads: t.warps * warpThreads, Stages: pageScoreStages,
			StepBytes: attendProducts * t.keys * d * size, Bytes: bytes, Dtype: plan.DtypeBF16, Flags: g | mcsa.FlagSoftmax | mcsa.FlagSyncTiles}))
		if parts > 1 {
			dst = append(dst, ew(tr, n*hq*parts*d, n*hq*parts*(d+1)*fp32+out, out, pageMergeOps, 0, g))
		}
	}
	if rows.Bd > 0 {
		read := min(k, max(rows.Ctxd, 1))
		width := cdiv(rows.Bd, max(rows.Reqs, 1))
		split(rows.Bd, rows.Bd*read, read, rows.Reqs*union(width, k, max(rows.Ctxd, 1)), false)
	}
	switch n := sp.Tokens; {
	case n == 0:
	case !grouped:
		split(n, sp.Read, min(k, sp.Longest), min(sp.Read, sp.Rows), true)
	default:
		fi, err := row(o, PagesFlashInfer)
		if err != nil {
			return dst, err
		}
		groups := cdiv(n, groupRows)
		mean := max(cdiv(sp.Pairs, n), 1)
		loaded := union(groupRows, k, mean)
		out := n * hq * d * bf16
		tile := attendProducts * int64(groupKeys) * d * size
		steps := groups * hkv * cdiv(loaded, groupKeys)
		pools := n * (k / pool) * indexBytes
		dst = append(dst,
			ew(tr, rows.Bp*pair, 0, rows.Bp*pair, 1, 0, g),    // _zero_partial_tail_kernel
			ew(fi, n*(k/pool), pools, pools, expandOps, 0, g), // the groups' routes
			loopOn(fi, mcsa.TileLoop{Units: groups * hkv, Steps: steps, Longest: cdiv(union(groupRows, k, sp.Longest), groupKeys),
				Rows: max(nextPow2(groupRows*heads), groupLeastRows), Cols: groupKeys, Depth: d, Products: attendProducts, Threads: groupThreads, Stages: groupStages,
				StepBytes: tile, Bytes: min(steps*tile, sp.Rows*pair) + 2*out, Dtype: plan.DtypeBF16, Flags: g | mcsa.FlagSoftmax}),
			ew(tr, n*hq*d, 2*out, out, gateOps, 1, g))
	}
	return dst, nil
}
