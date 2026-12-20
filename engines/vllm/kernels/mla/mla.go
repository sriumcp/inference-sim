// Original to blis-vllm. EXPERIMENTAL (substrate/registry/experiments/invariance/DESIGN_R4.md §2, Layer 4).
// vLLM 0.35.0's dense latent-attention kernels (FLASH_ATTN_MLA, the MLA prefill backend FLASH_ATTN on
// sm90, the latent KV write and the absorbed torch.bmm) as Layer 4 rules, porting round 3's per-call
// decisions at 88021c79a: breadth/lower_mla.py fa3_mla_absorbed (tile 64 x 64, :563-582),
// fa3_mha_prefill (tile 128 x 128, :585-603), fa_splits_static and fa_splits_dynamic (:487-511), and
// step/recipes/_arch_kimi.py dec (the static split bound, :178-180). Sources at vLLM 3b3ffc97:
// vllm/v1/attention/backends/mla/flashattn_mla.py:140-266 (max_num_splits 32 when the decode tokens
// are within the largest capture size, else 1), vllm-flash-attn 8bfb5666 hopper/heuristics.h:24-58
// (num_splits_heuristic), hopper/flash_prepare_scheduler.cu:146-158 (the varlen split; batches over
// 992 take the multi-CTA prepare, splits 1), hopper/tile_size.h (hdim 64 / dv 512: 64 x 64; hdim 192:
// 128 x 128).

// Package mla is the rules of the latent-attention problems. They run on rows other kernels share
// (FA3, the KV-cache write, cuBLAS); a problem marked mla.FlagMLA is answered here and every other
// problem by the row's own rule, so the engine composes Set ahead of those rows' sets.
package mla

import (
	"fmt"

	"github.com/inference-sim/inference-sim/substrate/kernel/layered/dispatch"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/dispatch/cublas"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/dispatch/rules"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/facts"
	mm "github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/mla"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/motifs"

	"github.com/inference-sim/inference-sim/engines/vllm/kernels/fa3"
)

// The rows (engines/vllm/kernel_impls_layered.json).
var (
	RowFA3     = rules.RowKey{Library: fa3.Library, Variant: fa3.Variant}
	RowKVWrite = rules.RowKey{Library: "vllm-csrc", Variant: "_C.reshape_and_cache_flash"}
	RowAux     = rules.RowKey{Library: "vllm-csrc", Variant: "_C.attention_aux"}
	RowCublas  = rules.RowKey{Library: cublas.Library, Variant: cublas.Precompiled}
)

// The tiles of the kernels FA3 instantiates for these head dims (hopper/tile_size.h@8bfb5666), the
// static split bound under the capture ceiling, vLLM's default bound otherwise (flash_attn
// max_num_splits 0 -> 128), and the prepare kernel's batch bound.
const (
	absorbedTile  = 64
	prefillTile   = 128
	capSplits     = 32
	defaultSplits = 128
	prepareRows   = 992
	splitBlocks   = 4
)

// Set is the rules of the four rows.
func Set() rules.Set {
	cb := cublas.Set().ByRow[RowCublas]
	return rules.Set{ByRow: map[rules.RowKey]rules.Rule{
		RowFA3:     guard(attention, fa3.Rule),
		RowKVWrite: guard(rules.Fixed(mm.KernelKVStore), rules.Fixed(motifs.KernelKVStore)),
		RowCublas:  guard(rules.Fixed(mm.KernelBMM), cb),
		RowAux:     rules.Fixed(mm.KernelElementwise),
	}}
}

// guard answers a problem marked mla.FlagMLA with r and any other with other.
func guard(r, other rules.Rule) rules.Rule {
	return func(q *dispatch.Query, env dispatch.Env) (dispatch.KernelChoice, error) {
		if q.Desc.Shape.Flags&mm.FlagMLA != 0 {
			return r(q, env)
		}
		if other == nil {
			return dispatch.KernelChoice{}, fmt.Errorf("layer 4 (dispatch): %s has no rule for a problem not marked latent", q.Row)
		}
		return other(q, env)
	}
}

// attention chooses tile and splits: the absorbed decode path (mla.FlagAbsorbed), the context pass
// (mla.FlagContext: non-causal over the prefix, one split) or the prefill over the new tokens.
func attention(q *dispatch.Query, _ dispatch.Env) (dispatch.KernelChoice, error) {
	s := &q.Desc.Shape
	if q.Desc.Kind != dispatch.ProblemAttention || q.Ctx.SMs <= 0 {
		return dispatch.KernelChoice{}, fmt.Errorf("layer 4 (dispatch): %s: latent attention needs an attention problem and SMs (kind %d, SMs %d)", q.Row, q.Desc.Kind, q.Ctx.SMs)
	}
	sms := int64(q.Ctx.SMs)
	hq, hk := s.Groups>>16, s.Groups&0xffff
	b, lq, lk := s.Batch, s.M, s.K
	if b <= 0 || lq <= 0 || lk <= 0 || hq <= 0 || hk <= 0 {
		return dispatch.KernelChoice{}, fmt.Errorf("layer 4 (dispatch): %s: latent attention shape %+v", q.Row, *s)
	}
	inst := func(k facts.KernelID, tile, split int64) dispatch.KernelChoice {
		return dispatch.NewKernelChoice(facts.Instance{Kernel: k, Tile: [3]uint16{uint16(tile), uint16(tile), 0}, Split: uint16(split)})
	}
	switch {
	case s.Flags&mm.FlagAbsorbed != 0 && hk == 1:
		bound := int64(1)
		if s.Flags&mm.FlagSplitCap != 0 {
			bound = capSplits
		}
		mt, _, _ := mm.TileBlocks(lq, lk, hq, absorbedTile, absorbedTile, true, true)
		return inst(mm.KernelAbsorbed, absorbedTile, Splits(b, 1, mt, motifs.Cdiv(lk, absorbedTile), bound, sms)), nil
	case s.Flags&mm.FlagContext != 0 && hk == hq:
		return inst(mm.KernelContext, prefillTile, 1), nil
	case hk == hq && lq == lk:
		mt, _, _ := mm.TileBlocks(lq, lk, 1, prefillTile, prefillTile, false, true)
		return inst(mm.KernelPrefill, prefillTile, Splits(b, hk, mt, motifs.Cdiv(lk, prefillTile), defaultSplits, sms)), nil
	}
	return dispatch.KernelChoice{}, fmt.Errorf("layer 4 (dispatch): %s: latent attention heads %d/%d", q.Row, hq, hk)
}

// staticSplits is FA3's num_splits_heuristic with the KV head inside L2 (lower_mla.fa_splits_static),
// its fractions exact as in fa3.SplitsHeuristic: the 0.8 fill as 8/10, the 85% bar as 85/100.
func staticSplits(total, nb, maxSplits, sms int64) int64 {
	if 10*total >= 8*sms || nb <= splitBlocks {
		return 1
	}
	ms := min(maxSplits, sms, nb)
	// efficiency of s splits: w/ceil(w), w = total·s/sms, as the fraction n/d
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

// Splits is lower_mla.fa_splits_dynamic: the static bound with batch 1 (total = hk · m-tiles), then the
// varlen prepare's split of the blocks per SM, ceil(b·mt·nb·1.1·hk / SMs) with the 1.1 as 11/10;
// batches over 992 run no split.
func Splits(b, hk, mt, nb, maxSplits, sms int64) int64 {
	st := staticSplits(hk*mt, nb, maxSplits, sms)
	if st <= 1 || b > prepareRows {
		return 1
	}
	bps := motifs.Cdiv(b*mt*nb*11*hk, 10*sms)
	return max(min(motifs.Cdiv(nb, max(bps, 1)), st), 1)
}
