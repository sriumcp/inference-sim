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

	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/facts"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/motifs"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/trtform"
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
	r := Routing{T: max(s.M, 1), E: s.Groups, K: s.Batch, Spread: s.Spread, Growth: s.SpreadGrowth, Fresh: s.Fresh, A: s.Alike, Balanced: BalancedRouting}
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
	sync, published := syncRate(env)
	hopperRate := MarlinHopperRate && published && inst.Config&MarlinClassicStripes == 0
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
		blocks, err := g.stripes(&w, inst, s.In.Bits(), float64(kt), float64(sms*bps))
		if err != nil {
			return dst, err
		}
		if hopperRate {
			w.SerialTrips = 0 // the wait for a slice's first loads is already w.Dep's
		}
		if MarlinLockstep {
			bs, bt := marlinBlockSyncs, marlinBlockTrips // counts per MoE block
			w.SerialChain += blocks * float64(bs)
			w.SerialTrips += blocks * float64(bt)
		}
	}
	if MarlinIssue {
		f, err := g.issued(inst, s.In, false)
		if err != nil {
			return dst, err
		}
		w.CC *= f
	}
	w.Occ = float64(bps)
	if hopperRate {
		w.TCBF16, w.TCSync = 0, w.TCBF16/sync
		w.SerialHBM = float64(g.pairs * g.n * bf16) // a finished tile is written while its slice runs no products (write_result)
	}
	w.HBM, w.L2 = g.hbm, max(g.l2, g.hbm)
	w.MMAV2 = 1
	w.Graph = motifs.Graph(&s)
	return append(dst, w), nil
}

// syncRate is the part of env's peak that mma.sync reaches: MMASync on Hopper, and on Blackwell the same operations an SM
// and clock, a smaller part of a peak that doubled with tcgen05.mma alone.
func syncRate(env *motif.Env) (float64, bool) {
	if env.Chip == nil {
		return 0, false
	}
	switch major, ok := env.Chip.CapabilityMajor(); {
	case ok && major == hopperCapability:
		return trtform.MMASync, true
	case ok && major == blackwellCapability:
		return trtform.MMASyncBlackwell, true
	}
	return 0, false
}

const blackwellCapability = 10

const hopperCapability = 9

// stripes sets w's units and their serial path under Marlin's own partition of g's tiles, kt k-tiles deep, over grid
// persistent CTAs, for weights of bits bits. It returns the MoE blocks the busiest CTA loads, which a dense GEMM has none of.
func (g *grouped) stripes(w *motif.Work, inst facts.Instance, bits int, kt, grid float64) (blocks float64, err error) {
	classic := inst.Config&MarlinClassicStripes != 0
	busy, active, split := marlinStripes(g.work, kt, grid)
	if classic {
		busy, active, split = marlinClassicStripes(g.work, kt, grid)
	}
	// One unit per CTA with work; each runs the busiest CTA's r k-tiles (the k-tile is the
	// schedule's quantum, so a unit's tensor and dequantisation work is r k-tiles' share).
	perTile := 1 / (g.work * kt)
	w.Units, w.Grid = active, active
	w.TCBF16 = g.flops * perTile * busy
	w.CC = g.deq * perTile * busy
	w.Dep = 2
	if split {
		w.Dep = 4
	}
	if !MarlinLockstep {
		return 0, nil
	}
	threads := int64(inst.Warps) * 32
	if threads <= 0 {
		return 0, fmt.Errorf("marlin: instance %+v states no warps", inst)
	}
	slices, blocks := marlinSlices(g.work, kt, grid, float64(g.nTiles), classic)
	c, tr, sm := marlinSliceSerial(int64(inst.Tile[0]), g.bn, threads, bits)
	w.SerialChain, w.SerialTrips, w.SerialSmem = slices*c, slices*tr, slices*sm
	return blocks, nil
}

// issued is what turns g's dequantisation operations into those of the instructions the compiled k-loop issues over
// weights of type in, in the dense marlin_gemm where linear. g.deq is ccNum/ccDen operations per weight element per tile;
// a thread's slice holds marlinSliceWeights elements and an issue slot is marlinIssueOps operations per lane.
func (g *grouped) issued(inst facts.Instance, in plan.Dtype, linear bool) (float64, error) {
	c := facts.MarlinConfig{MXFP4: in == plan.DtypeMXFP4, Threads: int64(inst.Warps) * 32, TN: int64(inst.Tile[1]), TK: int64(inst.Tile[2]), BlockRows: int64(inst.Tile[0])}
	var n, slices int64
	var err error
	if in == plan.DtypeFP8 {
		n, slices, _, err = facts.MarlinMXFP8(c.Threads, c.TN, c.TK, c.BlockRows, linear)
	} else {
		n, slices, err = facts.MarlinSliceIssue(c)
	}
	if err != nil {
		return 0, err
	}
	return float64(g.ccDen*n*marlinIssueOps) / float64(g.ccNum*slices*marlinSliceWeights), nil
}

// MarlinStripes is attribution A9b (DECODE_GAP §10, default since §12): price Marlin by the kernel's
// own schedule (marlinStripes: one launch of persistent CTAs, data-parallel tiles then stream-K
// stripes of k-tiles) instead of round 3's (the work split into whole K parts that fill the grid,
// priced in launch waves), which the θ of record (r11a) was fitted with.
var MarlinStripes = marlinStripesBuild != "0"

// marlinStripesBuild turns MarlinStripes off in an experiment build (-ldflags
// "-X github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/moe.marlinStripesBuild=0").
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

// MarlinClassicStripes is the Instance Config bit of a Marlin launch whose kernel partitions its work by
// the classic Marlin stripes (SGLang's JIT marlin_moe, python/sglang/kernels/jit/csrc/gemm/marlin_moe/
// marlin_template.h:482-505@c4af57ff: iters = ⌈k_tiles·n_tiles·parallel/grid⌉ to every CTA, from
// iters·blockIdx), not vLLM's DP + two-tile SK (marlinStripes). Layer 4 sets it.
const MarlinClassicStripes facts.ConfigID = 1 << 28

// MarlinLockstep is PREREG3 amendment M: Marlin's persistent grid (ops.cu:328@3b3ffc97, grid = SMs x
// blocks_per_sm, launched once) gives every CTA an equal share of the k-tiles (either partition), so
// the CTAs resident on an SM reach each slice's pipeline restart and drain together and neither hides
// the other's; the launch states that per-slice path as its lockstep serial path. On by default
// (adopted with θ h200-r12m, whose eps_mma2 was refit under it); off prices as before the amendment.
var MarlinLockstep = marlinLockstepBuild != "0"

// marlinLockstepBuild turns MarlinLockstep off in an experiment build (-ldflags
// "-X github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/moe.marlinLockstepBuild=0").
var marlinLockstepBuild string

// MarlinHopperRate prices vLLM's Marlin on compute capability 9 at mma.sync's published speed (marlin_form.go). Off, it
// takes the rate the other expert kernels share, which the checks against round 3's frozen prices need.
var MarlinHopperRate = true

// MarlinIssue is PREREG4 amendment Q: a CTA's non-tensor work is the instructions its warps issue in the
// compiled k-loop (facts.MarlinSliceIssue), not round 3's hand count of dequantisation operations. It is
// added to the tensor work, as before; amendment P's overlap of the two was tested and rejected.
var MarlinIssue = marlinIssueBuild != "0"

// marlinIssueBuild turns MarlinIssue off in an experiment build (-ldflags
// "-X github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/moe.marlinIssueBuild=0").
var marlinIssueBuild string

const (
	// marlinSliceWeights is the weights a thread dequantises per 16-deep slice: four 32-bit registers of
	// 4-bit weights (matmul's j loop, marlin_template.h:1095-1112@3b3ffc97), or eight of 8-bit ones.
	marlinSliceWeights int64 = 32
	// marlinIssueOps is an issue slot in operations per lane: the FP32 peak counts 2 per lane per cycle.
	marlinIssueOps int64 = 2
)

// marlinClassicStripes is the classic Marlin partition (MarlinClassicStripes): every CTA runs
// iters = ⌈kt·global/grid⌉ k-tiles of the flattened (tile, k) order; the group-alignment rounding
// (:484-491) applies only where the scale group spans a thread tile's k-blocks, which no lowered
// weight does (int4 g32 and MXFP4 are 2 k-blocks, every thread_k 4 or 8). It returns the busiest CTA's
// k-tiles, the CTAs with work and whether a tile is split across CTAs.
func marlinClassicStripes(global, kt, grid float64) (busy, active float64, split bool) {
	busy = math.Ceil(kt * global / grid)
	active = min(grid, math.Ceil(global*kt/busy))
	return busy, active, math.Mod(busy, kt) != 0
}

// The per-slice and per-block counts of Marlin's serial path (marlin_template.h@3b3ffc97; the SGLang
// JIT template has the same structure, jit/csrc/gemm/marlin_moe/marlin_template.h@c4af57ff). Counts,
// no θ:
//   - a slice opens with start_pipes, whose wait_for_stage waits for the first stage's global loads and
//     a __syncthreads (:1508-1527, :897-904): one round trip and one barrier;
//   - write_result stages the tile through shared memory between two __syncthreads (:1368-1505);
//   - a new MoE block reads the block's expert id, then its sorted ids by cp.async, waited for, and three
//     __syncthreads (update_next_moe_block_data and read_moe_block_data, :424-519): two round trips.
const (
	marlinSliceTrips  int64 = 1
	marlinWriteSyncs        = 2
	marlinPipeSyncs         = 1
	marlinBlockTrips  int64 = 2
	marlinBlockSyncs  int64 = 3
	marlinFragBytes         = 4 * 2 * 16 // a thread's 8 int4 accumulator fragments per m-block (:1176-1192)
	marlinBlockRows         = 16
	marlinQuarterBits       = 4 // b_thread_vecs: 1 for 4-bit weights, 2 for 8-bit (:630)
)

// marlinSliceSerial is one slice's barriers, round trips and shared-memory bytes for a block of bsm rows,
// a thread_n tile tn and threads threads over weights of bits bits: start_pipes' wait, thread_block_reduce
// (:1161-1214: red_off = threads/b_sh_stride_threads/2; per 16-row m-block, rounds i = red_off, red_off/2,
// …, 1 each ending in a barrier, threads with red_idx in [i, 2i) write their fragments and, below red_off,
// read two; then red_idx 0 reads one and a barrier) and write_result's bf16 tile written and read once.
// Block size 8 moves half the fragments (j += 2) and writes 8 rows.
func marlinSliceSerial(bsm, tn, threads int64, bits int) (chain, trips, smem float64) {
	tmb := motifs.Cdiv(bsm, marlinBlockRows)
	vecs := int64(1)
	if bits > marlinQuarterBits {
		vecs = 2
	}
	pack := int64(32 / max(bits, 1))
	stride := tn * 16 / pack / 4 / vecs // b_sh_stride_threads (:629-631)
	frag := int64(marlinFragBytes)
	rows := tmb * marlinBlockRows
	if bsm == 8 {
		frag /= 2
		rows = 8
	}
	redOff := threads / max(stride, 1) / 2
	syncs := int64(marlinPipeSyncs + marlinWriteSyncs)
	var red int64
	if redOff >= 1 {
		per := int64(1) // the barrier after red_idx 0's read
		bytes := stride * frag
		for i := redOff; i > 0; i /= 2 {
			per++
			bytes += i * stride * frag
			if i < redOff {
				bytes += 2 * i * stride * frag
			}
		}
		syncs += tmb * per
		red = tmb * bytes
	}
	return float64(syncs), float64(marlinSliceTrips), float64(red + 2*rows*tn*bf16)
}

// marlinSlices is the busiest CTA's slices (tiles it opens a pipeline for) and the MoE blocks it loads,
// for global tiles of kt k-tiles over grid CTAs and n column tiles per block. vLLM's DP part loads a
// block for every whole tile (init_part1_slice, :576-587); a stripe of iters k-tiles opens ⌈iters/kt⌉
// slices, one more where it starts inside a tile, and loads a block where its column passes n (:654-657
// and SGLang :692-696); the classic stripes are one such stripe.
func marlinSlices(global, kt, grid, n float64, classic bool) (slices, blocks float64) {
	stripe := func(iters float64) (float64, float64) {
		if iters <= 0 {
			return 0, 0
		}
		s := math.Ceil(iters / kt)
		if math.Mod(iters, kt) != 0 {
			s++
		}
		return s, min(s, math.Ceil(s/n)+1)
	}
	if classic {
		busy, _, _ := marlinClassicStripes(global, kt, grid)
		return stripe(busy)
	}
	part2, part1 := global, 0.0
	if global > grid { // marlinStripes' partition (:353-358)
		part2 = math.Mod(global, grid)
		if part2+part2+part2 <= grid {
			part2 += grid
		}
		part1 = (global - part2) / grid
	}
	s, b := stripe(math.Ceil(kt * part2 / grid))
	return part1 + s, part1 + b
}
