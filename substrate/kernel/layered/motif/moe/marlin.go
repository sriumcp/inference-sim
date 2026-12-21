// Original to blis. EXPERIMENTAL (DESIGN_R4 §2, Layer 3). Ports breadth/lower_moe.py lower_marlin (vLLM
// branch, version >= 0.30), _router (softmax), _align and gemm (persistent) at 88021c79a. Kernel
// sources at vLLM@3b3ffc97: csrc/moe/topk_softmax_kernels.cu:746-800 (topkGating, WARPS_PER_TB rows
// per CTA), csrc/moe/moe_align_sum_kernels.cu:720-781 (small-batch single CTA when numel < 1024 and
// E <= 64, else align<<<2, 1024>>> and count_and_sort over numel/256 CTAs), csrc/moe/
// marlin_moe_wna16/ops.cu:369 (grid = SMs x blocks_per_sm, persistent), marlin_template.h
// (mma.sync m16n8k16; kFE2M1f dequantisation).

package moe

import (
	"fmt"
	"math"

	"github.com/inference-sim/inference-sim/substrate/kernel/layered/facts"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/motifs"
)

// Launch configuration of the routing and alignment kernels (the launch code cited above).
const (
	topkThreads    = 128
	topkRowsPerCTA = 4 // WARPS_PER_TB: one warp per token
	topkOps        = 3 // CUDA-core operations per logit besides the 2k of the top-k passes
	alignThreads   = 1024
	alignSmallMax  = 1024 // numel bound of the small-batch kernel
	alignSmallE    = 64   // expert bound of the small-batch kernel
	sortThreads    = 256
	sortMaxBlocks  = 65535
)

// TopkSoftmax is vLLM's topk_softmax (KernelTopkSoftmax): a softmax over each token's router logits
// and its top-k. Shape: M tokens, Groups experts, Batch top_k; FlagGraph.
func TopkSoftmax(_ facts.Instance, s motif.Shape, _ motif.Load, _ facts.KernelFacts, _ *motif.Env, dst []motif.Work) ([]motif.Work, error) {
	t, e, k := max(s.M, 1), s.Groups, s.Batch
	if e <= 0 || k <= 0 {
		return dst, fmt.Errorf("topk_softmax: experts %d, top_k %d", e, k)
	}
	return append(dst, small(motifs.Cdiv(t, topkRowsPerCTA), topkThreads, t*e*(topkOps+2*k), t*e,
		t*e*bf16+t*k*rowBytesTopk, 1, motifs.Graph(&s))), nil
}

// MoeAlign is moe_align_block_size (KernelMoeAlign): the token-expert rows sorted by expert and
// padded to the block size. Shape: M tokens, Groups experts, Batch top_k; FlagGraph. Instance:
// Tile[0] the block size (the grouped GEMM's block_size_m).
func MoeAlign(inst facts.Instance, s motif.Shape, _ motif.Load, _ facts.KernelFacts, _ *motif.Env, dst []motif.Work) ([]motif.Work, error) {
	bm, e := int64(inst.Tile[0]), s.Groups
	if bm <= 0 || e <= 0 || s.Batch <= 0 {
		return dst, fmt.Errorf("moe_align: block %d, experts %d, top_k %d", bm, e, s.Batch)
	}
	numel := max(s.M, 1) * s.Batch
	mpad := numel + e*(bm-1)
	if numel < e {
		mpad = min(numel*bm, mpad)
	}
	g := motifs.Graph(&s)
	if numel < alignSmallMax && e <= alignSmallE {
		return append(dst, small(1, alignThreads, numel*idx+mpad, 0, numel*idx+mpad*idx+e*idx64, 4, g)), nil
	}
	dst = append(dst, small(2, alignThreads, numel*idx+mpad+e*rowBytesMeta, 0, numel*idx+mpad*idx+e*idx64, 4, g))
	sortGrid := min(motifs.Cdiv(numel, sortThreads), sortMaxBlocks)
	return append(dst, small(sortGrid, sortThreads, numel*6, 0, numel*12, 2, g)), nil
}

// Marlin is moe_wna16_marlin_gemm (KernelMarlin): a persistent grid of SMs x blocks_per_sm CTAs
// over the (row block, column tile) work, the K loop split over CTAs where the work is fewer than
// the CTAs. Shape: M tokens, N output features, K input features, Batch top_k, Groups experts, In
// the weight type; FlagDown for w2; FlagGraph. Instance: Tile (block_size_m, thread_n, thread_k),
// Warps, Algo blocks_per_sm. Dequantisation (kFE2M1f to bf16, scale) is 11/2 CUDA-core operations
// per weight element per tile (round 3, C_MARLIN_MMA).
func Marlin(inst facts.Instance, s motif.Shape, _ motif.Load, _ facts.KernelFacts, env *motif.Env, dst []motif.Work) ([]motif.Work, error) {
	bsm, tn, tk, bps := int64(inst.Tile[0]), int64(inst.Tile[1]), int64(inst.Tile[2]), int64(inst.Algo)
	if bsm <= 0 || tn <= 0 || tk <= 0 || bps <= 0 {
		return dst, fmt.Errorf("marlin: instance %+v states no block, thread tile or blocks per SM", inst)
	}
	if s.Groups <= 0 || s.Batch <= 0 || s.N <= 0 || s.K <= 0 || env == nil || env.SMs <= 0 {
		return dst, fmt.Errorf("marlin: shape %+v or no SMs", s)
	}
	num, den, ccNum, ccDen, err := marlinWeight(&s)
	if err != nil {
		return dst, err
	}
	r := Routing{T: max(s.M, 1), E: s.Groups, K: s.Batch, A: s.Alike}
	bm := motifs.Cdiv(bsm, 16) * 16 // thread_m_blocks x 16 rows
	rows := bm
	if MarlinBlock8Rows && bsm == 8 {
		rows = 8
	}
	g := grouped{tiles: r.Tiles(bsm), active: r.Active(), bm: bm, rows: rows, bn: tn, n: s.N, k: s.K,
		aRows: rowsRead(&s, r), pairs: r.Pairs(), wNum: num, wDen: den, ccNum: ccNum, ccDen: ccDen}
	g.eval()
	sms := int64(env.SMs)
	kt := motifs.Cdiv(s.K, tk)
	w := motif.NewWork()
	if !MarlinStripes {
		kp := min(float64(kt), max(1, math.Ceil(float64(sms*bps)/g.work)))
		units := g.work * kp
		w.Units = units
		w.Grid = min(units, float64(sms*bps))
		w.TCBF16 = g.flops / units
		w.CC = g.deq / units
		w.Dep = 2
		if kp > 1 {
			w.Dep = 4
		}
	} else {
		busy, active, split := marlinStripes(g.work, float64(kt), float64(sms*bps))
		// One unit per CTA with work; each runs the busiest CTA's r k-tiles (the k-tile is the
		// schedule's quantum, so a unit's tensor and dequantisation work is r k-tiles' share).
		perTile := 1 / (g.work * float64(kt))
		w.Units, w.Grid = active, active
		w.TCBF16 = g.flops * perTile * busy
		w.CC = g.deq * perTile * busy
		w.Dep = 2
		if split {
			w.Dep = 4
		}
	}
	w.Occ = float64(bps)
	w.HBM, w.L2 = g.hbm, max(g.l2, g.hbm)
	w.MMAV2 = 1
	w.Graph = motifs.Graph(&s)
	return append(dst, w), nil
}

// MarlinStripes is attribution A9b (DECODE_GAP §10): price Marlin by the kernel's own schedule
// (marlinStripes: one launch of persistent CTAs, data-parallel tiles then stream-K stripes of
// k-tiles) instead of round 3's (the work split into whole K parts that fill the grid, priced in
// launch waves). Off: round 3's schedule, which the θ of record (r11a) was fitted with.
var MarlinStripes = marlinStripesBuild == "1"

// marlinStripesBuild turns MarlinStripes on in an experiment build (-ldflags
// "-X github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/moe.marlinStripesBuild=1").
var marlinStripesBuild string

// marlinStripes is the Marlin MoE kernel's work partition (csrc/moe/marlin_moe_wna16/
// marlin_template.h:344-365@3b3ffc97, "DP + two-tile SK", vLLM PR 24722): of global (row block x
// column tile) tiles of kt k-tiles each, over grid persistent CTAs, every CTA first runs part1 whole
// tiles (data parallel), then the remaining part2 tiles' k-tiles are striped evenly, iters =
// ⌈kt·part2/grid⌉ to a CTA (stream-K); part2 is global mod grid, plus one grid's worth when that
// remainder is at most a third of the grid. It returns the busiest CTA's k-tiles, the CTAs that get
// work, and whether a tile's k-tiles are split across CTAs (a global reduction). No launch waves:
// the grid is launched once and the stripes balance the k-tiles across it. The group-alignment
// rounding of iters (:367-374) applies only where the scale group spans at least a thread tile's
// k-blocks; MXFP4's group (32 = 2 k-blocks) is below every thread_k (64 or 128 = 4 or 8 k-blocks).
func marlinStripes(global, kt, grid float64) (busy, active float64, split bool) {
	part2, part1 := global, 0.0
	if global > grid {
		part2 = math.Mod(global, grid)
		if part2+part2+part2 <= grid { // part2_mn_tiles * 3 <= gridDim.x (:361): a count, no θ
			part2 += grid
		}
		part1 = (global - part2) / grid
	}
	iters := math.Ceil(kt * part2 / grid)
	busy = part1*kt + iters
	active = min(grid, math.Ceil(global*kt/busy))
	return busy, active, math.Mod(iters, kt) != 0
}
