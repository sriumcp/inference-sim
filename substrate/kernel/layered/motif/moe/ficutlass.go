// Original to blis. EXPERIMENTAL (DESIGN_R4 §2, Layer 3). Ports breadth/lower_moe.py lower_cutlass (family
// cutlass_fi_v, fp8_block: the "dg_jit" alternative), _scale_1x128_grouped, _dgjit_gemm, _smem_tile, _dg_kchain
// (lockstep), _act and gemm (persistent) at 88021c79a for FlashInfer's CUTLASS fused MoE with DeepSeek block-scale
// weights, re-cited at the FlashInfer release vLLM@3b3ffc97 pins (requirements/cuda.txt:13, flashinfer-python
// 0.7.6.post1, wheel sha256 f5b75b70...). FCM is csrc/fused_moe/cutlass_backend/cutlass_fused_moe_kernels.cuh, FIK
// csrc/nv_internal/tensorrt_llm/kernels/cutlass_kernels/fp8_blockscale_gemm/fp8_blockscale_gemm_kernel.cuh, FIB
// .../fp8_blockscale_gemm/fp8_blockscale_gemm.cu, FIJ csrc/nv_internal/tensorrt_llm/deep_gemm/jit_utils.cuh, all in
// that wheel's flashinfer/data/csrc.
//
// runMoe (FCM:4203-4560) with use_deepseek_fp8_block_scale: the prologue that sorts the token-expert rows by local
// expert (fused for at most 256 tokens, top-k in {1,2,4,6,8} and log2(L+1)+1 <= 9, FCM:560-650; else the three
// prefix-sum kernels, FCM:652-1000), expandInputRows (bf16 rows gathered per local expert, FCM:4466-4475), the
// empty-rank pad under expert parallelism without all-to-all (FCM:1944-1978,4496-4504), per GEMM the internal 1x128
// activation quantization (scale_1x128_kernel, FIK:1522-1541) and the DeepGEMM-JIT grouped GEMM (FIK:1470-1512),
// doActivation between them, and finalizeMoeRouting (the top-k combine). Counts only, no θ, no time.

package moe

import (
	"fmt"
	"math"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/facts"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/motifs"
)

// The FlashInfer CUTLASS MoE kernels (row flashinfer cutlass_fused_moe; KernelIDs 34-39 of this family).
const (
	// KernelFIPrologue is the row sort: fusedBuildExpertMapsSortFirstToken, or block/global/mergeExpertPrefixSum,
	// plus padEmptyFp8BlockScaleMoeInput under expert parallelism.
	KernelFIPrologue facts.KernelID = 34
	// KernelFIExpand is expandInputRows: each token's row copied to its local experts' rows.
	KernelFIExpand facts.KernelID = 35
	// KernelFIGroupedGEMM is one block-scale grouped GEMM: its scale_1x128 quantization and the DeepGEMM-JIT
	// grouped kernel (GroupedWithOffset, or its swap-AB form). Instance: Tile (block_m, block_n, 128) in the
	// kernel's own M and N, Stages, Algo AlgoSwapAB.
	KernelFIGroupedGEMM facts.KernelID = 36
	// KernelFIActivation is doActivation (gated SiLU over the w13 output).
	KernelFIActivation facts.KernelID = 37
	// KernelFIFinalize is finalizeMoeRouting: each token's k rows scaled and summed.
	KernelFIFinalize facts.KernelID = 38
)

// AlgoSwapAB marks a KernelFIGroupedGEMM instance that runs the swap-AB kernel (FIK:1496-1511): the weight's
// output features tile the kernel's M (block_m), the tokens its N (block_n).
const AlgoSwapAB = 1

// Expert parallelism: bits 12-15 of a shape's flags state log2 of the expert-parallel width (the ranks the E
// experts are split over, a power of two up to 2^15; 0: one rank). Bits 24-31 are the engine's kernel tag
// (motif/csa TagShift), never used here.
const epShift = 12

// EPFlags states expert-parallel width ep (a power of two, EPWidthOK) in a shape's flags.
func EPFlags(ep int64) uint32 {
	var lg uint32
	for ep > 1 {
		ep >>= 1
		lg++
	}
	return (lg & 0xf) << epShift
}

// EPWidthOK is whether EPFlags can state width ep.
func EPWidthOK(ep int64) bool { return ep >= 1 && ep&(ep-1) == 0 && ep < 1<<15 }

// EPOf is the expert-parallel width EPFlags stated in flags, at least 1.
func EPOf(flags uint32) int64 { return int64(1) << ((flags >> epShift) & 0xf) }

// Launch geometry read from the FlashInfer sources cited above.
const (
	fiPrologueThreads   = 256 // fused prologue: round 3's block (FCM:560-575 buckets 32..256 by tokens; one CTA)
	fiFusedMaxTokens    = 256 // FCM:561
	fiFusedMaxExpertLog = 9   // FCM:629-631: floor(log2(L+1)) + 1 <= 9
	fiScaleThreads      = 256 // FIK:1523 NumThreads
	fiScaleWarps        = fiScaleThreads / 32
	fiScaleGroup        = 128 // 1x128 groups, FIK:1524
	fiScaleShuffles     = 5   // warp max reduction rounds (FIK:895-1000)
	fiScaleCCPerGroup   = 128 * 5
	fiSwapThreshold     = 32 // FIK:1480-1481: 32 on H100/H200 (64 only on a 78-SM H20)
	fiPadThreads        = 256
	fiBlockK            = 128
	fiPromoteOps        = 2  // C_DG_DRAIN: FFMA per accumulator element per k-block (round 3 R11_SLOTS off)
	fiTileSteps         = 3  // C_DG_TILE: on-chip steps per persistent tile
	fpScale             = 4  // fp32 scale
	fiSmemTouches       = 2  // A-scale and epilogue bytes are written to smem then read (round 3 _smem_tile)
	fiOpsPerMAC         = 2  // multiply and add
	fiSortBytes         = 12 // fused sort: bytes per routed id (round 3)
	fiSortOps           = 8  // fused sort: operations per routed id (round 3)
	fiSortDep           = 3  // fused sort: dependent round trips (round 3)
	fiScanDep           = 2  // prefix-sum kernels and pad: dependent round trips (round 3)
	fiScanOps           = 2  // a load and a compare per id or count
	fiRW                = 2  // read once, written once
	fiScatterWords      = 4  // per routed pair the scatter kernel writes four int32 maps (round 3)
	fiScaleAlign        = 4  // scale_1x128 rows aligned to 4 (FIK:1530)
	fiGateUp            = 2  // gated activation reads gate and up halves
)

// fiCounts is a shape's routing on this rank: tokens, top-k, the global and local experts, the rank's rows.
type fiCounts struct {
	r           Routing
	t, k, e, l  int64
	pairs, nAct float64
}

func fiRouting(s *motif.Shape) (fiCounts, error) {
	t, k, e := max(s.M, 1), s.Batch, s.Groups
	ep := EPOf(s.Flags)
	if k <= 0 || e <= 0 || e%ep != 0 || k > e {
		return fiCounts{}, fmt.Errorf("flashinfer cutlass moe: top_k %d of %d experts over %d ranks", k, e, ep)
	}
	r := Routing{T: t, E: e, K: k, L: e / ep, Spread: s.Spread, Growth: s.SpreadGrowth, Fresh: s.Fresh, Busy: s.Busy}
	return fiCounts{r: r, t: t, k: k, e: e, l: e / ep, pairs: r.LocalPairs(), nAct: r.Active()}, nil
}

// smallF is lower_moe.py small with real-valued amounts (expected rows): grid CTAs of threads, total CUDA-core
// operations, HBM and L2 bytes, dependent round trips.
func smallF(grid float64, threads int64, cc, hbm, l2 float64, dep int64, graph float64) motif.Work {
	g := max(math.Ceil(grid), 1)
	w := motif.NewWork()
	w.Grid, w.Units = g, g
	w.Occ = float64(min(int64(maxCTAsPerSM), smThreads/threads))
	w.CC = cc / g
	w.HBM, w.L2 = hbm, l2
	w.Dep = float64(dep)
	w.Graph = graph
	return w
}

// times is an expected (real-valued) count x times an integer amount per unit.
func times(x float64, n int64) float64 { return x * float64(n) }

// per is an expected count x divided by an integer unit size.
func per(x float64, n int64) float64 { return x / float64(n) }

// ewF is lower_moe.py ew over real-valued elements: one 256-thread CTA per 2048 elements (capped at maxGrid when
// positive), cc and sfu operations per element.
func ewF(elems, rd, wr, l2 float64, cc, sfu int64, maxGrid int64, graph float64) motif.Work {
	grid := max(math.Ceil(per(elems, ewThreads*ewVec)), 1)
	if maxGrid > 0 {
		grid = min(grid, float64(maxGrid))
	}
	w := smallF(grid, ewThreads, times(elems, cc), rd+wr, l2, 1, graph)
	w.SFU = times(elems, sfu) / w.Grid
	return w
}

// FIPrologue (KernelFIPrologue). Shape: M tokens, Batch top_k, Groups the experts, EPFlags; FlagGraph. The fused
// sort is one CTA (round 3's counts: 8 operations, 12 bytes per routed id, the L+1 offsets); otherwise the three
// prefix-sum kernels at the grids computeNumTokensPerBlock gives (FCM:652-661,700-730,830-840,960-992): L x
// ceil(T / n) CTAs of n threads (each reading its tokens' k ids and scanning), one CTA over the L x blocks counts,
// L x blocks CTAs scattering the rows. Under expert parallelism the pad kernel (one CTA, the L+1 offsets) follows, but
// for the rows of per-tensor FP8 (Out fp8), which the block-scale path's pad does not concern.
func FIPrologue(_ facts.Instance, s motif.Shape, _ motif.Load, _ facts.KernelFacts, _ *motif.Env, dst []motif.Work) ([]motif.Work, error) {
	c, err := fiRouting(&s)
	if err != nil {
		return dst, err
	}
	g, first := motifs.Graph(&s), len(dst)
	t, k, l := c.t, c.k, c.l
	expertLog := int64(math.Floor(math.Log2(float64(c.l+1)))) + 1
	switch {
	case c.t <= fiFusedMaxTokens && expertLog <= fiFusedMaxExpertLog && (c.k == 1 || c.k == 2 || c.k == 4 || c.k == 6 || c.k == 8):
		hbm := float64(t*k*fiSortBytes + l*expertRowMeta)
		dst = append(dst, smallF(1, fiPrologueThreads, float64(t*k*fiSortOps), hbm, hbm, fiSortDep, g))
	default:
		n := int64(1024)
		for p := int64(32); p <= 1024; p *= 2 {
			if motifs.Cdiv(c.t, p)*c.l <= p {
				n = p
				break
			}
		}
		cells := l * motifs.Cdiv(t, n)
		cf := float64(cells)
		// block kernel: every CTA reads its n tokens' k ids (from L2 after the first expert) and compares each
		hbmB := float64(t*k*idx+cells*idx) + times(c.pairs, idx)
		l2B := float64(l*t*k*idx+cells*idx) + times(c.pairs, idx)
		dst = append(dst, smallF(cf, n, float64(cells*n*k*fiScanOps), hbmB, l2B, fiScanDep, g))
		hbmG := float64(cells*idx*fiRW + (l+1)*idx64)
		dst = append(dst, smallF(1, min(n, 1024), float64(cells*fiScanOps), hbmG, hbmG, fiScanDep, g))
		hbmM := float64(cells*idx*fiRW) + times(c.pairs, idx*fiScatterWords)
		dst = append(dst, smallF(cf, n, times(c.pairs, fiScatterWords), hbmM, hbmM, fiScanDep, g))
	}
	if EPOf(s.Flags) > 1 && s.Out != plan.DtypeFP8 {
		hbm := float64((l + 1) * idx64 * fiRW)
		dst = append(dst, smallF(1, fiPadThreads, float64(l+1), hbm, hbm, fiScanDep, g))
	}
	for i := first + 1; i < len(dst) && s.Out == plan.DtypeNVFP4 && g != 0; i++ {
		dst[i].Linked = true // each waits for the one before (ficutlass_nvfp4.go)
	}
	return dst, nil
}

// FIExpand (KernelFIExpand): expandInputRows. Shape: M tokens, K hidden, Batch top_k, Groups experts, EPFlags;
// FlagGraph. It reads each token's bf16 row once and writes it to each of its local rows (bf16: the block-scale path
// takes the unquantized activation, vLLM experts/flashinfer_cutlass_moe.py:387-396@3b3ffc97, and the GEMMs' 1x128
// quantization reads bf16, FIK:1538), or fp8 rows where the activation was quantized to fp8 first (Out fp8), or it quantizes
// the bf16 rows to NVFP4 as it copies them (Out nvfp4: ficutlass_nvfp4.go); grid at most SMs x 8 (round 3).
func FIExpand(_ facts.Instance, s motif.Shape, _ motif.Load, _ facts.KernelFacts, env *motif.Env, dst []motif.Work) ([]motif.Work, error) {
	c, err := fiRouting(&s)
	if err != nil || s.K <= 0 {
		return dst, fmt.Errorf("flashinfer cutlass moe expand: hidden %d: %v", s.K, err)
	}
	rows := c.pairs * float64(s.K)
	if s.Out == plan.DtypeNVFP4 {
		wr := fp4Bytes(rows)
		return append(dst, ewF(rows, float64(c.t*s.K*bf16), wr, times(rows, bf16)+wr, fpxQuantOps, 0, int64(env.SMs)*8, motifs.Graph(&s))), nil
	}
	el := int64(bf16)
	if s.Out == plan.DtypeFP8 {
		el = fp8
	}
	return append(dst, ewF(rows, float64(c.t*s.K*el), times(rows, el), times(rows, el*fiRW), 1, 0, int64(env.SMs)*8, motifs.Graph(&s))), nil
}

// FIActivation (KernelFIActivation): doActivation, gated SiLU over the local rows. Shape: N the intermediate per
// expert, Batch top_k, Groups experts, EPFlags; FlagGraph. Reads 2·N and writes N bf16 per row (the w2 GEMM's
// quantization reads bf16), or quantizes what it writes to NVFP4 (Out nvfp4).
func FIActivation(_ facts.Instance, s motif.Shape, _ motif.Load, _ facts.KernelFacts, _ *motif.Env, dst []motif.Work) ([]motif.Work, error) {
	c, err := fiRouting(&s)
	if err != nil || s.N <= 0 {
		return dst, fmt.Errorf("flashinfer cutlass moe activation: intermediate %d: %v", s.N, err)
	}
	el, ops := c.pairs*float64(s.N), int64(6)
	if s.Flags&FlagClampedGLU != 0 {
		ops = clampedGLUOps
	}
	if s.Out == plan.DtypeNVFP4 {
		wr := fp4Bytes(el)
		return append(dst, ewF(el, times(el, fiGateUp*bf16), wr, times(el, fiGateUp*bf16)+wr, ops+fpxQuantOps, 2, 0, motifs.Graph(&s))), nil
	}
	return append(dst, ewF(el, times(el, fiGateUp*bf16), times(el, bf16), times(el, (fiGateUp+1)*bf16), ops, 2, 0, motifs.Graph(&s))), nil
}

// FIFinalize (KernelFIFinalize): finalizeMoeRouting, one CTA per token: each of the rank's rows read, scaled and
// summed into the token's output (round 3's counts: 3 operations per row element, 2 per output element).
func FIFinalize(_ facts.Instance, s motif.Shape, _ motif.Load, _ facts.KernelFacts, _ *motif.Env, dst []motif.Work) ([]motif.Work, error) {
	c, err := fiRouting(&s)
	if err != nil || s.N <= 0 {
		return dst, fmt.Errorf("flashinfer cutlass moe finalize: hidden %d: %v", s.N, err)
	}
	h, t := s.N, c.t
	hbm := times(c.pairs, h*bf16+idx64) + float64(t*h*bf16)
	return append(dst, smallF(float64(t), 256, times(c.pairs, h*3)+float64(t*h*2), hbm, hbm, 1, motifs.Graph(&s))), nil
}

// FIGroupedGEMM (KernelFIGroupedGEMM): one block-scale grouped GEMM of the rank's local experts. Shape: M tokens,
// N output features, K input features, Batch top_k, Groups experts, In fp8, BlockFlags(128), EPFlags, FlagDown for
// w2; FlagGraph. Instance from Layer 4 (get_best_gemm_config).
//
// First the activation's 1x128 quantization (FIK:1522-1541): min(SMs, ceil(rows·⌈K/128⌉ / 8)) CTAs of 8 warps,
// rows aligned to 4; each warp walks its groups (a load, 5 shuffles, a store per group) and the expert offsets
// (binary search when rows·⌈K/128⌉ per warp <= L / log2 L).
//
// Then the persistent DeepGEMM-JIT kernel: one CTA per SM (stages fill shared memory), each looping over tiles;
// the token tile is block_m (block_n under swap-AB) over each expert's rows (expected tiles under uniform routing),
// the output tile the other; padding rows count as tensor work; the k-loop's promotion 2 CUDA-core operations per
// accumulator element per k-block (round 3 C_DG_DRAIN); the lockstep math warp-groups' nk drains as the dependent
// MMA chain (C_DG_LOCK); per tile 3 on-chip steps and one global round trip (C_DG_TILE).
func FIGroupedGEMM(inst facts.Instance, s motif.Shape, _ motif.Load, _ facts.KernelFacts, env *motif.Env, dst []motif.Work) ([]motif.Work, error) {
	c, err := fiRouting(&s)
	if err != nil {
		return dst, err
	}
	bm, bn := int64(inst.Tile[0]), int64(inst.Tile[1])
	edge := BlockOf(s.Flags)
	if bm <= 0 || bn <= 0 || s.N <= 0 || s.K <= 0 || edge != fiBlockK || s.In.Bits() != 8 {
		return dst, fmt.Errorf("flashinfer cutlass moe gemm: instance %+v, shape %+v (128x128 block-FP8 only)", inst, s)
	}
	g := motifs.Graph(&s)
	sms := float64(max(env.SMs, 1))
	nk := float64(motifs.Cdiv(s.K, fiBlockK))
	l := float64(c.l)

	// scale_1x128_kernel over the rank's rows
	rows := c.pairs
	groups := max(rows*nk, 1)
	nb := min(sms, math.Ceil(per(times(math.Ceil(per(rows, fiScaleAlign)), fiScaleAlign)*nk, fiScaleWarps)))
	nw := times(max(nb, 1), fiScaleWarps)
	it := math.Ceil(groups / nw)
	l2E := math.Ceil(math.Log2(float64(max(c.l, 2))))
	walk := l
	if rows*nk/nw <= l/l2E {
		walk = min(it, l) * l2E
	}
	qh := times(rows, s.K*(bf16+fp8)) + times(rows*nk, fpScale) + float64(c.l*expertRowMeta)
	q := motif.NewWork()
	q.Grid, q.Units, q.Occ = nw, nw, fiScaleWarps
	q.CC = times(it, fiScaleCCPerGroup)
	q.HBM, q.L2 = qh, qh
	q.UGdep = it
	q.UChain = times(it, fiScaleShuffles) + walk
	q.Graph = g
	dst = append(dst, q)

	return append(dst, persistentGrouped(&c, &s, bm, bn, inst.Algo == AlgoSwapAB, 1, 1, env)), nil
}

// persistentGrouped is DeepGEMM's grouped kernel over the rank's rows of block-FP8 weights with 128x128 scales: one CTA per
// SM looping over bm x bn tiles, the tokens along M (along N under swap-AB). mcA and mcB are the CTAs that share one load of
// the tile's A and B (a cluster along N, or along M).
func persistentGrouped(c *fiCounts, s *motif.Shape, bm, bn int64, swap bool, mcA, mcB int64, env *motif.Env) motif.Work {
	n, k, edge := float64(s.N), float64(s.K), BlockOf(s.Flags)
	nk := float64(motifs.Cdiv(s.K, fiBlockK))
	tok, out := bm, bn
	if swap {
		tok, out = bn, bm
	}
	tiles := c.r.Tiles(tok)
	nTiles := float64(motifs.Cdiv(s.N, out))
	work := max(tiles*nTiles, 1)
	grid := min(work, float64(max(env.SMs, 1)))
	rowsMMA := tiles * float64(tok)
	wb := float64(edge*edge+fpScale) / float64(edge*edge)
	hbm := c.nAct*n*k*wb + times(c.pairs, s.K*fp8+s.N*bf16)
	l2 := nTiles*times(c.pairs, s.K*fp8)/float64(mcA) + tiles*nTiles*float64(out)*k*wb/float64(mcB) + times(c.pairs, s.N*bf16)
	wgs := max(bm/wgmmaM, 1)
	var sfa int64
	if !swap {
		sfa = bm * fpScale
	}
	smem := nk*float64(fiBlockK*((bm+bn)+(bm+wgs*bn))+fiSmemTouches*sfa) + float64(fiSmemTouches*bm*bn*bf16)
	w := motif.NewWork()
	w.Grid, w.Units, w.Occ = grid, work, 1
	w.TCFP8 = rowsMMA * nTiles * float64(out*fiOpsPerMAC) * k / work
	w.CC = rowsMMA * nTiles * float64(out*fiPromoteOps) * nk / work
	w.HBM, w.L2 = hbm, max(l2, hbm)
	w.Dep = 2
	w.UChain, w.UMchain, w.UGdep = fiTileSteps, nk, 1
	w.Smem = smem
	w.Graph = motifs.Graph(s)
	return w
}

func init() {
	motifs.Register(KernelFIPrologue, FIPrologue)
	motifs.Register(KernelFIExpand, FIExpand)
	motifs.Register(KernelFIGroupedGEMM, FIGroupedGEMM)
	motifs.Register(KernelFIActivation, FIActivation)
	motifs.Register(KernelFIFinalize, FIFinalize)
}
