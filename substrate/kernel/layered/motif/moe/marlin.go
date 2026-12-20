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
	r := Routing{T: max(s.M, 1), E: s.Groups, K: s.Batch}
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
	kp := min(float64(kt), max(1, math.Ceil(float64(sms*bps)/g.work)))
	units := g.work * kp
	w := motif.NewWork()
	w.Units = units
	w.Grid = min(units, float64(sms*bps))
	w.Occ = float64(bps)
	w.TCBF16 = g.flops / units
	w.CC = g.deq / units
	w.HBM, w.L2 = g.hbm, max(g.l2, g.hbm)
	w.Dep = 2
	if kp > 1 {
		w.Dep = 4
	}
	w.MMAV2 = 1
	w.Graph = motifs.Graph(&s)
	return append(dst, w), nil
}
