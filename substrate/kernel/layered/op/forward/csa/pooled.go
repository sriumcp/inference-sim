// Original to blis. EXPERIMENTAL (substrate/registry/experiments/invariance/DESIGN_R4.md §2, Layer 5).
// Attention over the tokens a pooled index selects (Qwen3.8's), read from SGLang c4af57ff
// python/sglang/srt/layers/attention/qsa: qsa_indexer.py (_forward_impl, select_prefill_tokens, select_decode_tokens),
// mqa.py (the scores), sparse_attn.py and fused_kv.py (the attention and the cache rows gathered for it).

package csa

import (
	"fmt"
	"math"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/dispatch"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/facts"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif"
	mcsa "github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/csa"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/motifs"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/op"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/op/forward"
)

// SelectedTriton is the row of the attention over selected tokens that a prefill runs.
var SelectedTriton = Row{"vllm-csrc", "triton.attention[jit]"}

// The variants of a selectedAttention entry (its Shape.Window) for the rows that attend pages.
const (
	// SelectFused: one kernel stores the new keys and values and gathers each row's selected ones, which a paged kernel reads.
	SelectFused = 0
	// SelectApart: the store, the count of each row's tokens and the gather are launches of their own.
	SelectApart = 1
	// SelectVarlen: as SelectApart, with the rows' offsets summed for a kernel over rows of varying length.
	SelectVarlen = 2
)

// ReusedSelection is a pooledIndex entry's Shape.Window where a drafter's passes after its first read the first one's selection.
const ReusedSelection = 1

// The launchers of the scores (mqa.py) and of the prefill's attention (sparse_attn.py _get_best_config).
const (
	scoreKeys, scoreStages   = 64, 3              // block_n, _prefill_num_stages
	pagedThreads, rowThreads = 128, 512           // the paged kernel's, the prefill's
	pagedLevels, pagedWaves  = 1 | 1<<4 | 1<<8, 4 // _DECODE_CTAS_PER_ROW_LEVELS (1, 16, 256)
	rowLevels, rowWaves      = 1<<7 - 1, 2        // _PREFILL_KEY_SPLIT_LEVELS (1 to 64)
	blockHeads               = 128                // the query heads of a CTA: 32 rows of 4
	leastChunk               = 32                 // _qsa_prefill_row_chunk_size: a multiple of 32 rows
	chunkBytes               = 128 * 1024 * 1024  // whose scores take at most this
	expandOps                = 4                  // a token of a selected pool: its pool, its offset, the tail and the bound
	attendHeads              = 16                 // BLOCK_M
	attendProducts           = 2                  // the scores, and the values under them
	normRopeOps              = 9                  // an RMSNorm and a rotary embedding
	warpThreads              = 32
)

// attendTile is the keys, warps and stages of the prefill's attention by the step's tokens.
type attendTile struct{ upTo, keys, warps, stages int64 }

var attendTiles = [...]attendTile{{32, 32, 8, 2}, {64, 64, 8, 2}, {128, 64, 4, 2}, {512, 32, 4, 2}, {math.MaxInt64, 16, 1, 2}}

func attendTileAt(tokens int64) attendTile {
	i := 0
	for tokens > attendTiles[i].upTo {
		i++
	}
	return attendTiles[i]
}

// requests is the requests whose rows Paged counts.
func requests(s *op.Shape) int64 {
	n, _, listed := forward.VerifiesOf(s)
	if n > 0 && listed == len(s.Prefill) {
		return n + int64(s.Decodes.Count)
	}
	return int64(s.Decodes.Count)
}

func loopOn(r facts.RowID, l mcsa.TileLoop) op.Problem {
	return tagged(r, dispatch.ProblemAttention, mcsa.KernelTileLoop, l.Shape())
}

// reused is whether the step's pass reads a selection made before it.
func reused(l *plan.LoweredLayer, s *op.Shape) bool {
	return l.Shape.Window == ReusedSelection && s.Pass > 1
}

// pooledIndex (RolePooledIndex): the projection of the index's queries and keys, their norms and rotary embedding, the pooled
// keys, the scores of every pool a token may read and the choice of its best. Shape: Heads and HeadDim the index's query
// heads, N those heads padded for the paged kernel, KVHeads the tokens a pool holds, M the pools chosen, K the hidden size,
// Dtype the stored keys', Window ReusedSelection. A paged row is a query of its own, unscored where its pools all fit. A
// captured step of few tokens runs it on the auxiliary stream, beside the layer's projection.
func pooledIndex(o *forward.Lowerer, l *plan.LoweredLayer, s *op.Shape, dst []op.Problem) ([]op.Problem, error) {
	nh, hd, padded, pool, k, h := int64(l.Shape.Heads), int64(l.Shape.HeadDim), int64(l.Shape.N), int64(l.Shape.KVHeads), int64(l.Shape.M), int64(l.Shape.K)
	size := int64(l.Shape.Dtype.Bits() / 8)
	if nh <= 0 || hd <= 0 || padded < nh || pool <= 0 || k <= 0 || h <= 0 || size <= 0 || nh > blockHeads {
		return dst, fmt.Errorf("layer 5 (operators): pooled index entry (layer %d): %d of %d heads x %d, pools of %d, top %d, hidden %d, keys %q", l.Layer, nh, padded, hd, pool, k, h, l.Shape.Dtype)
	}
	if reused(l, s) {
		return dst, nil
	}
	cb, err := row(o, dsaCublas)
	if err != nil {
		return dst, err
	}
	tr, err := row(o, Triton)
	if err != nil {
		return dst, err
	}
	tk, err := row(o, dsaTopK)
	if err != nil {
		return dst, err
	}
	g, first := attnGraph(l, s.Launch), len(dst)
	bd, ctx, sp := Paged(s, k*pool)
	t := max(o.Padded(&s.Counts), 1)
	var project op.Problem
	project.Row = cb
	project.Desc = dispatch.ProblemDesc{Kind: dispatch.ProblemGEMM, Shape: motif.Shape{M: t, N: (nh + 1) * hd, K: h, In: plan.DtypeBF16, Out: plan.DtypeBF16, Flags: g}}
	stored := cdiv(t, pool)
	if g != 0 || bd > 0 {
		stored = t // a paged row completes at most one pool, and a captured step writes a slot for every row
	}
	dst = append(dst, project,
		ew(tr, t*(nh+1)*hd, t*(nh+1)*hd*bf16, t*(nh+1)*hd*bf16, normRopeOps, 0, g),     // the queries, and the raw key into its ring
		ew(tr, stored*pool*hd, stored*pool*hd*bf16, stored*hd*size, normRopeOps, 0, g)) // the pools' means
	if length := ctx / pool; bd > 0 && length > k {
		steps := cdiv(length, scoreKeys)
		keys := max(requests(s), 1) * length * hd * size
		dst = append(dst, loopOn(o.Row(l), mcsa.TileLoop{Units: bd, Steps: bd * steps, Longest: steps, Levels: pagedLevels, Waves: pagedWaves,
			Rows: padded, Cols: scoreKeys, Depth: hd, Products: gemmProducts, Threads: pagedThreads, Stages: 1, StepBytes: scoreKeys * hd * size,
			Bytes: keys + bd*(padded*hd*bf16+length*fp32), Dtype: l.Shape.Dtype, Flags: g | mcsa.FlagRectified | mcsa.FlagSyncTiles}))
	}
	if bd > 0 { // the choice is made whether or not the pools fit
		dst = append(dst, tagged(tk, dispatch.ProblemReduction, mcsa.KernelFastTopK, motif.Shape{M: bd, N: k, Batch: mcsa.Bits(div(max(ctx/pool, 1), 1)), Flags: g}))
	}
	if sp.Tokens > 0 {
		dst = prefillScores(o.Row(l), tr, tk, l, &sp, g, dst)
	}
	if motifs.Graph(&motif.Shape{Flags: g}) != 0 && t < dualStreamTokens {
		for i := first; i < len(dst); i++ {
			dst[i].Stream = 1
		}
	}
	return dst, nil
}

// prefillScores are a prefill's scores, choice and token slots, in chunks of rows whose scores fit chunkBytes.
func prefillScores(own, tr, tk facts.RowID, l *plan.LoweredLayer, sp *Spans, g uint32, dst []op.Problem) []op.Problem {
	nh, hd, pool, k := int64(l.Shape.Heads), int64(l.Shape.HeadDim), int64(l.Shape.KVHeads), int64(l.Shape.M)
	size := int64(l.Shape.Dtype.Bits() / 8)
	width, slots := max(sp.Longest/pool, 1), k*pool+pool-1
	dst = append(dst, ew(tr, sp.Rows/pool*hd, sp.Rows/pool*hd*size, sp.Rows/pool*hd*size, 1, 0, g)) // every request's keys, packed
	chunk := min(max(chunkBytes/(fp32*width)/leastChunk*leastChunk, leastChunk), sp.Tokens)
	block := blockHeads / nh
	for at := int64(0); at < sp.Tokens; at += chunk {
		rows := min(chunk, sp.Tokens-at)
		part := func(sum int64) int64 { return int64(math.Ceil(div(sum, sp.Tokens) * float64(rows))) }
		blocks, cells := cdiv(rows, block), part(sp.Cells)/pool
		steps := max(cdiv(cells, block*scoreKeys), blocks)
		dst = append(dst,
			loopOn(own, mcsa.TileLoop{Units: blocks, Steps: steps, Longest: cdiv(width, scoreKeys), Levels: rowLevels, Waves: rowWaves, Capped: true,
				Rows: block * nh, Cols: scoreKeys, Depth: hd, Products: gemmProducts, Threads: rowThreads, Stages: scoreStages, StepBytes: scoreKeys * hd * size,
				Bytes: min(sp.Rows/pool, steps*scoreKeys)*hd*size + rows*nh*hd*bf16 + cells*fp32, Dtype: l.Shape.Dtype, Flags: g | mcsa.FlagRectified}),
			ew(tr, rows*width, rows*width*fp32, rows*width*fp32, 1, 0, g)) // the scores' scale, over the whole chunk
		if long := part(sp.Long); long > 0 {
			dst = append(dst, tagged(tk, dispatch.ProblemReduction, mcsa.KernelFastTopK, motif.Shape{M: long, N: k, Batch: meanOf(sp.LongPairs, sp.Long*pool), Flags: g}))
		}
		dst = append(dst, ew(tr, rows*slots, rows*k*fp32, rows*slots*fp32, expandOps, 0, g), ew(tr, rows*slots, rows*slots*fp32, rows*slots*fp32, 1, 0, g))
	}
	return dst
}

// pooledKey: what pooledIndex reads of a step.
func pooledKey(o *forward.Lowerer, l *plan.LoweredLayer, s *op.Shape) (op.ContextKey, bool) {
	if reused(l, s) {
		return op.ContextKey{-1}, true
	}
	bd, ctx, sp := Paged(s, int64(l.Shape.M)*int64(l.Shape.KVHeads))
	return op.ContextKey{o.Padded(&s.Counts), bd, ctx, requests(s), sp.Tokens, sp.Cells, sp.Long, sp.LongPairs, sp.Longest, sp.Rows}, true
}

// selectedAttention (RoleSelectedAttention): Heads query and KVHeads key heads of HeadDim over at most M selected tokens a
// row, from a cache of Dtype; Window how a paged row's tokens reach its kernel. The entry's row is the paged rows' kernel.
func selectedAttention(o *forward.Lowerer, l *plan.LoweredLayer, s *op.Shape, dst []op.Problem) ([]op.Problem, error) {
	hq, hkv, d, k := int64(l.Shape.Heads), int64(l.Shape.KVHeads), int64(l.Shape.HeadDim), int64(l.Shape.M)
	size := int64(l.Shape.Dtype.Bits() / 8)
	if hq <= 0 || hkv <= 0 || d <= 0 || k <= 0 || size <= 0 || l.Shape.Window < SelectFused || l.Shape.Window > SelectVarlen {
		return dst, fmt.Errorf("layer 5 (operators): selected attention entry (layer %d): %d/%d heads x %d over %d tokens of %q, variant %d", l.Layer, hq, hkv, d, k, l.Shape.Dtype, l.Shape.Window)
	}
	tr, err := row(o, Triton)
	if err != nil {
		return dst, err
	}
	g := attnGraph(l, s.Launch)
	bd, ctx, sp := Paged(s, k)
	kv := attendProducts * hkv * d // the elements of a token's keys and values
	store := func(rows int64) op.Problem { return ew(tr, rows*kv, rows*kv*bf16, rows*kv*size, 1, 0, g) }
	if bd > 0 {
		read := min(k, ctx)
		take := bd * read * kv
		cache := l.Shape.Dtype
		switch l.Shape.Window {
		case SelectFused:
			dst = append(dst, ew(tr, take+bd*kv, take*size+bd*kv*bf16, take*size+bd*kv*size, 1, 0, g))
		default:
			dst = append(dst, store(bd), ew(tr, bd*k, bd*k*fp32, bd*fp32, 1, 0, g))
			if l.Shape.Window == SelectVarlen {
				dst = append(dst, ew(tr, bd, bd*fp32, bd*fp32, 1, 0, g))
				cache = plan.DtypeBF16
			}
			dst = append(dst, ew(tr, take, take*size, take*int64(cache.Bits()/8), 1, 0, g))
		}
		var p op.Problem
		p.Row = o.Row(l)
		p.Desc = dispatch.ProblemDesc{Kind: dispatch.ProblemAttention, Shape: motif.Shape{Batch: bd, M: 1, K: read, N: d, Groups: hq<<16 | hkv,
			In: cache, Out: cache, Flags: g, Wide: [3]int64{1, read, bd}}}
		dst = append(dst, p)
	}
	if sp.Tokens > 0 {
		own, err := row(o, SelectedTriton)
		if err != nil {
			return dst, err
		}
		dst = append(dst, store(sp.Tokens))
		if sp.Rows > sp.Tokens { // a cached prefix: every request's keys and values are packed first
			dst = append(dst, ew(tr, sp.Rows*kv, sp.Rows*kv*size, sp.Rows*kv*size, 1, 0, g))
		}
		c, heads := attendTileAt(sp.Tokens), max(attendHeads, hq/hkv)
		units := sp.Tokens * hkv
		steps := max(int64(math.Ceil(div(sp.Read, sp.Tokens*c.keys))), 1)
		gathered := sp.Read * kv * size
		dst = append(dst, loopOn(own, mcsa.TileLoop{Units: units, Steps: units * steps, Longest: cdiv(min(k, sp.Longest), c.keys),
			Rows: heads, Cols: c.keys, Depth: d, Products: attendProducts, Threads: c.warps * warpThreads, Stages: c.stages, StepBytes: attendProducts * c.keys * d * size,
			Bytes: min(gathered, sp.Rows*kv*size) + sp.Tokens*(attendProducts*hq*d*bf16+k*fp32), Dtype: plan.DtypeBF16, Flags: g | mcsa.FlagSoftmax | mcsa.FlagSyncTiles}))
	}
	return dst, nil
}

// selectedKey: what selectedAttention reads of a step.
func selectedKey(_ *forward.Lowerer, l *plan.LoweredLayer, s *op.Shape) (op.ContextKey, bool) {
	bd, ctx, sp := Paged(s, int64(l.Shape.M))
	return op.ContextKey{bd, ctx, sp.Tokens, sp.Read, sp.Longest, sp.Rows}, true
}

func init() {
	forward.RegisterRole(plan.RolePooledIndex, forward.Role{Context: pooledIndex, Class: classOf, Key: pooledKey})
	forward.RegisterRole(plan.RoleSelectedAttention, forward.Role{Context: selectedAttention, Class: classOf, Key: selectedKey})
}
