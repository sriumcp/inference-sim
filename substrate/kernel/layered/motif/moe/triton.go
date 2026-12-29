// Original to blis. EXPERIMENTAL (DESIGN_R4 §2, Layer 3). Ports breadth/lower_moe.py lower_triton (vLLM >= 0.24
// branch, fp8_block), gemm (non-persistent), _router (kind "bias") and occ_of at 88021c79a for vLLM's TritonExperts
// with block-FP8 weights. Kernel sources at vLLM@3b3ffc97: vllm/model_executor/layers/fused_moe/fused_moe.py:961-964
// (grid = cdiv(EM, BLOCK_SIZE_M) x cdiv(N, BLOCK_SIZE_N)), :447 (naive_block_assignment: one block per token-expert
// row), :601-623 (the k-loop: a_scale and b_scale loads, dot, promotion), utils.py:874-879 (enable_swap_ab);
// moe_align_block_size.py (max_num_tokens_padded); csrc/moe/topk_softmax_kernels.cu:746-800,890,1119-1155
// (topk_sigmoid: topkGating with SCORING_SIGMOID, 4 warps per block, one warp per token).

package moe

import (
	"fmt"
	"math"

	"github.com/inference-sim/inference-sim/substrate/kernel/layered/facts"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/motifs"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/trtform"
)

// The Triton family's kernels (KernelIDs 26-39 are this family's).
const (
	// KernelFusedMoE is vLLM's Triton fused_moe_kernel (row vllm-csrc triton.moe[jit]).
	KernelFusedMoE facts.KernelID = 26
	// KernelTopkSigmoid is vLLM's topk_sigmoid with a score-correction bias (row vllm-csrc _moe_C.routing).
	KernelTopkSigmoid facts.KernelID = 27
)

// Flags of the Triton family's shapes (a motif's own flags start at bit 8; FlagDown is bit 8).
const (
	// FlagNaive marks a fused_moe_kernel launch under naive block assignment: no moe_align_block_size, one
	// BLOCK_SIZE_M block per token-expert row (fused_moe.py:1787-1810@3b3ffc97).
	FlagNaive uint32 = 1 << 9
	// FlagBias marks a routing reduction that scores with a sigmoid and adds a score-correction bias
	// (fused_topk_bias, router/fused_topk_bias_router.py:227-236@3b3ffc97): topk_sigmoid.
	FlagBias uint32 = 1 << 10
	// FlagTriton marks a routing scan that aligns for the Triton fused_moe_kernel: its block size is the
	// Triton config's BLOCK_SIZE_M (fused_moe.py:1812-1818@3b3ffc97), not Marlin's.
	FlagTriton uint32 = 1 << 11
	// FlagUntuned marks a launch whose engine has no tuned config file for the device or, for TRT-LLM's experts, did not run
	// FlashInfer's tuner.
	FlagUntuned uint32 = 1 << 24
	// FlagPaddedToTile marks TRT-LLM experts whose engine pads the intermediate size to a work tile's rows whatever the format.
	FlagPaddedToTile uint32 = 1 << 25
	// FlagMegaMoE runs the experts of a data-parallel group and their exchange as DeepGEMM's one launch (MegaMoE).
	FlagMegaMoE uint32 = 1 << 26
	// FlagMegaV020 and FlagMegaV026 choose MegaMoE's tiles as sgl-deep-gemm does from 0.2.0 and from 0.2.6 (megaRowsOf).
	FlagMegaV020 uint32 = 1 << 10
	FlagMegaV026 uint32 = 1 << 11
	// FlagRoutesApart is FlashInfer up to 0.6.7 on DeepSeek's routing: the choice of the experts is a launch before the sort.
	FlagRoutesApart uint32 = 1 << 27
	// FlagHandsOverRows ends the experts' launches with the second product: a later kernel adds each token's rows.
	FlagHandsOverRows uint32 = 1 << 28
	blockShift               = 16
)

// BlockFlags states the weight's square scale block edge (block-FP8: 128, or the refined edge) in a shape's
// flags, bits 16-23.
func BlockFlags(edge int64) uint32 { return uint32(edge&0xff) << blockShift }

// BlockOf is the scale block edge BlockFlags stated in flags (0: none).
func BlockOf(flags uint32) int64 { return int64(flags>>blockShift) & 0xff }

// Launch configuration of topk_sigmoid (topk_softmax_kernels.cu:890: WARPS_PER_TB 4, one warp per row):
// 128 threads, four tokens per CTA; CUDA-core operations per logit besides the 2k of the top-k passes
// (sigmoid, bias add, select: round 3's 4, guessed).
const (
	sigmoidOps   = 4
	biasBytes    = 4 // fp32 score-correction bias per expert
	fp8          = 1
	ewOutBytes   = 2
	issueOps     = 64 // operations per warp instruction issue at the FP32 rate (sm_90: 32 lanes x 2)
	promoteOps   = 4  // dot * a_scale * b_scale + acc: FMUL + FFMA, two issue slots of 2 operations
	chainWGMMA   = 3  // on-chip waits per k-block, wgmma configs (round 3 C_TRI_WAITS, compiled)
	chainMMASync = 2  // mma.sync configs
	scaleBytes   = 4  // fp32 block scale
	wgmmaM       = 64
	wgmmaN       = 16
	wgmmaKBits   = 256
	maxRegs      = 255 // registers per thread, sm_90
	baseRegs     = 64  // round 3's estimate: 64 + 1.5·BM·BN/threads registers (guessed)
)

// TopkSigmoid is topk_sigmoid with a score-correction bias (KernelTopkSigmoid). Shape: M tokens, Groups
// experts, Batch top_k, In the router logits' type; FlagGraph.
func TopkSigmoid(_ facts.Instance, s motif.Shape, _ motif.Load, _ facts.KernelFacts, _ *motif.Env, dst []motif.Work) ([]motif.Work, error) {
	t, e, k := max(s.M, 1), s.Groups, s.Batch
	lb := int64(s.In.Bits()) / 8
	if e <= 0 || k <= 0 || lb <= 0 {
		return dst, fmt.Errorf("topk_sigmoid: experts %d, top_k %d, logits %q", e, k, s.In)
	}
	return append(dst, small(motifs.Cdiv(t, topkRowsPerCTA), topkThreads, t*e*(sigmoidOps+2*k), t*e,
		t*e*lb+e*biasBytes+t*k*rowBytesTopk, 1, motifs.Graph(&s))), nil
}

// occTriton is occ over a register figure stated as 2·threads·registers and a shared-memory figure stated as
// num/den bytes (round 3's estimates are not integers), in integers.
func occTriton(threads, regsThr2, smemNum, smemDen int64) int64 {
	o := min(smThreads/threads, int64(maxCTAsPerSM))
	o = min(o, 2*smRegs/regsThr2)
	o = min(o, smSmem*smemDen/(smemNum+ctaSmemRsv*smemDen))
	return max(o, 1)
}

// tensorCoreV2 is whether Triton lowers the kernel's tl.dot to mma.sync on sm_90: wgmma needs a multiple of 4
// warps, an MMA M side that is a multiple of 64, an N side that is a multiple of 16 and K at least 256 / 8 bits
// for fp8 (round 3 lowering/triton_mma.py, Triton AccelerateMatmul.cpp / Utility.cpp supportMMA). With SWAP_AB
// the dot is tl.dot(b, a): the MMA's M side is BLOCK_SIZE_N.
// Without the swap (AlgoUnswapped) the M side is BLOCK_SIZE_M. The rule for tcgen05 on sm_100 is the same (supportMMA
// version 5, lib/Analysis/Utility.cpp@triton v3.5.0), and its fallback is mma.sync too.
func tensorCoreV2(bm, bn, bk, warps, bits int64, swaps bool) bool {
	mm, mn := bm, bn
	if swaps && bm < 64 && bn >= 64 { // enable_swap_ab (utils.py:874-879): sm_90, the row's arch
		mm, mn = bn, bm
	}
	return warps%4 != 0 || mm%wgmmaM != 0 || mn%wgmmaN != 0 || bk*bits < wgmmaKBits
}

// AlgoUnswapped marks a fused_moe_kernel build that never computes tl.dot(b, a): bf16 weights, and block-FP8 ones off sm_90
// (SGLang's should_enable_swap_ab, fused_moe_triton_kernels.py:61-69@v0.5.11).
const AlgoUnswapped uint8 = 1

// lineBytes is a line of the L2.
const lineBytes = 128

// FusedMoE is vLLM's Triton fused_moe_kernel over block-FP8 weights (KernelFusedMoE), one launch per GEMM, not
// persistent: cdiv(EM, BLOCK_SIZE_M) x cdiv(N, BLOCK_SIZE_N) CTAs, the blocks past the routed rows returning
// before the k-loop. Shape: M tokens, N output features, K input features, Batch top_k, Groups experts (all on
// this rank), In fp8; flags FlagDown (w2: reads every token-expert row), FlagNaive, BlockFlags(edge) the
// weights' scale block, FlagGraph. Instance: Tile (BLOCK_SIZE_M, N, K), Warps, Stages.
//
// Facts (Layer 2): registers, shared memory, the MMA kind and the k-loop's instructions by class. Where Layer 2
// states none (Regs 0), round 3's estimates: registers min(255, 64 + 1.5·BM·BN/threads), shared memory
// stages·(BM·BK + BK·BN·weight bytes), the MMA kind by Triton's rule and promotion 4 operations per accumulator
// element per k-block. With them, every non-MMA k-loop instruction takes one issue slot of 64 operations.
//
// Over bf16 weights (In bf16, no scale block) nothing is scaled: two bytes an element of A and B, tensor work in bf16, and the
// product accumulates inside the matrix instruction (Triton folds acc + dot(a, b) into the dot). A block-FP8 mma.sync build that
// swaps nothing runs in fp16, to which Triton promotes both operands off sm_89 (AccelerateMatmul.cpp decomposeMixedModeDotOp
// @v3.5.0); the promotion itself is not counted.
func FusedMoE(inst facts.Instance, s motif.Shape, _ motif.Load, f facts.KernelFacts, _ *motif.Env, dst []motif.Work) ([]motif.Work, error) {
	bm, bn, bk := int64(inst.Tile[0]), int64(inst.Tile[1]), int64(inst.Tile[2])
	warps, stages := int64(inst.Warps), int64(inst.Stages)
	g := BlockOf(s.Flags)
	if bm <= 0 || bn <= 0 || bk <= 0 || warps <= 0 || stages <= 0 {
		return dst, fmt.Errorf("fused_moe: instance %+v states no tile, warps or stages", inst)
	}
	bytes := int64(s.In.Bits()) / 8
	scaled := bytes == fp8 && g > 0
	if s.Groups <= 0 || s.Batch <= s.Sink || s.Sink < 0 || s.N <= 0 || s.K <= 0 || !scaled && (bytes != bf16 || g != 0) {
		return dst, fmt.Errorf("fused_moe: shape %+v (block-FP8 or bf16 weights only)", s)
	}
	// Under expert parallelism (EPFlags) the rank holds Groups / width experts and every token is routed. The rows of other
	// ranks' experts come first in the sorted rows, as expert -1's (moe_align_kernel.cu:98 topk_ids[i] + 1), and a block of
	// them writes zeros and returns (filter_expert, write_zeros_to_output, fused_moe_triton_kernels.py:444-460@v0.5.14).
	ep := EPOf(s.Flags)
	r := Routing{T: max(s.M, 1), E: s.Groups, K: s.Batch - s.Sink, Sink: s.Sink, Spread: s.Spread, Growth: s.SpreadGrowth, Fresh: s.Fresh, L: s.Groups / ep, Busy: s.Busy, Balanced: BalancedRouting}
	numel := r.Pairs()
	own := numel
	if ep > 1 {
		own = int64(math.Ceil(r.LocalPairs()))
	}
	naive := s.Flags&FlagNaive != 0
	tiles := r.Tiles(bm)
	em := numel * bm
	if !naive {
		// max_num_tokens_padded (moe_align_block_size.py:137-143@3b3ffc97), capped at the rows' own blocks when the
		// GEMM's A has fewer rows than BLOCK_SIZE_M (fused_moe.py:950-958: A is the tokens for w13, the T·k
		// token-expert rows for w2, whose top_k is 1). Round 3 capped both GEMMs on the token count; the cap
		// binds only where rows < E, where max_num_tokens_padded is already capped, so the two agree.
		mpad := numel + r.L*(bm-1)
		if numel < r.L {
			mpad = min(numel*bm, mpad)
		}
		em = mpad
		aRowsGEMM := r.T
		if s.Flags&FlagDown != 0 {
			aRowsGEMM = numel
		}
		if aRowsGEMM < bm {
			em = min(mpad, numel*bm)
		}
	} else {
		tiles = float64(numel)
	}
	nTiles := motifs.Cdiv(s.N, bn)
	work := max(tiles*float64(nTiles), 1)
	units := max(float64(motifs.Cdiv(em, bm)*nTiles), work)
	// weight bytes per element: (edge² + 4)/edge² (an fp32 scale per edge x edge block)
	wNum, wDen := g*g+scaleBytes, g*g
	if !scaled {
		wNum, wDen = bytes, 1
	}
	aRows := min(rowsRead(&s, r), own)
	out := float64(own * s.N * ewOutBytes)
	hbm := r.Active()*float64(s.N*s.K*wNum)/float64(wDen) + float64(aRows*s.K*bytes) + out
	l2 := tiles*float64(nTiles)*(float64(bm*s.K*bytes)+float64(bn*s.K*wNum)/float64(wDen)) + out
	nk := motifs.Cdiv(s.K, bk)
	threads := warps * 32
	v2 := tensorCoreV2(bm, bn, bk, warps, 8*bytes, inst.Algo != AlgoUnswapped)
	// round 3's estimates: 2·threads·min(255, 64 + 1.5·BM·BN/threads); stages·(BM·BK + BK·BN·wNum/wDen)
	regsThr2 := min(2*threads*maxRegs, 2*threads*baseRegs+3*bm*bn)
	smemNum, smemDen := stages*(bm*bk*bytes*wDen+bk*bn*wNum), wDen
	promNum, promDen := int64(promoteOps), int64(1)
	if !scaled {
		promNum = 0
	}
	if f.Regs > 0 {
		regsThr2, smemNum, smemDen = 2*threads*int64(f.Regs), int64(f.Smem), 1
		v2 = f.MMA == facts.MMAMMASync
		slots := int64(0)
		for c, n := range f.Insts {
			if facts.InstClass(c) != facts.InstMMA {
				slots += int64(n)
			}
		}
		if slots > 0 {
			promNum, promDen = issueOps*warps*slots, bm*bn
		}
	}
	rowsMMA := tiles * float64(bm)
	chain := int64(chainWGMMA)
	em0 := units
	w := motif.NewWork()
	if v2 {
		chain = chainMMASync
		w.MMAV2 = 1
	}
	w.Grid, w.Units = units, units
	w.Occ = float64(occTriton(threads, regsThr2, smemNum, smemDen))
	tc := rowsMMA * float64(nTiles*bn*s.K*2) / units
	if !scaled || v2 && inst.Algo == AlgoUnswapped {
		w.TCBF16 = tc
	} else {
		w.TCFP8 = tc
	}
	w.CC = rowsMMA * float64(nTiles*bn*nk*promNum) / float64(promDen) / units
	w.HBM, w.L2 = hbm, max(l2, hbm)
	w.Graph = motifs.Graph(&s)
	if pass, ok := trtform.FusedBlocks[[3]int64{bm, bn, bk}]; ok && scaled && inst.Algo != AlgoUnswapped {
		d := 0
		if s.Flags&FlagDown != 0 {
			d = 1
		}
		// Empty rows of a tile are masked out of the load (fused_moe_triton_kernels.py:543@v0.5.12), and a tile's first
		// depth step waits for its own operands: only the later ones are fetched behind the products.
		// The L2 serves lines: a block less than a line deep takes each row's line once a step.
		lines := max(1, float64(lineBytes)/float64(bk*bytes))
		reads := float64(own)*float64(nTiles*s.K*bytes) + tiles*float64(nTiles)*float64(bn*s.K*wNum)/float64(wDen)
		w.L2 = max(reads*lines+out, hbm)
		// The program waits for what it loads, not for what it stores.
		w.MemSerial = (w.L2 - out) / w.L2 / float64(nk)
		zeroed := 0.0
		if ep > 1 && !naive {
			// A block of zeros has the row ids to read and its output to write: the ends of a whole one.
			others := max(numel-own, 0)
			zeroed = float64(motifs.Cdiv(others, bm) * nTiles)
			zeros := float64(others * s.N * ewOutBytes)
			w.HBM, w.L2 = w.HBM+zeros, w.L2+zeros
			units = max(units, work+zeroed)
			w.Grid, w.Units = units, units
			w.TCFP8, w.TCBF16, w.CC = w.TCFP8*em0/units, w.TCBF16*em0/units, w.CC*em0/units
		}
		w.UClocks = ((float64(nk)*pass.Step[d]+pass.Ends[d])*work + pass.Ends[d]*zeroed) / units
		w.HitsQueue, w.OwnStart = true, true
		return append(dst, w), nil
	}
	w.Dep = 2
	// idle CTAs return before the k-loop: the per-unit serial terms are the mean over every CTA
	w.UChain = float64(chain*nk) * work / units
	w.UGdep = float64(nk) * work / units
	return append(dst, w), nil
}

func init() {
	motifs.Register(KernelFusedMoE, FusedMoE)
	motifs.Register(KernelTopkSigmoid, TopkSigmoid)
	motifs.ReadsFacts(KernelFusedMoE)
}
