// Original to blis. EXPERIMENTAL (substrate/registry/experiments/invariance/DESIGN_R4.md §2, Layer 3).

package gemm

import (
	"fmt"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/facts"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/motifs"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/trtform"
)

// KernelFP4Linear is an NVFP4 linear with its activation quantization on compute capability 10 (FlashInfer's CuTe DSL
// blockscaled GEMM; vLLM FlashInferCuteDslNvFp4LinearKernel, SGLang's ModelOpt FP4 linear). FlashInfer's CUTLASS build of it,
// which older releases ran, is the same pipeline with its tile picked by the same timing at start-up; its product is an ordinary
// launch, where the CuTe DSL one is a dependent launch behind the quantization (AlgoLinked).
// An untuned build takes 1.3 to 2 times as long; no engine here runs one.
const KernelFP4Linear facts.KernelID = 117

// AlgoSwapped is the Instance.Algo of that linear with its operands exchanged.
const AlgoSwapped uint8 = 2

// AlgoSplit2 and AlgoSplit4 are the Instance.Algo of the MXFP8 product split over the depth: that many blocks of a cluster compute
// a tile, each over its part of the depth, and send their sums to the one that writes it (flashinfer 0.6.15
// gemm/kernels/dense_blockscaled_gemm_sm100_splitk.py).
const (
	AlgoSplit2 uint8 = 16
	AlgoSplit4 uint8 = 32
)

// TileClocks is the clocks an SM spends on the MXFP8 product of pm rows and pn columns over the depth k, in tiles of rows x cols
// whose depth slices blocks share: what the autotuner's timings of one shape differ by.
func TileClocks(pm, pn, k, rows, cols, slices, sms int64) float64 {
	t := mxfp8Tiled(pm, pn, cols)
	t.tiles, t.slices = motifs.Cdiv(pm, rows)*motifs.Cdiv(rows, smRows)*motifs.Cdiv(pn, cols), slices
	c := t.clocks(k, sms)
	return c.body + c.tail
}

func mxfp8Tiled(pm, pn, cols int64) tiled {
	return tiled{rows: smRows, cols: cols, flops: trtform.FP8Flops, num: mx8Num, den: mx8Den, in: [2]int64{pm, pn}}
}

// The rows an SM holds of a tile, and the activation quantization's block: its numbers and how many an SM holds.
const (
	smRows        = 128
	streamed      = 2048
	streamedPerSM = 8
)

// The bits of an NVFP4 element: 4 and its share of an 8-bit scale per 16 elements, as a ratio over a byte.
const (
	fp4Num = 9
	fp4Den = 16
	// An MXFP8 element: 8 bits and its share of an 8-bit scale per 32 elements.
	mx8Num = 33
	mx8Den = 32
)

// The flags of an NVFP4 linear beside another. FlagQuantizedInput: its input is quantized already, so no launch does it.
// FlagFusedActivation: the product multiplies its gates and quantizes the result as it writes it, half as many columns.
const (
	FlagQuantizedInput  uint32 = 1 << 9
	FlagFusedActivation uint32 = 1 << 10
)

// FP4Linear (KernelFP4Linear). Shape: M tokens, N, K, In nvfp4 (or fp8, for MXFP8), Out bf16; FlagGraph and the two above. Instance:
// Tile {rows and columns of a work tile, blocks of a cluster along the columns}, Algo.
func FP4Linear(inst facts.Instance, s motif.Shape, _ motif.Load, _ facts.KernelFacts, env *motif.Env, dst []motif.Work) ([]motif.Work, error) {
	m, n, k := max(s.M, 1), s.N, s.K
	if s.In != plan.DtypeNVFP4 && s.In != plan.DtypeFP8 || n <= 0 || k <= 0 || env == nil || env.SMs <= 0 {
		return dst, fmt.Errorf("layer 3 (cost): nvfp4 or mxfp8 linear N %d, K %d, input %q", n, k, s.In)
	}
	rows, cols, share := int64(inst.Tile[0]), int64(inst.Tile[1]), int64(max(inst.Tile[2], 1))
	if rows <= 0 || cols <= 0 {
		return dst, fmt.Errorf("layer 3 (cost): nvfp4 linear tile %v", inst.Tile)
	}
	pm, pn := m, n
	if inst.Algo&AlgoSwapped != 0 {
		pm, pn = n, m
	}
	t := tiled{rows: smRows, cols: cols, flops: trtform.FP4Flops, num: fp4Num, den: fp4Den, in: [2]int64{pm, pn}}
	if s.In == plan.DtypeFP8 {
		t = mxfp8Tiled(pm, pn, cols)
	}
	switch {
	case inst.Algo&AlgoSplit2 != 0:
		t.slices = 2
	case inst.Algo&AlgoSplit4 != 0:
		t.slices = 4
	}
	// A block of 256 rows is a pair on two SMs; the grid is whole clusters.
	t.tiles = motifs.Cdiv(pm, rows) * motifs.Cdiv(rows, smRows) * motifs.Cdiv(motifs.Cdiv(pn, cols), share) * share
	quant := motif.NewWork()
	quant.Grid = float64(motifs.Cdiv(m*k, streamed))
	quant.Units, quant.Occ, quant.Graph = quant.Grid, streamedPerSM, motifs.Graph(&s)
	quant.HBM = float64(m*k*outBytes) + float64(m*k*t.num)/float64(t.den)
	quant.Dep = 2 // a block reads its numbers, then writes them
	product := t.work(m, n, k, env, &s)
	product.Linked = inst.Algo&AlgoLinked != 0
	if s.Flags&FlagFusedActivation != 0 {
		product.HBM -= float64(m*n*outBytes) - float64(m*n*t.num)/float64(2*t.den)
	}
	if s.Flags&FlagQuantizedInput != 0 {
		return append(dst, product), nil
	}
	return append(dst, quant, product), nil
}

func init() { motifs.Register(KernelFP4Linear, FP4Linear) }
