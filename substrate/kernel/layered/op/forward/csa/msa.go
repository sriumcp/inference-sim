// Original to blis. EXPERIMENTAL (substrate/registry/experiments/invariance/DESIGN_R4.md §2, Layer 5).
// MiniMax-M3's block-sparse attention, read from vLLM 4080263b vllm/models/minimax_m3/nvidia/indexer_msa.py
// (MiniMaxM3IndexerMSAImpl.forward), nvidia/sparse_attention_msa.py and common/ops/sparse_attn.py.

package csa

import (
	"fmt"
	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan/shapeflag"
	"math"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/dispatch"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/facts"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif"
	mcsa "github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/csa"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/op"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/op/forward"
)

// keyBlock is the keys of one block (PAGE_SIZE, indexer_msa.py).
const keyBlock = 128

// blockSparse (RoleBlockSparseAttention). Shape: Heads the query heads, KVHeads the key-value heads, HeadDim, Window the
// blocks a token reads, Dtype the cache's, K the bytes of a cached index key, M the kernels (0 the MSA library's, ScoreBuffer,
// TritonBlocks with or without TritonTiled, TritonScore). Outside a full graph its Python work goes on the step's host channel: the entry's EagerHost
// terms, whose prefill and decode rows are those of the kernels below, or the plan's EagerAttention where it states none.
func blockSparse(o *forward.Lowerer, l *plan.LoweredLayer, s *op.Shape, dst []op.Problem) ([]op.Problem, error) {
	hq, hk, d, top := int64(l.Shape.Heads), int64(l.Shape.KVHeads), int64(l.Shape.HeadDim), int64(l.Shape.Window)
	kv := keysAndValues(l)
	key := int64(l.Shape.K)
	if hq <= 0 || hk <= 0 || d <= 0 || top <= 0 || kv <= 0 || key <= 0 {
		return dst, fmt.Errorf("layer 5 (operators): block-sparse attention entry (layer %d): heads %d/%d, head dim %d, blocks %d, cache %q, index key of %d bytes",
			l.Layer, hq, hk, d, top, l.Shape.Dtype, key)
	}
	r, g := o.Row(l), attnGraph(l, s.Launch)
	reqs, rows, ctx, sp, lists := blockRows(s, top)
	if g == 0 {
		h, err := row(o, engineHost)
		if err != nil {
			return dst, err
		}
		e := o.Plan.HostActions.EagerAttention
		if len(l.EagerHostTerms()) > 0 {
			for _, t := range l.EagerHostTerms() {
				if t.MinTokens != 0 || t.MaxTokens != 0 { // blockSparseKey does not hold the step's padded tokens
					return dst, fmt.Errorf("layer 5 (operators): block-sparse attention entry (layer %d): a host term bounded by tokens", l.Layer)
				}
			}
			e = eagerCount(l, 0, Geometry{Bd: rows, Bp: lists})
		}
		var host op.Problem
		host.Row = h
		host.Desc = dispatch.ProblemDesc{Kind: dispatch.ProblemNone, Shape: motif.Shape{M: int64(math.Round(e.Ops)), HostViews: int64(math.Round(e.Views)),
			HostFrames: int64(math.Round(e.Frames)), Groups: motif.HostStep}}
		dst = append(dst, host)
	}
	if l.Shape.M&^shapeflag.TritonTiled == shapeflag.TritonBlocks {
		return blockTriton(o, l, s, r, g, dst)
	}
	variant := l.Shape.M &^ (shapeflag.TritonDecode | shapeflag.FillsBuffer)
	run := func(dst []op.Problem, k facts.KernelID, p motif.Shape) []op.Problem {
		if p.M == 0 { // a rank without rows beside busy ones
			return dst
		}
		p.N, p.Flags = hk, g
		return append(dst, tagged(r, dispatch.ProblemAttention, k, p))
	}
	var triton tritonBlocks // what the engine runs in Triton: the decode rows' attention, and unless one buffer holds every row's scores, theirs and every row's top-k
	inTriton := l.Shape.M&shapeflag.TritonDecode != 0
	if inTriton {
		var err error
		if triton, err = newTritonBlocks(o, l, r, g); err != nil {
			return dst, err
		}
	}
	chunked := inTriton && variant != shapeflag.ScoreBuffer
	bd := rows // the decode kernels give each row a program of its own; a request's rows share its cached keys
	if bd > 0 && chunked {
		dst = triton.score(dst, reqs, rows, ctx)
	} else if bd > 0 {
		dst = run(dst, mcsa.KernelBlockScoreDecode, motif.Shape{M: bd, Batch: ctx * key})
	}
	if packed(l) && sp.Tokens > 0 { // the prefill's score kernel reads FP8: every cached index key is unpacked first
		dst = append(dst, ew(r, sp.Rows*d, sp.Rows*key, sp.Rows*d, unpackOps, 0, g))
	}
	if sp.Tokens > 0 {
		if variant == shapeflag.TritonScore {
			dst = append(dst, tritonScore(s, &sp, r, g, hk, key))
		} else {
			dst = run(dst, mcsa.KernelBlockScore, motif.Shape{M: sp.Tokens, K: sp.Pairs, Batch: sp.Rows * key, Wide: [3]int64{sp.Longest}})
		}
	}
	switch {
	case !chunked:
		long := sp.Long
		if bd > 0 && ctx/reqs > top*keyBlock {
			long += bd
		}
		var fills int64
		if l.Shape.M&shapeflag.FillsBuffer != 0 {
			fills = 1
		}
		dst = run(dst, mcsa.KernelBlockTopK, motif.Shape{M: bd + sp.Tokens, K: long, Wide: [3]int64{fills}})
	default:
		if bd > 0 {
			dst = triton.choose(dst, reqs, rows, ctx)
		}
		if sp.Tokens > 0 {
			dst = triton.selectPrefill(dst, &sp)
		}
	}
	if bd > 0 && inTriton {
		dst = triton.attend(dst, reqs, rows, ctx)
	} else if bd > 0 {
		dst = run(dst, mcsa.KernelBlockAttendDecode, motif.Shape{M: bd, K: min(decodeBlocks(ctx, reqs), top), Batch: min(ctx, bd*top*keyBlock) * kv})
	}
	if sp.Tokens > 0 {
		read := sp.Long*top + blocksIn(sp.Read-sp.Long*top*keyBlock, sp.Tokens-sp.Long, keyBlock)
		dst = run(dst, mcsa.KernelBlockLists, motif.Shape{M: sp.Tokens})
		dst = run(dst, mcsa.KernelBlockAttend, motif.Shape{M: sp.Tokens, Groups: hq, K: read, Batch: min(sp.Rows, sp.Read) * kv,
			Wide: [3]int64{blocksIn(sp.Rows, lists, keyBlock), cdiv(sp.Tokens, lists)}})
	}
	return dst, nil
}

// packed is whether the entry's cache is NVFP4: SGLang's MiniMaxM3Nvfp4KVPool, 16 elements in 9 bytes, which the decode's
// kernels and the prefill's attention read as it is (python/sglang/srt/layers/attention/minimax_sparse_ops/msa_plan.py@c4af57ff).
func packed(l *plan.LoweredLayer) bool { return l.Shape.Dtype == plan.DtypeNVFP4 }

// unpackOps is the CUDA-core work per element unpacked from NVFP4.
const unpackOps = 4

// keysAndValues is the bytes of a token's cached keys and values.
func keysAndValues(l *plan.LoweredLayer) int64 {
	n := 2 * int64(l.Shape.KVHeads) * int64(l.Shape.HeadDim)
	if packed(l) {
		return n * 9 / 16
	}
	return n * int64(l.Shape.Dtype.Bits()/8)
}

// blockRows is the step as the implementation's forward splits it (sparse_attention_msa.py forward): requests on the
// decode kernels with their rows and the sum of their contexts, and the others' Spans and count. The verifies of a step
// with no other rows run on the decode kernels (decode_query_len); beside others they are prefill rows.
func blockRows(s *op.Shape, top int64) (reqs, rows, ctx int64, sp Spans, lists int64) {
	reqs, ctx = int64(s.Decodes.Count), int64(s.Decodes.Context)
	rows = reqs
	vn, vw, listed := forward.VerifiesOf(s)
	if vn > 0 && reqs == 0 && listed == len(s.Prefill) {
		ctx = int64(s.Verifies.Context)
		for _, r := range s.Prefill {
			ctx += int64(r.Computed + r.Scheduled)
		}
		return vn, vn * vw, ctx, sp, 0
	}
	return reqs, rows, ctx, SpansOf(s, top*keyBlock), int64(len(s.Prefill) + s.Verifies.Count)
}

// halfWord packs two counts of a step, each far below 2^32, in one word of a key.
const halfWord = 32

// blockSparseKey: what blockRows gives, and for the Triton kernels every span and the query tiles.
func blockSparseKey(o *forward.Lowerer, l *plan.LoweredLayer, s *op.Shape) (op.ContextKey, bool) {
	reqs, rows, ctx, sp, lists := blockRows(s, int64(l.Shape.Window))
	if l.Shape.M&shapeflag.TritonTiled != 0 {
		return tiledKey(l, s, reqs, rows, ctx, &sp, lists), true
	}
	if v := l.Shape.M &^ shapeflag.FillsBuffer; v != shapeflag.LibraryBlocks && v != shapeflag.ScoreBuffer && v != shapeflag.ScoreBuffer|shapeflag.TritonDecode {
		tiles, scored := queryTiles(s)
		return op.ContextKey{reqs<<halfWord | rows, ctx, sp.Tokens, sp.Pairs, sp.Read, sp.Long, sp.Longest, sp.Rows, tiles<<halfWord | lists, scored}, true
	}
	return op.ContextKey{reqs, rows, ctx, sp.Tokens, sp.Pairs, sp.Read, sp.Long, sp.Longest, sp.Rows, lists}, true
}

func init() {
	forward.RegisterRole(plan.RoleBlockSparseAttention, forward.Role{Context: blockSparse, Class: eagerClass, Key: blockSparseKey})
}
