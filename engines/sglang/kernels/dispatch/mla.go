// Original to blis-sglang. EXPERIMENTAL (substrate/registry/experiments/invariance/DESIGN_R4.md §2, Layer 4).
// SGLang c4af57ff's dense latent attention on attention_backend fa3 (FlashAttentionBackend over
// kernels-community/sgl-flash-attn3 v1): the absorbed path (forward_extend and forward_decode with
// qv = q_nope, layers/attention/flashattention_backend.py:2670-2700), the MHA prefill and its
// context pass. SGLang passes num_splits = 0 (:374-378, not deterministic), so FA3's own heuristic
// bounds the splits at 128 on every step, graphed or not; vLLM caps them at 32 in a graph and 1
// outside (engines/vllm/kernels/mla).
//
// The split and tile arithmetic is FlashAttention 3's hopper code (heuristics.h:24-58
// num_splits_heuristic, flash_prepare_scheduler.cu:146-158 the varlen split, tile_size.h: hdim 64 /
// dv 512 runs 64 x 64, hdim 192 runs 128 x 128), read at vllm-flash-attn 8bfb5666 as round 3 ports
// it (breadth/lower_mla.py fa_splits_static, fa_splits_dynamic, :487-511). sgl-flash-attn3 v1 is a
// hub branch that names no commit (engines/sglang/kernels/coverage.json), so that the two builds
// share this code is assumed (kernels/BASIS.md).

// Package dispatch is SGLang's Layer 4: the rules of the rows SGLang's own kernels and its pinned
// libraries run on, composed by the engine's assembly (cmd/sglang_engine.go) ahead of the
// libraries' shared sets (cuBLAS, NCCL) and the streaming rule.
package dispatch

import (
	"fmt"

	"github.com/inference-sim/inference-sim/substrate/kernel/layered/dispatch"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/dispatch/cublas"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/dispatch/rules"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/facts"
	mm "github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/mla"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/motifs"
)

// The tiles FA3 instantiates for the latent and the MHA head dims, its split bound with num_splits
// 0, the varlen prepare's batch bound and the fewest KV blocks it splits.
const (
	absorbedTile = 64
	prefillTile  = 128
	maxSplits    = 128
	prepareRows  = 992
	splitBlocks  = 4
)

// mlaAttention chooses tile and splits for a latent-attention problem: the absorbed path
// (mla.FlagAbsorbed), the context pass over a cached prefix (mla.FlagContext, one split) or the
// MHA prefill over the new tokens.
func mlaAttention(q *dispatch.Query, _ dispatch.Env) (dispatch.KernelChoice, error) {
	s := &q.Desc.Shape
	if q.Desc.Kind != dispatch.ProblemAttention || q.Ctx.SMs <= 0 {
		return dispatch.KernelChoice{}, fmt.Errorf("layer 4 (sglang fa3): %s: latent attention needs an attention problem and SMs (kind %d, SMs %d)", q.Row, q.Desc.Kind, q.Ctx.SMs)
	}
	sms := int64(q.Ctx.SMs)
	hq, hk := s.Groups>>16, s.Groups&0xffff
	b, lq, lk := s.Batch, s.M, s.K
	if b <= 0 || lq <= 0 || lk <= 0 || hq <= 0 || hk <= 0 {
		return dispatch.KernelChoice{}, fmt.Errorf("layer 4 (sglang fa3): %s: latent attention shape %+v", q.Row, *s)
	}
	inst := func(k facts.KernelID, tile, split int64) dispatch.KernelChoice {
		return dispatch.NewKernelChoice(facts.Instance{Kernel: k, Tile: [3]uint16{uint16(tile), uint16(tile), 0}, Split: uint16(split)})
	}
	switch {
	case s.Flags&mm.FlagAbsorbed != 0 && hk == 1:
		mt, _, _ := mm.TileBlocks(lq, lk, hq, absorbedTile, absorbedTile, true, true)
		return inst(mm.KernelAbsorbed, absorbedTile, Splits(b, 1, mt, motifs.Cdiv(lk, absorbedTile), maxSplits, sms)), nil
	case s.Flags&mm.FlagContext != 0 && hk == hq:
		return inst(mm.KernelContext, prefillTile, 1), nil
	case hk == hq && lq == lk:
		mt, _, _ := mm.TileBlocks(lq, lk, 1, prefillTile, prefillTile, false, true)
		return inst(mm.KernelPrefill, prefillTile, Splits(b, hk, mt, motifs.Cdiv(lk, prefillTile), maxSplits, sms)), nil
	}
	return dispatch.KernelChoice{}, fmt.Errorf("layer 4 (sglang fa3): %s: latent attention heads %d/%d", q.Row, hq, hk)
}

// plannedMLA is FlashInfer's planned latent attention (layers/attention/flashinfer_mla_backend.py): its FA3 path on compute
// capability 9, priced as mlaAttention, and its FA2 path on 10, whose schedule the plan fixes (mla.KernelPlannedFA2).
func plannedMLA(q *dispatch.Query, env dispatch.Env) (dispatch.KernelChoice, error) {
	if q.Row.Arch != "sm_100a" {
		return mlaAttention(q, env)
	}
	if s := &q.Desc.Shape; q.Desc.Kind != dispatch.ProblemAttention || s.Flags&mm.FlagAbsorbed == 0 || s.Flags&motifs.FlagGraph != 0 {
		return dispatch.KernelChoice{}, fmt.Errorf("layer 4 (sglang flashinfer): %s: only an eager absorbed prefill is lowered on compute capability 10 (kind %d, flags %#x)", q.Row, q.Desc.Kind, s.Flags)
	}
	return dispatch.NewKernelChoice(facts.Instance{Kernel: mm.KernelPlannedFA2}), nil
}

// staticSplits is num_splits_heuristic with the KV inside L2: one split once the CTAs fill 80% of
// the SMs or the KV spans at most four blocks, else the fewest splits within 85% of the best wave
// efficiency (as integer fractions).
func staticSplits(total, nb, bound, sms int64) int64 {
	if 10*total >= 8*sms || nb <= splitBlocks {
		return 1
	}
	ms := min(bound, sms, nb)
	eff := func(s int64) (int64, int64) { w := total * s; return w, sms * motifs.Cdiv(w, sms) }
	bn, bd := eff(1)
	for s := int64(2); s <= ms; s++ {
		if n, d := eff(s); n*bd > bn*d {
			bn, bd = n, d
		}
	}
	for s := int64(1); s <= ms; s++ {
		if n, d := eff(s); 100*n*bd >= 85*bn*d {
			return s
		}
	}
	return 1
}

// Splits is the static bound at batch 1 (total = hk · m-tiles), then the varlen prepare's split of
// the blocks per SM, ceil(b·mt·nb·1.1·hk / SMs); batches over 992 run no split.
func Splits(b, hk, mt, nb, bound, sms int64) int64 {
	st := staticSplits(hk*mt, nb, bound, sms)
	if st <= 1 || b > prepareRows {
		return 1
	}
	bps := motifs.Cdiv(b*mt*nb*11*hk, 10*sms)
	return max(min(motifs.Cdiv(nb, max(bps, 1)), st), 1)
}

// mlaGuard answers a problem marked mla.FlagMLA with r and any other with other.
func mlaGuard(r, other rules.Rule) rules.Rule {
	return func(q *dispatch.Query, env dispatch.Env) (dispatch.KernelChoice, error) {
		if q.Desc.Shape.Flags&mm.FlagMLA != 0 {
			return r(q, env)
		}
		if other == nil {
			return dispatch.KernelChoice{}, fmt.Errorf("layer 4 (sglang): %s has no rule for a problem not marked latent", q.Row)
		}
		return other(q, env)
	}
}

// cublasRule is the shared cuBLAS rule of the precompiled cuBLASLt row, behind SGLang's own kernels for small products, with the latent path's
// batched matmuls (torch.bmm over the heads) answered as mla.KernelBMM.
func cublasRule() rules.Rule {
	return mlaGuard(rules.Fixed(mm.KernelBMM), bf16Rule(cublas.Set().ByRow[rules.RowKey{Library: cublas.Library, Variant: cublas.Precompiled}]))
}
