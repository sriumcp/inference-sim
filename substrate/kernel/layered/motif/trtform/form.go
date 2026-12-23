// Original to blis. EXPERIMENTAL (substrate/registry/experiments/invariance/DESIGN_R4.md §2.3, §2.7.2, Layer 3).

// Package trtform is the measured form of the kernels FlashInfer ships for compute capability 10 as compiled
// binaries, without source (TRT-LLM's generated attention and fused experts). Their work per unit cannot be read, so
// it is fitted, on B200 rows only; the other Blackwell chips are predicted from the same numbers.
//
// It is a file on the pricing path where a numeric constant may appear (the P1 test's allowlist,
// substrate/kernel/layered/architecture_test.go). None is a time: each is a count of SM clocks, of dependent round
// trips or of bytes per byte, which θ and the chip's clock price. They are variables, so a use site holds no constant;
// nothing assigns them.
package trtform

import "github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"

// AttentionForm is a generated attention launch.
type AttentionForm struct {
	// A decode: round trips per launch, per wave of (request, KV head) and of (request, query head) pairs over the SMs,
	// and HBM traffic over the cache bytes read, for a bf16 and an fp8 cache.
	DecodeTrips, DecodeKV, DecodeQ, ReadBF16, ReadFP8 float64
	// A prefill is bound by its scores, not by the tensor pipe: at a fixed score count, head dimension 128 costs 11%
	// more than 64. Round trips per launch, SM clocks per score, the factor of scores evaluated over a causal triangle,
	// the key rows a window or a triangle's edge is widened by, HBM traffic over the query, key, value and output bytes.
	PrefillTrips, ScoreClocks, Causal, Tile, IO float64
}

// Attention is fitted on AISimulate's B200 attention tables (vllm 0.25.0, commit 8ae6b658: 21122 decode rows, and
// every fourth of 41680 prefill rows; theta/family_bw/fit/att3.py and pf2.py).
var Attention = AttentionForm{
	DecodeTrips: 40.1, DecodeKV: 5.54, DecodeQ: 0.177, ReadBF16: 1.101, ReadFP8: 1.178,
	PrefillTrips: 57.2, ScoreClocks: 0.0875, Causal: 1.103, Tile: 110.8, IO: 3.55,
}

// ExpertsForm is the fused experts of one weight and activation type: the depth of a work tile's step, SM clocks per
// step, the factor of a step above 32 rows, clocks per CTA and per launch.
type ExpertsForm struct {
	Depth                  int64
	Step, Wide, CTA, Fixed float64
}

// Experts is fitted on AISimulate's B200 rows (vllm 0.25.0 moe_perf, balanced routing, commit 8ae6b658: 324, 3537
// and 324 rows; theta/family_bw/fit/trt4.py). Clocks are at the 1.965 GHz the fit used.
var Experts = map[plan.Dtype]map[plan.Dtype]ExpertsForm{
	plan.DtypeMXFP4: {
		plan.DtypeBF16: {Depth: 16, Step: 32.55, Wide: 3.47, CTA: 2172, Fixed: 8901},
		plan.DtypeFP8:  {Depth: 32, Step: 5.70, Wide: 8.00, CTA: 376, Fixed: 23207},
	},
	plan.DtypeFP8: {plan.DtypeFP8: {Depth: 32, Step: 12.24, Wide: 7.18, CTA: 10, Fixed: 12026}},
}

// TunerOpsPerClock is one SM's peak tensor-core operations per clock at compute capability 10, by which the tile
// FlashInfer's autotuner picks is predicted: bf16 at the B200 datasheet rate, 2250 TFLOPS over 148 SMs at 1.98 GHz (fp8
// doubles both it and the step's depth). It only ranks tiles.
var TunerOpsPerClock = 7680.0
