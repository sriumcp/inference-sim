// Original to blis. EXPERIMENTAL (substrate/registry/experiments/invariance/DESIGN_R4.md §2.4, Layer 4).
// Ports csrc/jit_kernels/heuristics/sm100.hpp at vllm-project/DeepGEMM e9ba7349 (get_layout_candidates, get_layout_info,
// get_best_config) for a Normal GEMM of block-FP8 operands and a bf16 result.

package deepgemm

import (
	"fmt"

	"github.com/inference-sim/inference-sim/substrate/kernel/layered/memo"
)

// Integers of SM100ArchSpec.
const (
	rowsAD       = 128 // layout_ad_m: a swapped tile's columns, and the rows the tensor core always computes otherwise
	swapStep     = 16  // a swapped tile's rows: 16, 32, ..., 256
	smallCols    = 16  // an unswapped tile's columns: this, then 32, 64, ..., 256
	colStep      = 32
	colMax       = 256
	colMaxNarrow = 128 // of a depth up to narrowK
	narrowK      = 256
	loadMultiple = 8   // a cluster's share of a tile is a multiple of this
	tensorCols   = 512 // tensor memory columns, which the tile and its scales (four a 128) fit
	scaleCols    = 4
)

// SM100 is get_best_config for D[m, n] = A[m, k] B[n, k]^T on sms SMs of a Blackwell GPU: one wave where a layout has it,
// then the wider cluster, then the fewest waves, the fullest last one and the smaller tile.
func SM100(m, n, k, sms int64) (Config, error) {
	if m <= 0 || n <= 0 || k <= 0 || k%BlockK != 0 || sms <= 0 {
		return Config{}, fmt.Errorf("deepgemm sm100: m %d, n %d, k %d on %d SMs (k %% 128)", m, n, k, sms)
	}
	return blackwell.Get([4]int64{m, n, k, sms}, bestSM100)
}

var blackwell memo.Shared[[4]int64, Config]

func bestSM100(q [4]int64) (Config, error) {
	m, n, k, sms := q[0], q[1], q[2], q[3]
	var best Config
	var bestKey [6]int64
	try := func(c Config) {
		if sms%(c.ClusterM*c.ClusterN) != 0 || c.BlockM/c.ClusterN%loadMultiple != 0 || c.BlockN/c.ClusterM%loadMultiple != 0 ||
			cdiv(m, c.BlockM)%c.ClusterM != 0 || cdiv(n, c.BlockN)%c.ClusterN != 0 {
			return
		}
		across := c.BlockN
		if c.Swap {
			across = c.BlockM
		}
		if across+(cdiv(c.BlockM, rowsAD)+cdiv(c.BlockN, rowsAD))*scaleCols > tensorCols {
			return
		}
		tiles := cdiv(m, c.BlockM) * cdiv(n, c.BlockN)
		waves, last := cdiv(tiles, sms), tiles%sms
		if last == 0 {
			last = sms
		}
		several := int64(0)
		if waves != 1 {
			several = 1
		}
		key := [6]int64{several, -c.ClusterM * c.ClusterN, waves, -last, c.BlockM + c.BlockN, c.BlockM * c.BlockN}
		if best.BlockM == 0 || less(key, bestKey) {
			best, bestKey = c, key
		}
	}
	rows, end := int64(rowsAD), int64(colMax)
	if m <= rowsAD/4 {
		rows = rowsAD / 4
	} else if m <= rowsAD/2 {
		rows = rowsAD / 2
	}
	if k <= narrowK {
		end = colMaxNarrow
	}
	for cm := int64(1); cm <= 2; cm++ {
		try(Config{BlockM: rows, BlockN: smallCols, ClusterM: cm, ClusterN: 1})
		for bn := int64(colStep); bn <= end; bn += colStep {
			try(Config{BlockM: rows, BlockN: bn, ClusterM: cm, ClusterN: 1})
		}
	}
	for cn := int64(1); cn <= 2; cn++ {
		for bm := int64(swapStep); bm <= colMax; bm += swapStep {
			try(Config{BlockM: bm, BlockN: rowsAD, ClusterM: 1, ClusterN: cn, Swap: true})
		}
	}
	best.Stages = min(Stages(best.BlockM/best.ClusterN, best.BlockN/best.ClusterM, k), maxStages)
	return best, nil
}

func less(a, b [6]int64) bool {
	for i := range a {
		if a[i] != b[i] {
			return a[i] < b[i]
		}
	}
	return false
}
