// Original to blis. EXPERIMENTAL (DESIGN_R4 §2, Layer 3). The Humming grouped GEMM (humming-kernels
// 0.1.20, the version vLLM 0.35.0 pins at requirements/cuda.txt:33@3b3ffc97; sdist sha256
// 40c1fc66609bef617dc09ff8b9e32bde08db1c58f85a0e97a604f8995b5f838b): a persistent grid of
// SMs x num_ctas_per_sm CTAs (csrc/launcher/launcher.cpp:150) over the (row block, column tile)
// work, partitioned by the kernel's own Scheduler (include/humming/scheduler.cuh:99-144).

package moe

import (
	"fmt"
	"math"

	"github.com/inference-sim/inference-sim/substrate/kernel/layered/facts"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/motifs"
)

// KernelHumming is Humming's indexed grouped GEMM (row humming-kernels humming[jit]).
const KernelHumming facts.KernelID = 30

// The Humming instance's Config bits and Split bit (Layer 4 sets them from the selected config).
const (
	// HummingMMASync: the config's mma_type is "mma" (mma.sync m16n8k16), else wgmma.
	HummingMMASync facts.ConfigID = 1
	// HummingStreamK is Split's bit for use_stream_k.
	HummingStreamK uint16 = 1
)

// hummingDeqNum/hummingDeqDen is the CUDA-core work of dequantising one int4 weight element to
// bf16 with its group scale: per pair of elements a LOP3, an HSUB2 and an HMUL2, plus three shifts
// per 32-bit word of eight elements (3/2 + 3/8 = 15/8; include/humming/datatype/dequant*.cuh, the int4 to
// bf16 path of the 0.1.20 sources). A count, no θ.
const hummingDeqNum, hummingDeqDen = 15, 8

// Humming is the Humming MoE GEMM (KernelHumming). Shape: M tokens, N output features, K input
// features, Batch top_k, Groups experts, In the weight type (int4, scale group 32); FlagDown for w2;
// FlagGraph. Instance: Tile (block_m, block_n, block_k), Stages, Warps, Algo num_ctas_per_sm, Config
// HummingMMASync, Split HummingStreamK.
//
// The indexed GEMM's m_blocks is the padded routed rows over block_m (scheduler.cuh:157-159; the
// rows padded per expert to block_m, so Σ_e ⌈c_e/block_m⌉ in expectation, Routing.Tiles); mn_blocks
// is m_blocks·⌈N/block_n⌉ and every tile has K/block_k k-blocks (kStreamKBlocks, :41: the scale
// group 32 is below every block_k, so the alignment is 1). hummingSchedule gives the busiest CTA's
// k-blocks; each CTA runs them in one launch (no waves).
func Humming(inst facts.Instance, s motif.Shape, _ motif.Load, _ facts.KernelFacts, env *motif.Env, dst []motif.Work) ([]motif.Work, error) {
	bm, bn, bk := int64(inst.Tile[0]), int64(inst.Tile[1]), int64(inst.Tile[2])
	ctas, stages := int64(inst.Algo), int64(inst.Stages)
	if bm <= 0 || bn <= 0 || bk <= 0 || ctas <= 0 || stages <= 0 {
		return dst, fmt.Errorf("humming: instance %+v states no tile, stages or CTAs per SM", inst)
	}
	if s.Groups <= 0 || s.Batch <= 0 || s.N <= 0 || s.K <= 0 || env == nil || env.SMs <= 0 {
		return dst, fmt.Errorf("humming: shape %+v or no SMs", s)
	}
	num, den, _, _, err := marlinWeight(&s)
	if err != nil {
		return dst, fmt.Errorf("humming: %w", err)
	}
	r := Routing{T: max(s.M, 1), E: s.Groups, K: s.Batch}
	g := grouped{tiles: r.Tiles(bm), active: r.Active(), bm: bm, rows: bm, bn: bn, n: s.N, k: s.K,
		aRows: rowsRead(&s, r), pairs: r.Pairs(), wNum: num, wDen: den, ccNum: hummingDeqNum, ccDen: hummingDeqDen}
	g.eval()
	kb := motifs.Cdiv(s.K, bk)
	// The kernel partitions whole tiles: the expected tiles rounded up, as estimate_num_blocks_m does.
	mn := int64(math.Ceil(g.work))
	busy, active, split := HummingSchedule(mn, kb, int64(env.SMs)*ctas, stages, inst.Split&HummingStreamK != 0)
	perTile := 1 / (g.work * float64(kb))
	w := motif.NewWork()
	w.Units, w.Grid = float64(active), float64(active)
	w.TCBF16 = g.flops * perTile * float64(busy)
	w.CC = g.deq * perTile * float64(busy)
	w.Dep = 2
	if split {
		w.Dep = 4
	}
	w.Occ = float64(ctas)
	w.HBM, w.L2 = g.hbm, max(g.l2, g.hbm)
	if inst.Config&HummingMMASync != 0 {
		w.MMAV2 = 1
	}
	w.Graph = motifs.Graph(&s)
	return append(dst, w), nil
}

// HummingSchedule is Humming's Scheduler partition (scheduler.cuh:99-144@0.1.20) of mn output tiles of
// ks k-blocks each over grid CTAs. With stream-K: the stream-K tiles are mn mod grid (all of them when
// mn ≤ grid), plus one grid's worth when that remainder is at most a tenth of the grid
// (should_merge_previous_wave, sm_90 without the sm_89 and sm_100 cases); the rest run whole, dp per
// CTA; the stream-K k-blocks are striped ⌈sk·ks/grid⌉ to a CTA, at least kMinSliceIters = ⌈(ks−1)/9⌉
// (kMaxSlices 10), rounded up to a multiple of align_iters = num_stages (kStreamKBlockAlignment 1),
// and no more than the stream-K k-blocks there are.
// Without stream-K every CTA takes whole tiles, ⌈mn/grid⌉ of them at most. It returns the busiest
// CTA's k-blocks, the CTAs that get work, and whether a tile's k-blocks are split across CTAs.
func HummingSchedule(mn, ks, grid, stages int64, streamK bool) (busy, active int64, split bool) {
	if !streamK {
		return (mn + grid - 1) / grid * ks, min(grid, mn), false
	}
	sk := mn
	if mn > grid {
		sk = mn % grid
		if sk > 0 && sk*10 <= grid { // counts, no θ
			sk += grid
		}
	}
	dp := (mn - sk) / grid
	iters := (sk*ks + grid - 1) / grid
	iters = max(iters, (ks-1+8)/9) // kMinSliceIters = ⌈(ks−1)/(kMaxSlices−1)⌉
	iters = (iters + stages - 1) / stages * stages
	iters = min(iters, sk*ks) // the first CTA's interval holds at most the stream-K k-blocks (:133-139)
	busy = dp*ks + iters
	if busy == 0 {
		return 0, 0, false
	}
	return busy, min(grid, (mn*ks+busy-1)/busy), sk > 0 && iters%ks != 0
}
