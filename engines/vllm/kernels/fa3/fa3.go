// Original to blis-vllm. EXPERIMENTAL (substrate/registry/experiments/invariance/DESIGN_R4.md §2, Layer 4).
// Ports round 3's FA3 per-call decision at vLLM 3b3ffc97 (88021c79a): step/recipes/vllm-0.35.0.py
// _fa3_decide (:434-470) and breadth/lower_attention.py fa3_tile, fa3_overlap and
// splits_heuristic (vllm-flash-attn 8bfb5666 hopper/tile_size.h:9-90, hopper/heuristics.h:31-60,
// hopper/flash_api.cpp num_splits; vLLM's static split cap, vllm/v1/attention/backends/
// flash_attn.py:893-905,995-1005@3b3ffc97).

// Package fa3 is vLLM's FlashAttention-3 kernel choice as a Layer 4 rule.
package fa3

import (
	"fmt"

	"github.com/inference-sim/inference-sim/substrate/kernel/layered/dispatch"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/dispatch/rules"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/facts"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/motifs"
)

// Variant is the kernel_impls row FA3 runs as (engines/vllm/kernel_impls_layered.json).
const (
	Library = "vllm-flash-attn"
	Variant = "_vllm_fa3_C.fwd"
)

// OptionAOT is the dispatch.Ctx.Options bit of FA3's ahead-of-time scheduling (the attention
// metadata builder's aot_schedule, vllm/v1/attention/backends/flash_attn.py:871-891@3b3ffc97).
const OptionAOT uint64 = 1 << 0

// staticCap is vLLM's max_num_splits when the step's tokens are within the capture ceiling
// (flash_attn.py:893-905@3b3ffc97); pagedBlock the KV block FA3 pages by.
const (
	staticCap  int64 = 32
	pagedBlock int64 = 64
	maxSplits  int64 = 128
	splitRows  int64 = 992 // batches above this never split (flash_api.cpp num_splits)
	l2Bytes    int64 = 50 * 1024 * 1024
)

// Set is the rule set of vLLM's FA3 row.
func Set() rules.Set {
	return rules.Set{ByRow: map[rules.RowKey]rules.Rule{{Library: Library, Variant: Variant}: Rule}}
}

// Rule chooses FA3's tile, splits, packing, mask and scheduling for one attention problem
// (the motifs.FA3 encoding).
func Rule(q *dispatch.Query, _ dispatch.Env) (dispatch.KernelChoice, error) {
	s := &q.Desc.Shape
	if q.Desc.Kind != dispatch.ProblemAttention {
		return dispatch.KernelChoice{}, fmt.Errorf("fa3: problem kind %d", q.Desc.Kind)
	}
	b, sq, sk, d := s.Batch, s.M, s.K, s.N
	hq, hkv := motifs.Heads(s)
	elem := int64(s.In.Bits() / 8)
	if b <= 0 || sq <= 0 || sk <= 0 || hkv <= 0 || hq%hkv != 0 || q.Ctx.SMs <= 0 {
		return dispatch.KernelChoice{}, fmt.Errorf("fa3: rows %d, queries %d, keys %d, heads %d/%d, SMs %d", b, sq, sk, hq, hkv, q.Ctx.SMs)
	}
	sms := int64(q.Ctx.SMs)
	dr := motifs.RoundHD(d)
	g := hq / hkv
	wl := motifs.WindowLeft(motifs.Window(s), sk)
	causal := true
	if sq == 1 && wl < 0 && (dr <= 64 || dr > 128) {
		causal = false
	}
	local := wl >= 0
	if local {
		causal = false
	}
	oneWG := (dr == 64 || dr == 128) && sq*g <= 64 && !local
	BM0, BN0 := Tile(dr, dr, causal, local, elem, false, oneWG)
	nontma := !(pagedBlock%BN0 == 0 && sq*g > BM0 && !local)
	BM, BN := Tile(dr, dr, causal, local, elem, nontma, oneWG)
	static := int64(0)
	if s.Flags&motifs.FlagSplitCap != 0 {
		static = staticCap
	}
	kl := sk
	if local {
		kl = max(0, min(sk, wl+1+BM))
	}
	nb, mb := motifs.Cdiv(kl, BN), motifs.Cdiv(sq*g, BM)
	if static == 0 {
		static = SplitsHeuristic(hkv*mb, nb, mb, sk*2*d*elem, causal || local, sms)
	}
	pack := nontma || static > 1 || g > 1
	splits := int64(1)
	if static > 1 && b <= splitRows {
		gp, nh := int64(1), hq
		if pack {
			gp, nh = g, hkv
		}
		mbp := motifs.Cdiv(sq*gp, BM)
		// ceil(b·mbp·nblocks·1.1·nh / SMs), the 1.1 as 11/10
		bps := motifs.Cdiv(b*mbp*motifs.Cdiv(sk, BN)*11*nh, 10*sms)
		splits = max(min(motifs.Cdiv(motifs.Cdiv(sk, BN), bps), static), 1)
	}
	var a uint8
	for _, f := range [...]struct {
		on  bool
		bit uint8
	}{{causal, motifs.FA3Causal}, {local, motifs.FA3Local}, {nontma, motifs.FA3NonTMA}, {pack, motifs.FA3Pack},
		{Overlap(dr, dr, local, elem, nontma, oneWG), motifs.FA3Overlap}, {q.Ctx.Options&OptionAOT != 0, motifs.FA3AOT}} {
		if f.on {
			a |= f.bit
		}
	}
	return dispatch.NewKernelChoice(facts.Instance{Kernel: motifs.KernelFA3, Tile: [3]uint16{uint16(BM), uint16(BN)}, Split: uint16(splits), Algo: a}), nil
}

// Tile is tile_size_fwd_sm90 of vLLM's FA3 (hopper/tile_size.h:9-90): kBlockM, kBlockN.
func Tile(d, dv int64, causal, local bool, elem int64, nontma, oneWG bool) (int64, int64) {
	pick := func(c bool, x, y int64) int64 {
		if c {
			return x
		}
		return y
	}
	if elem == 2 {
		switch {
		case d <= 64:
			switch {
			case dv == 512:
				return 64, 64
			case dv == 256:
				return 128, 96
			case oneWG:
				return 64, 192
			}
			return 192, pick(causal, 128, pick(local || nontma, 160, 192))
		case d <= 96:
			return 192, pick(local || nontma, 128, 144)
		case d <= 128:
			if oneWG {
				return 64, pick(causal || local || nontma, 128, 176)
			}
			return 128, pick(causal || local || nontma, 128, 160)
		case d <= 192:
			if nontma || local {
				return 128, 96
			}
			return 128, pick(dv <= 128, 128, 96)
		}
		return 128, pick(local, 64, 80)
	}
	switch { // fp8, two-level accumulation tiles
	case oneWG:
		return 64, pick(d <= 96, 128, 96)
	case d <= 64:
		return 192, 128
	case d <= 96:
		return 128, 128
	case d <= 128:
		return 128, 192
	case d <= 192:
		return 128, 96
	}
	return 128, pick(local, 64, 128)
}

// Overlap is IntraWGOverlap, the fourth element of tile_size_fwd_sm90 (hopper/tile_size.h:9-90).
func Overlap(d, dv int64, local bool, elem int64, nontma, oneWG bool) bool {
	if elem == 2 {
		if d <= 64 {
			if dv == 512 || dv == 256 {
				return false
			}
			return oneWG || !local
		}
		return true
	}
	if d > 192 && !oneWG {
		return !nontma
	}
	return true
}

// SplitsHeuristic is num_splits_heuristic (hopper/heuristics.h:31-60), its fractions exact: the
// 0.8 occupancy threshold as 8/10 and the 85% efficiency bar as 85/100.
func SplitsHeuristic(totalMB, nBlocks, mBlocks, sizeKV int64, causalOrLocal bool, sms int64) int64 {
	if 10*totalMB >= 8*sms {
		if sizeKV > l2Bytes && mBlocks >= 2*sms && !causalOrLocal {
			return min(motifs.Cdiv(sizeKV, l2Bytes), maxSplits)
		}
		return 1
	}
	if nBlocks <= 4 {
		return 1
	}
	ms := min(maxSplits, sms, nBlocks)
	// efficiency of s splits: w/ceil(w), w = totalMB·s/sms, as the fraction n/den
	eff := func(s int64) (int64, int64) { w := totalMB * s; return w, sms * motifs.Cdiv(w, sms) }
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
