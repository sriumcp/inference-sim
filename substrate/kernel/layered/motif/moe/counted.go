// Original to blis. EXPERIMENTAL (substrate/registry/experiments/invariance/DESIGN_R4.md §2.3, Layer 3).

package moe

import "math"

// megaTiles are the token rows of a block of DeepGEMM's MegaMoE by the tokens an expert is expected to get
// (get_block_config_for_mega_moe, csrc/jit_kernels/heuristics/mega_moe.hpp, v0.1.0 to v0.1.3).
var megaTiles = []struct {
	upTo float64
	rows int64
}{{8.5, 16}, {16.5, 32}, {32.5, 64}, {64.5, 96}, {96.5, 128}, {math.Inf(1), 192}}

// From sgl-deep-gemm 0.2.0 the rows cover the expected tokens and a deviation of them (the same function at v0.2.0 and v0.2.9):
// up to megaFewUpTo the row of few tokens, then the fewest blocks of at most the last tile, on the smallest tile that holds
// them. A rank of few experts takes two blocks before it takes the largest.
var megaCovering = []int64{64, 128, 192, 240}

const megaFewUpTo, megaWideExperts = 24, 14

// megaRowsOf is the token rows of a block for an expert's expected tokens on a rank of local experts, by the version flags state.
func megaRowsOf(flags uint32, expected float64, local int64) int64 {
	few, rest, upTo := int64(16), int64(32), 10.0
	switch {
	case flags&FlagMegaV026 != 0:
		rest, upTo = 64, 2
	case flags&FlagMegaV020 == 0:
		for _, c := range megaTiles {
			if expected <= c.upTo {
				return c.rows
			}
		}
	}
	if expected <= upTo {
		return few
	}
	if expected <= megaFewUpTo {
		return rest
	}
	covered, last := expected+math.Sqrt(expected), megaCovering[len(megaCovering)-1]
	blocks := math.Ceil(covered / float64(last))
	if blocks == 1 && covered > 192 && local < megaWideExperts {
		blocks = 2
	}
	for _, rows := range megaCovering {
		if blocks*float64(rows) >= covered {
			return rows
		}
	}
	return last
}

// megaCounterClocks is the SM clocks an expert of the count every SM adds to every expert's counter: "~6.5 us" for 384
// experts, the comment of the same kernel's source (sm100_fp8_fp4_mega_moe.cuh), at B200's clock.
var megaCounterClocks = 6.5e-6 * 1.965e9 / 384
