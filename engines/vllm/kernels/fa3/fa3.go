// Original to blis-vllm. EXPERIMENTAL (substrate/registry/experiments/invariance/DESIGN_R4.md §2, Layer 4).
// Ports round 3's FA3 per-call decision at vLLM 3b3ffc97 (88021c79a): step/recipes/vllm-0.35.0.py
// _fa3_decide (:434-470) and breadth/lower_attention.py fa3_tile, fa3_overlap and
// splits_heuristic (vllm-flash-attn 8bfb5666 hopper/tile_size.h:9-90, hopper/heuristics.h:31-60,
// hopper/flash_api.cpp num_splits; vLLM's static split cap, vllm/v1/attention/backends/
// flash_attn.py:893-905,995-1005@3b3ffc97).

// Package fa3 is vLLM's FlashAttention-3 kernel choice as a Layer 4 rule.
package fa3

import (
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/dispatch"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/dispatch/fa3hopper"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/dispatch/rules"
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
)

// Set is the rule set of vLLM's FA3 row.
func Set() rules.Set {
	return rules.Set{ByRow: map[rules.RowKey]rules.Rule{{Library: Library, Variant: Variant}: Rule}}
}

// Rule chooses FA3's tile, splits, packing, mask and scheduling for one attention problem
// (the motifs.FA3 encoding): FlashAttention 3's Hopper decision (fa3hopper) at vLLM's 64-token KV
// block, its split cap of 32 within the capture ceiling (motifs.FlagSplitCap) and its ahead-of-time
// scheduling option.
func Rule(q *dispatch.Query, _ dispatch.Env) (dispatch.KernelChoice, error) {
	c := fa3hopper.Config{PagedBlock: pagedBlock, AOT: q.Ctx.Options&OptionAOT != 0}
	if q.Desc.Shape.Flags&motifs.FlagSplitCap != 0 {
		c.StaticCap = staticCap
	}
	return fa3hopper.Choose(q, c)
}

// Tile is tile_size_fwd_sm90 of vLLM's FA3 (fa3hopper.Tile).
func Tile(d, dv int64, causal, local bool, elem int64, nontma, oneWG bool) (int64, int64) {
	return fa3hopper.Tile(d, dv, causal, local, elem, nontma, oneWG)
}

// Overlap is IntraWGOverlap (fa3hopper.Overlap).
func Overlap(d, dv int64, local bool, elem int64, nontma, oneWG bool) bool {
	return fa3hopper.Overlap(d, dv, local, elem, nontma, oneWG)
}

// SplitsHeuristic is num_splits_heuristic (fa3hopper.SplitsHeuristic).
func SplitsHeuristic(totalMB, nBlocks, mBlocks, sizeKV int64, causalOrLocal bool, sms int64) int64 {
	return fa3hopper.SplitsHeuristic(totalMB, nBlocks, mBlocks, sizeKV, causalOrLocal, sms)
}
