// Original to blis. EXPERIMENTAL (substrate/registry/experiments/invariance/DESIGN_R4.md §2, Layer 5).
// MiniMax-M3's block-sparse attention, read from vLLM 4080263b vllm/models/minimax_m3/nvidia/indexer_msa.py
// (MiniMaxM3IndexerMSAImpl.forward), nvidia/sparse_attention_msa.py and common/ops/sparse_attn.py.

package csa

import (
	"fmt"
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

// ScoreBuffer is the entry's Shape.M where one buffer holds every token's scores (motif/csa FlagScoreBuffer).
const ScoreBuffer = 1

// blockSparse (RoleBlockSparseAttention). Shape: Heads the query heads, KVHeads the key-value heads, HeadDim, Window the
// blocks a token reads, Dtype the cache's, K the bytes of a cached index key. Outside a full graph its Python work goes on the step's host channel.
func blockSparse(o *forward.Lowerer, l *plan.LoweredLayer, s *op.Shape, dst []op.Problem) ([]op.Problem, error) {
	hq, hk, d, top := int64(l.Shape.Heads), int64(l.Shape.KVHeads), int64(l.Shape.HeadDim), int64(l.Shape.Window)
	size := int64(l.Shape.Dtype.Bits() / 8)
	key := int64(l.Shape.K)
	if hq <= 0 || hk <= 0 || d <= 0 || top <= 0 || size <= 0 || key <= 0 {
		return dst, fmt.Errorf("layer 5 (operators): block-sparse attention entry (layer %d): heads %d/%d, head dim %d, blocks %d, cache %q, index key of %d bytes",
			l.Layer, hq, hk, d, top, l.Shape.Dtype, key)
	}
	r, g := o.Row(l), attnGraph(l, s.Launch)
	if g == 0 {
		h, err := row(o, engineHost)
		if err != nil {
			return dst, err
		}
		e := &o.Plan.HostActions.EagerAttention
		var host op.Problem
		host.Row = h
		host.Desc = dispatch.ProblemDesc{Kind: dispatch.ProblemNone, Shape: motif.Shape{M: int64(math.Round(e.Ops)), HostViews: int64(math.Round(e.Views)),
			HostFrames: int64(math.Round(e.Frames)), Groups: motif.HostStep}}
		dst = append(dst, host)
	}
	form := uint32(0)
	if l.Shape.M == ScoreBuffer {
		form = mcsa.FlagScoreBuffer
	}
	run := func(k facts.KernelID, p motif.Shape) {
		p.N, p.Flags = hk, g|form
		dst = append(dst, tagged(r, dispatch.ProblemAttention, k, p))
	}
	sp, bd := SpansOf(s, top*keyBlock), int64(s.Decodes.Count)
	ctx := int64(s.Decodes.Context)
	if bd > 0 {
		run(mcsa.KernelBlockScoreDecode, motif.Shape{M: bd, K: ctx, Batch: ctx * key})
	}
	if sp.Tokens > 0 {
		run(mcsa.KernelBlockScore, motif.Shape{M: sp.Tokens, K: sp.Pairs})
	}
	run(mcsa.KernelBlockTopK, motif.Shape{M: bd, K: sp.Tokens})
	if bd > 0 {
		mean := (ctx + bd - 1) / bd
		run(mcsa.KernelBlockAttendDecode, motif.Shape{M: bd, Groups: hq, K: mcsa.Bits(div(min((mean+keyBlock-1)/keyBlock, top)*keyBlock, 1)),
			Batch: min(ctx, bd*top*keyBlock) * 2 * hk * d * size})
	}
	if sp.Tokens > 0 {
		run(mcsa.KernelBlockLists, motif.Shape{M: int64(len(s.Prefill))})
		run(mcsa.KernelBlockAttend, motif.Shape{M: sp.Tokens, Groups: hq, K: sp.Read})
	}
	return dst, nil
}

// blockSparseKey: the decode rows and their keys, and the prefill's Spans.
func blockSparseKey(o *forward.Lowerer, l *plan.LoweredLayer, s *op.Shape) (op.ContextKey, bool) {
	sp := SpansOf(s, int64(l.Shape.Window)*keyBlock)
	return op.ContextKey{int64(s.Decodes.Count), int64(s.Decodes.Context), sp.Tokens, sp.Pairs, sp.Read, int64(len(s.Prefill))}, true
}

func init() {
	forward.RegisterRole(plan.RoleBlockSparseAttention, forward.Role{Context: blockSparse, Class: classOf, Key: blockSparseKey})
}
