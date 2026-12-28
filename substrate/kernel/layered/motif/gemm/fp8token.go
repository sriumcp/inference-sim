// Original to blis. EXPERIMENTAL (substrate/registry/experiments/invariance/DESIGN_R4.md §2, Layer 3).
// Ports breadth/lower_gemm.py gemm() for gemm_dtype fp8 with kernel_source CutlassFP8ScaledMMLinearKernel
// (the main launch: lowering/vllm_fp8_linear.py cutlass_fp8_configs tiles, _struct's multicast, phi's
// U2; the act_quant launch from lowering/inductor_fp8_quant.py quant_launch), at round 3 (88021c79a), in
// the step context step/compose.py sets (cold weights: every byte from HBM).

package gemm

import (
	"fmt"
	"math"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/facts"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/motifs"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/trtform"
)

// The per-token fp8 linear's kernels.
const (
	// KernelFP8ScaledMM is CUTLASS 3.x sm90 scaled_mm for an fp8 activation with per-token scales and
	// an fp8 weight with per-channel scales (csrc/quantization/w8a8/cutlass/c3x/scaled_mm_sm90_fp8*).
	// Instance: Tile {BM, BN, BK} as compiled, Algo ScaledMMAlgo(cluster M, cluster N, swap AB).
	KernelFP8ScaledMM facts.KernelID = 111
	// KernelTokenQuant is an Inductor-generated per-token dynamic fp8 quantization: one program per
	// XBLOCK rows, an amax loop then a quantize loop over R0-element blocks. Instance: Tile {R0
	// block, XBLOCK}, Warps the program's warps.
	KernelTokenQuant facts.KernelID = 112
)

// ScaledMMAlgo packs a scaled_mm configuration's cluster shape (each at most 7) and swap-AB flag
// into an Instance.Algo.
func ScaledMMAlgo(clusterM, clusterN int, swap bool) uint8 {
	a := uint8(clusterM&7) | uint8(clusterN&7)<<3
	if swap {
		a |= 1 << 6
	}
	return a
}

// scaledMMAlgo unpacks ScaledMMAlgo.
func scaledMMAlgo(a uint8) (clusterM, clusterN int64, swap bool) {
	return int64(max(a&7, 1)), int64(max((a>>3)&7, 1)), a&(1<<6) != 0
}

// scaledMMAlign is the multiple the weight's K and N are padded to at load
// (vllm/model_executor/kernels/linear/scaled_mm/cutlass.py, process_weights_after_loading).
const scaledMMAlign = 16

// ScaledMM is KernelFP8ScaledMM for Shape {M tokens, N, K, In fp8, Out bf16, Flags FlagGraph}: with
// swap AB the kernel computes D^T (problem shape (N, M, K)); one unit per output tile, the tiles'
// fp8 MMAs over ceil(K/BK) k-blocks, HBM the compulsory bytes (A, B one byte, D bf16) and L2 the
// tiles' A and B stage bytes over their multicast shares plus D, at least HBM. Round 3 takes the
// grid as the tile count and occupancy 1.
//
// On compute capability 10 it is FlashInfer's CUTLASS build of the same product, counted as every tiled product there.
func ScaledMM(inst facts.Instance, s motif.Shape, _ motif.Load, _ facts.KernelFacts, env *motif.Env, dst []motif.Work) ([]motif.Work, error) {
	if s.In != plan.DtypeFP8 || s.Out != plan.DtypeBF16 {
		return dst, fmt.Errorf("layer 3 (cost): scaled_mm prices fp8 -> bf16, not %q -> %q", s.In, s.Out)
	}
	m, n, k := max(s.M, 1), s.N, s.K
	bm, bn, bk := int64(inst.Tile[0]), int64(inst.Tile[1]), int64(inst.Tile[2])
	if n <= 0 || k <= 0 || bm <= 0 || bn <= 0 || bk <= 0 {
		return dst, fmt.Errorf("layer 3 (cost): scaled_mm N %d, K %d, tile %v", n, k, inst.Tile)
	}
	if env != nil && env.Chip != nil {
		if major, ok := env.Chip.CapabilityMajor(); ok && major == 10 {
			t := fp8Tiled(m, n, bm, bn)
			return append(dst, t.work(m, n, k, env, &s)), nil
		}
	}
	cm, cn, swap := scaledMMAlgo(inst.Algo)
	np, kp := motifs.Cdiv(n, scaledMMAlign)*scaledMMAlign, motifs.Cdiv(k, scaledMMAlign)*scaledMMAlign
	km, kn := m, np
	if swap {
		km, kn = np, m
	}
	// CUTLASS hands tiles to whole clusters: one that hangs over the output still computes all of its tiles
	// (cutlass/gemm/kernel/tile_scheduler_params.h PersistentTileSchedulerSm90Params::initialize, v4.4.1; no swizzle).
	tiles := motifs.Cdiv(km, bm*cm) * cm * motifs.Cdiv(kn, bn*cn) * cn
	nk := motifs.Cdiv(kp, bk)
	out := m * n * outBytes
	u2 := float64((m*k+k*n)*fp8Bytes + out)
	stage := float64(bm)/float64(cn) + float64(bn)/float64(cm)
	w := motif.NewWork()
	w.Grid, w.Units = float64(tiles), float64(tiles)
	w.TCFP8 = float64(2 * bm * bn * bk * nk)
	w.HBM = u2
	w.L2 = max(float64(tiles)*stage*float64(bk*nk*fp8Bytes)+float64(out), u2)
	w.Graph = motifs.Graph(&s)
	motifs.Pipelined(&w, int64(inst.Stages), (bm/cn+bn/cm)*bk*fp8Bytes)
	return append(dst, w), nil
}

// fp8Tiled is FlashInfer's CUTLASS fp8 product (one scale a tensor) on tiles of bm x bn.
func fp8Tiled(m, n, bm, bn int64) tiled {
	return tiled{tiles: motifs.Cdiv(m, bm) * motifs.Cdiv(n, bn), rows: bm, cols: bn, flops: trtform.FP8Flops,
		num: 1, den: 1, pad: tiledRows, in: [2]int64{m, n}}
}

// TunedFP8Tile is the tile FlashInfer's autotuner finds fastest for that product among its candidates
// (include/flashinfer/gemm/fp8_gemm_cutlass_template.h getConfigs at v0.3.0): the least clocks, its reads counted.
func TunedFP8Tile(m, n, k int64, sms int) (rows, cols int64) {
	env, best := motif.Env{SMs: sms}, math.Inf(1)
	for _, r := range [...]int64{64, 128} {
		for _, c := range [...]int64{64, 128, 256} {
			t := fp8Tiled(m, n, r, c)
			w := t.work(m, n, k, &env, &motif.Shape{})
			if clocks := w.Clocks + w.Tail + w.Load/trtform.SharedBytes; clocks < best {
				rows, cols, best = r, c, clocks
			}
		}
	}
	return rows, cols
}

// Token quant constants (lowering/inductor_fp8_quant.py quant_launch; lower_gemm.py): the amax and
// quantize passes each read the bf16 row, the fp8 row and one fp32 scale per row are written; each
// pass issues one dependent global load per R0 block; the block reduction is 5 warp-shuffle rounds,
// a shared-memory barrier, log2(warps) rounds and the scale broadcast barrier.
const (
	quantPasses     = 2
	quantChainFixed = 7
	warpThreads     = 32
)

// TokenQuant is KernelTokenQuant for Shape {M rows, K the row's elements, In bf16, Out fp8, Flags
// FlagGraph}.
func TokenQuant(inst facts.Instance, s motif.Shape, _ motif.Load, _ facts.KernelFacts, _ *motif.Env, dst []motif.Work) ([]motif.Work, error) {
	if s.In != plan.DtypeBF16 || s.Out != plan.DtypeFP8 {
		return dst, fmt.Errorf("layer 3 (cost): token quant prices bf16 -> fp8, not %q -> %q", s.In, s.Out)
	}
	r0, xb, warps := int64(inst.Tile[0]), int64(inst.Tile[1]), int64(inst.Warps)
	if s.K <= 0 || r0 <= 0 || xb <= 0 || warps <= 0 {
		return dst, fmt.Errorf("layer 3 (cost): token quant K %d, config %v warps %d", s.K, inst.Tile, warps)
	}
	m, k := max(s.M, 1), s.K
	grid := motifs.Cdiv(m, xb)
	w := motif.NewWork()
	w.Grid, w.Units = float64(grid), float64(grid)
	w.Occ = float64(min(max(residentThreads/(warps*warpThreads), 1), 32))
	b := quantPasses*m*k*outBytes + m*k*fp8Bytes + scaleBytes*m
	w.HBM, w.L2 = float64(b), float64(b)
	w.UGdep = float64(quantPasses * max(motifs.Cdiv(k, r0), 1))
	w.UChain = quantChainFixed + math.Log2(float64(warps))
	w.Graph = motifs.Graph(&s)
	return append(dst, w), nil
}

func init() {
	motifs.Register(KernelFP8ScaledMM, ScaledMM)
	motifs.Register(KernelTokenQuant, TokenQuant)
}
