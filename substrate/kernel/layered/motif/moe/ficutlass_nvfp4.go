// Original to blis. EXPERIMENTAL (DESIGN_R4 §2, Layer 3). FlashInfer's CUTLASS fused MoE over NVFP4 weights on compute
// capability 10, at FlashInfer v0.7.4 (77039051, the release SGLang c4af57ff pins): FCM is csrc/fused_moe/cutlass_backend/
// cutlass_fused_moe_kernels.cuh, CH, WSD and WSL cutlass_heuristic.cpp, moe_gemm/moe_gemm_template_dispatch_tma_ws.h and
// moe_gemm/launchers/moe_gemm_tma_ws_launcher.inl under csrc/nv_internal/tensorrt_llm/kernels/cutlass_kernels.
//
// runMoe over bf16 rows (FCM:4260-4509) is the bf16 sequence of ficutlass_bf16.go with two differences: expandInputRows
// quantizes each row to NVFP4 as it copies it (quantizePackedFPXValue, FCM:1679-1712), and doActivation quantizes what it
// writes (FCM:2619-2640), so that no launch quantizes alone. Each launch waits for the one before it and lets the next
// start (enable_pdl, on where the GPU has it: flashinfer/fused_moe/core.py:1265; every kernel's
// cudaGridDependencySynchronize and cudaTriggerProgrammaticLaunchCompletion).
//
// The two products are CUTLASS's KernelPtrArrayTmaWarpSpecialized1SmNvf4Sm100 and ...2SmNvf4Sm100 (WSL:508-524): a block an
// SM takes tile after tile of all experts, streams a tile's operands over the depth, 256 numbers a stage, while its tensor
// cores run, and writes the tile out while the next one streams.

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

// KernelFIGroupedNVFP4 is one of those products; the w13 one's problem also runs the strides kernel before it. Instance: Tile
// {rows, columns, 256}, Algo AlgoSwapAB where the rows are the output features. 256 rows are a pair of blocks on two SMs, each
// with half of the rows and half of the columns' operand.
const KernelFIGroupedNVFP4 facts.KernelID = 33

const (
	fiTileKNVFP4 = 256 // K tile: 128 bytes of NVFP4 (WSD KtileBytes)
	fiBlockRows  = 128 // the rows of a tile an SM computes
	fp4Group     = 16  // the numbers a scale byte covers
	fpxQuantOps  = 5   // scale, clamp and round an element, as the engines' other quantizers count
	fp4Step      = 128 // the depth the load and the product of a step are counted over
)

// fp4Bytes is the bytes of x NVFP4 numbers with their scales.
func fp4Bytes(x float64) float64 { return per(x, 2) + per(x, fp4Group) }

// fiFP4Tiles are the tiles CUTLASS's candidates hold for NVFP4 at compute capability 10 (CH
// get_candidate_configs_sm100_dynamic_cluster_shape, FP4_ONLY), each with its operands as they are and swapped
// (moe_gemm_template_dispatch.h swap_ab_configs). The clusters that share a load do not change an SM's own work.
var fiFP4Tiles = [...][2]int64{{128, 64}, {128, 128}, {128, 256}, {256, 64}, {256, 128}, {256, 256}}

// fiFP4 is what a product costs the SMs at a tile.
type fiFP4 struct {
	tiles, deep, wide float64 // all tiles, those of the busiest SM, and the SMs that hold one
	stream, load      float64 // clocks and bytes of a tile's walk over the depth
	tail              float64 // clocks to write a tile
	flops             float64 // tensor operations of the launch
}

func fiFP4At(c *fiCounts, s *motif.Shape, rows, cols int64, swap bool, sms int64) (p fiFP4) {
	tok, out := rows, cols
	if swap {
		tok, out = cols, rows
	}
	tokens := c.r.Tiles(tok)
	p.tiles = max(tokens*float64(motifs.Cdiv(s.N, out)), 1)
	pair := rows / fiBlockRows
	p.deep, _ = trtBlocksOf(p.tiles, c.r.Balanced, float64(sms/pair))
	p.wide = max(min(p.tiles*float64(pair), float64(sms)), 1)
	// The copy engine reads what a tile holds of an operand, not what hangs over its end.
	filled := min(c.pairs/max(tokens, 1), float64(tok))
	a, b := filled, float64(min(out, s.N))
	if swap {
		a, b = b, a
	}
	depth := roundUpTo(s.K, fiTileKNVFP4)
	steps := per(float64(depth), fp4Step)
	p.load = fp4Bytes((min(a, fiBlockRows)+b/float64(pair))*fp4Step) * steps
	p.stream = max(steps*max(float64(2*fiBlockRows*cols*fp4Step)/trtform.FP4Flops, motifs.Ratio(fp4Step, trtform.ExpertsNVFP4.Deep)*trtform.ProductClocks), p.load/trtform.SharedBytes)
	p.tail = float64(fiBlockRows*cols) * trtform.TileElement
	p.flops = p.tiles * float64(2*rows*cols*depth)
	return p
}

// FIFP4Tile is the tile FlashInfer's autotuner finds fastest for an NVFP4 product: the least clocks of the busiest SM, which
// are all the tile changes. Both engines time the candidates at start-up (their autotune at warm-up).
func FIFP4Tile(s *motif.Shape, sms int64) (rows, cols int64, swap bool, err error) {
	c, err := fiRouting(s)
	if err != nil {
		return 0, 0, false, err
	}
	least := math.Inf(1)
	for _, t := range fiFP4Tiles {
		for _, sw := range [...]bool{false, true} {
			p := fiFP4At(&c, s, t[0], t[1], sw, sms)
			if x := p.deep*max(p.stream, p.tail) + p.tail; x < least {
				least, rows, cols, swap = x, t[0], t[1], sw
			}
		}
	}
	return rows, cols, swap, nil
}

// FIGroupedNVFP4 (KernelFIGroupedNVFP4). Shape: M tokens, N output features, K input features, Batch top_k, Groups experts, In
// nvfp4, FlagDown for w2; FlagGraph.
func FIGroupedNVFP4(inst facts.Instance, s motif.Shape, _ motif.Load, _ facts.KernelFacts, env *motif.Env, dst []motif.Work) ([]motif.Work, error) {
	c, err := fiRouting(&s)
	if err != nil {
		return dst, err
	}
	rows, cols := int64(inst.Tile[0]), int64(inst.Tile[1])
	if s.In != plan.DtypeNVFP4 || rows != fiBlockRows && rows != 2*fiBlockRows || cols <= 0 || s.N <= 0 || s.K <= 0 || env.SMs < 2 {
		return dst, fmt.Errorf("flashinfer cutlass moe nvfp4 gemm: instance %+v, shape %+v", inst, s)
	}
	g := motifs.Graph(&s)
	if s.Flags&FlagDown == 0 {
		// the problem's shape, strides and pointers, and the pointers and strides of both operands' scales (FCM:1487-1498)
		const scales = 32
		hbm := float64(c.l * (fiStrideBytes + scales) * 2)
		dst = append(dst, smallF(f64(motifs.Cdiv(c.l, fiStrideGroup)), fiStrideGroup, f64(c.l*2), hbm, hbm, 1, g))
	}
	p := fiFP4At(&c, &s, rows, cols, inst.Algo == AlgoSwapAB, int64(env.SMs))
	w := motif.NewWork()
	w.Grid, w.Units, w.Graph, w.Linked = p.wide, p.wide, g, g != 0
	w.Dep = motifs.Ratio(2, 1) // the group's extents and pointers, then its first tile
	w.Tiles, w.Clocks, w.Load, w.Tail, w.TailTrips = p.deep, p.stream, p.load, p.tail, 1
	n, k := f64(s.N), f64(s.K)
	w.HBM = c.nAct*fp4Bytes(n*k) + c.pairs*(fp4Bytes(k)+f64(s.N*bf16)) // L2's traffic is each block's Load
	w.Products = p.flops * trtform.ProductFlops / trtform.FP4Flops
	return append(dst, w), nil
}

func init() { motifs.Register(KernelFIGroupedNVFP4, FIGroupedNVFP4) }
