// Original to blis. EXPERIMENTAL (DESIGN_R4 §2, Layer 3). The Humming grouped GEMM (humming-kernels
// 0.1.20, the version vLLM 0.35.0 pins at requirements/cuda.txt:33@3b3ffc97; sdist sha256
// 40c1fc66609bef617dc09ff8b9e32bde08db1c58f85a0e97a604f8995b5f838b): a persistent grid of
// SMs x num_ctas_per_sm CTAs (csrc/launcher/launcher.cpp:150) over the (row block, column tile)
// work, partitioned by the kernel's own Scheduler (include/humming/scheduler.cuh:99-144).

package moe

import (
	"fmt"
	"math"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/facts"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/motifs"
)

// KernelHumming is Humming's MoE GEMM, indexed or grouped (row humming-kernels humming[jit]).
const KernelHumming facts.KernelID = 30

// The Humming instance's Config bits and Split bit (Layer 4 sets them from the selected config).
const (
	// HummingMMASync: the config's mma_type is "mma" (mma.sync m16n8k16), else wgmma.
	HummingMMASync facts.ConfigID = 1
	// HummingWarpSpec: the config is warp-specialized (use_warp_spec): one producer warpgroup of
	// 128 threads beside the consumers (kernel/humming_ws.cuh), counted in the instance's Warps.
	HummingWarpSpec facts.ConfigID = 2
	// HummingGrouped: a grouped_contiguous GEMM, over rows already gathered by expert (vLLM's under expert parallelism).
	HummingGrouped facts.ConfigID = 4
	// HummingStreamK is Split's bit for use_stream_k.
	HummingStreamK uint16 = 1
)

// hummingDeqNum/hummingDeqDen is the CUDA-core work of dequantising one int4 weight element to
// bf16 with its group scale: per pair of elements a LOP3, an HSUB2 and an HMUL2, plus three shifts
// per 32-bit word of eight elements (3/2 + 3/8 = 15/8; include/humming/datatype/dequant*.cuh, the int4 to
// bf16 path of the 0.1.20 sources). A count, no θ.
const hummingDeqNum, hummingDeqDen = 15, 8

// hummingDeqFP4Num/hummingDeqFP4Den is the same count for an e2m1 weight dequantised to bf16 in
// software (sm_90 has no cvt.rn.bf16x2.e2m1x2, datatype/dequant_native.cuh:35-40): per pair the AND,
// shift and LOP3 of fp_to_fp and the HMUL2 by the e8m0 group scale, plus three shifts per word
// (dequant_b1248, datatype/dequant.cuh:10-36, dequant_single.cuh:88-118): 4/2 + 3/8 = 19/8.
const hummingDeqFP4Num, hummingDeqFP4Den = 19, 8

// hummingDeqFusedNum/hummingDeqFusedDen is the count for an e2m1 weight dequantised to e4m3 with its
// e8m0 scale fused into the exponent (fused_dequant_for_mxfp4, datatype/dequant_fused.cuh:15-74): per
// word of eight elements the DP4A that extracts the scale byte, two IMADs for the exponent tables, the
// AND of the selectors, two PRMTs and a shift, the shift of the high nibbles and two LOP3s: 10/8.
const hummingDeqFusedNum, hummingDeqFusedDen = 10, 8

// hummingWarpRowsA8: for 8-bit activations a wgmma's K is 32 (kPartMmaShapeK = 256 / 8); with the
// packed-K layout a consumer warpgroup issues a k-block's every K slab at once and waits once per 16
// rows of its warp N (kWarpIters = WarpShape::N / 16, utils/context.cuh:96; MMA::issue and
// wait_and_promote, mma/wgmma.cuh:137-224), promoting its partial accumulators at every input-scale
// group (final_regs_c_index 1, :257-261): one FFMA per accumulator per group of 128. Counts, no θ.
const hummingWarpRowsA8 = 16

// hummingFragK is the K of one wgmma fragment for 16-bit activations: kPartMmaShapeK = 256 /
// ElementA::kBits (mma/wgmma.cuh:42), and a consumer warpgroup runs WarpShape::K / kPartMmaShapeK
// fragments per k-block (kWarpIters, utils/context.cuh:96; WarpShape::K is block_k). A count.
const hummingFragK = 16

// hummingInputGroup is the block-FP8 activations' scale group (kFp8Dynamic128Sym).
const hummingInputGroup = 128

// Per output tile, on a consumer warpgroup's chain: the epilogue's barrier rounds with one output
// chunk (kOutputRows = block_m when kOutputChunkRows is unset, utils/storage.cuh:157): entry, after
// the smem write, after the gmem write, and the exit sync of an indexed GEMM (epilogue/pipeline.cuh:
// 66-106). Without warp specialization the tile also opens with a __syncthreads (humming.cuh:99) and
// two dependent global trips: the expert and row ids (Scheduler::fetch_moe_index_block), then the
// stage loads they address, waited for whole (wait_stage<true>(kNumStages), humming.cuh:111-134).
// With warp specialization the producer runs those ahead (humming_ws.cuh:91-126). A grouped GEMM finds a tile's rows from
// offsets it read once, in shared memory (Scheduler::fetch_moe_group_block), so its tile opens with the loads alone; and with
// warp specialization, whose output has storage of its own, its epilogue leaves the exit sync out. Counts, no θ.
const (
	hummingTileSyncs     = 4
	hummingTileSyncsNoWS = 1
	hummingTileTrips     = 2
	hummingGroupedTrips  = 1
	hummingGroupedSyncs  = 3 // with warp specialization
)

// Humming is the Humming MoE GEMM (KernelHumming). Shape: M tokens, N output features, K input
// features, Batch top_k, Groups experts, In the weight type (int4, scale group 32); FlagDown for w2;
// FlagGraph; EPFlags with Busy for a grouped GEMM, one rank's experts of Groups. Instance: Tile (block_m, block_n, block_k), Stages, Warps, Algo num_ctas_per_sm, Config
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
	a8 := s.Flags&FlagActFP8 != 0
	if a8 && s.In != plan.DtypeMXFP4 {
		return dst, fmt.Errorf("humming: block-FP8 activations are lowered over MXFP4 weights, not %q", s.In)
	}
	ep, contiguous := int64(1), inst.Config&HummingGrouped != 0
	if contiguous {
		ep = EPOf(s.Flags) // an indexed GEMM's int4 scale flag has the bits of the width
	}
	if s.Groups%ep != 0 {
		return dst, fmt.Errorf("humming: %d experts over %d ranks on instance %+v", s.Groups, ep, inst)
	}
	r := Routing{T: max(s.M, 1), E: s.Groups, K: s.Batch, Spread: s.Spread, Growth: s.SpreadGrowth, Fresh: s.Fresh, L: s.Groups / ep, Busy: s.Busy}
	pairs, reads := r.Pairs(), rowsRead(&s, r)
	if contiguous {
		pairs = int64(math.Ceil(r.LocalPairs()))
		reads = pairs
	}
	g := grouped{tiles: r.Tiles(bm), active: r.Active(), bm: bm, rows: bm, bn: bn, n: s.N, k: s.K,
		aRows: reads, pairs: pairs, wNum: num, wDen: den, ccNum: hummingDeqNum, ccDen: hummingDeqDen}
	switch {
	case a8:
		g.ccNum, g.ccDen = hummingDeqFusedNum, hummingDeqFusedDen
		g.aNum, g.aDen = hummingInputGroup+4, hummingInputGroup // e4m3 and its fp32 scale per 128
	case s.In == plan.DtypeMXFP4:
		g.ccNum, g.ccDen = hummingDeqFP4Num, hummingDeqFP4Den
	}
	g.eval()
	if a8 {
		g.deq += g.tiles * float64(g.nTiles*bm*bn*motifs.Cdiv(s.K, hummingInputGroup))
	}
	kb := motifs.Cdiv(s.K, bk)
	// The kernel partitions whole tiles: the expected tiles rounded up, as estimate_num_blocks_m does.
	mn := int64(math.Ceil(g.work))
	busy, active, split := HummingSchedule(mn, kb, int64(env.SMs)*ctas, stages, inst.Split&HummingStreamK != 0)
	perTile := 1 / (g.work * float64(kb))
	// wgmma: each consumer warpgroup runs its own serial chain over every fragment of the CTA's
	// k-blocks: issue, wgmma_wait<0>, then dequantize the next fragment's weights in registers before
	// the next issue (humming_ws.cuh:180-216, humming.cuh:140-200 through MMA::run and
	// wait_and_promote, mma/wgmma.cuh:189-224). Only the CTA's other consumer warpgroups and the SM's
	// other CTAs overlap one warpgroup's drain, so the unit priced is a consumer warpgroup: its share
	// of the CTA's tensor and dequant work, one dependency per fragment, wgs·CTAs of them resident.
	wgs := int64(1)
	if inst.Config&HummingMMASync == 0 {
		warps := int64(inst.Warps)
		if inst.Config&HummingWarpSpec != 0 {
			warps -= 4
		}
		wgs = max(warps/4, 1)
	}
	share := 1 / float64(wgs)
	w := motif.NewWork()
	w.Units, w.Grid = float64(active*wgs), float64(active*wgs)
	if a8 {
		w.TCFP8 = g.flops * perTile * float64(busy) * share
	} else {
		w.TCBF16 = g.flops * perTile * float64(busy) * share
	}
	w.CC = g.deq * perTile * float64(busy) * share
	w.Dep = 2
	if split {
		w.Dep = 4
	}
	w.Occ = float64(ctas * wgs)
	tiles := (busy + kb - 1) / kb
	syncs, trips := int64(hummingTileSyncs), int64(hummingTileTrips)
	if contiguous {
		trips = hummingGroupedTrips
		if inst.Config&HummingWarpSpec != 0 {
			syncs = hummingGroupedSyncs
		}
	}
	if inst.Config&HummingWarpSpec == 0 {
		syncs += hummingTileSyncsNoWS
		w.UGdep = float64(tiles * trips)
		// Without warp specialization nothing of a tile is fetched before its index block lands
		// (get_next_block then fetch_moe_index_block, cp_async_wait_group<0>), and the tile opens
		// by issuing stages 0..num_stages-2 together and waiting (humming.cuh:96-134): those
		// k-blocks' loads are serial with the CTA's own compute. Later k-blocks are refilled one
		// stage ahead of the compute that reads them. The exposed share of the CTA's traffic is
		// min(k-blocks, stages-1) of every tile's k-blocks.
		w.MemSerial = min(1, float64(tiles*min(kb, stages-1))/float64(max(busy, 1)))
	}
	w.UChain = float64(tiles * syncs)
	if MarlinLockstep && inst.Config&HummingWarpSpec == 0 {
		// Amendment M: a persistent grid (launcher.cpp:150) with the Scheduler's equal-work partition
		// (scheduler.cuh:99-144), and without warp specialization each tile's restart is on every
		// consumer's path at once: __syncthreads (humming.cuh:99), the first stages waited whole
		// (humming.cuh:111-134), the epilogue's barriers. The lockstep serial path, not a per-unit
		// chain a co-resident CTA hides. Warp-specialized configs keep the per-unit form: the producer
		// warpgroup loads the next tile's stages while the consumers drain (humming_ws.cuh:91-126).
		w.SerialChain, w.SerialTrips = w.UChain, w.UGdep
		w.UChain, w.UGdep = 0, 0
	}
	switch {
	case inst.Config&HummingMMASync != 0:
	case a8:
		// The a8 configs tile warps over N only (warp M = block_m, warp K = block_k).
		mathWarps := int64(inst.Warps)
		if inst.Config&HummingWarpSpec != 0 {
			mathWarps -= 4
		}
		w.UChain += float64(busy * max(bn/max(mathWarps, 1)/hummingWarpRowsA8, 1))
	default:
		w.UChain += float64(busy * max(bk/hummingFragK, 1))
	}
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
