// Original to blis. EXPERIMENTAL (substrate/registry/experiments/invariance/DESIGN_R4.md §2.3, Layer 3).

package moe

import "math"

// megaTiles are the token rows of a block of DeepGEMM's MegaMoE by the tokens an expert is expected to get
// (get_block_config_for_mega_moe, csrc/jit_kernels/heuristics/mega_moe.hpp, v0.1.0 to v0.1.3).
var megaTiles = []struct {
	upTo float64
	rows int64
}{{8.5, 16}, {16.5, 32}, {32.5, 64}, {64.5, 96}, {96.5, 128}, {math.Inf(1), 192}}

// megaCounterClocks is the SM clocks an expert of the count every SM adds to every expert's counter: "~6.5 us" for 384
// experts, the comment of the same kernel's source (sm100_fp8_fp4_mega_moe.cuh), at B200's clock.
var megaCounterClocks = 6.5e-6 * 1.965e9 / 384
