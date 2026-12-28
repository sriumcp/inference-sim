// Original to blis. EXPERIMENTAL (DESIGN_R4 §2, Layer 3). Ports breadth/lower_moe.py lower_oai (vLLM
// >= 0.24 branch) and gemm (non-persistent) at 88021c79a. Kernel sources: vLLM@3b3ffc97
// vllm/model_executor/layers/fused_moe/experts/gpt_oss_triton_kernels_moe.py:665-675,762-856
// (triton_kernels routing, two matmul_ogs, the top-k reduction) running triton_kernels v3.5.1
// (cmake/external_projects/triton_kernels.cmake:16-19@3b3ffc97 for CUDA): routing.py:81-85
// (RoutingData.n_blocks), matmul_ogs.py:356,364-371 (no TMA for 4-bit weights on sm_90: not persistent).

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

// Launch configuration of the triton_kernels routing kernels (round 3's lowering: threads per CTA,
// tokens per CTA of the top-k kernel, pairs per CTA of the bitmatrix kernels).
const (
	tkTopkThreads = 128
	tkTopkRows    = 32
	tkMetaThreads = 1024
	tkMetaRows    = 1024
	tkPackRows    = 512 // pack_bitmatrix BLOCK_SIZE_M
	tkBitsPerWord = 32
	tkTopkOps     = 3 // CUDA-core operations per logit besides the k comparisons
)

// TKRouting is triton_kernels' routing (KernelTKRouting). v3.5.1 launches five kernels: topk over the router logits, the
// bitmatrix's column sums cleared and summed, and the two that sort the tokens and lay out the ragged batch (routing.py
// SortTokens, which also reorders the gate scales). FlagKernels36's launches eight: the sort and the ragged batch take two
// each (tensor_details/bitmatrix.py, ragged_tensor.py) and vLLM gathers the scales itself. FlagRebuild's releases also make
// the bitmatrix and its sort again. Shape: M tokens, Groups experts, Batch top_k; FlagGraph.
func TKRouting(_ facts.Instance, s motif.Shape, _ motif.Load, _ facts.KernelFacts, _ *motif.Env, dst []motif.Work) ([]motif.Work, error) {
	t, e, k := max(s.M, 1), s.Groups, s.Batch
	if e <= 0 || k <= 0 {
		return dst, fmt.Errorf("moe routing: experts %d, top_k %d", e, k)
	}
	g := motifs.Graph(&s)
	tk := t * k
	dst = append(dst, small(motifs.Cdiv(t, tkTopkRows), tkTopkThreads, t*e*(tkTopkOps+k), 0, t*e*bf16+tk*rowBytesTopk, 1, g))
	meta := small(motifs.Cdiv(tk, tkMetaRows), tkMetaThreads, tk*rowBytesTopk, 0, tk*rowBytesMeta+e*expertRowMeta, 2, g)
	if !TritonMeasured { // round 3's: one launch clears and sums the columns, and the scales are gathered apart
		return append(dst, meta, meta, meta, ew(tk, tk*idx64, tk*idx, 0, 0, g)), nil
	}
	dst = append(dst, meta, meta, meta, meta)
	if s.Flags&FlagRebuild != 0 { // two casts, the cleared bitmatrix, pack_bitmatrix, the mask of absent ids and its use, then SparseMatrix
		bits := t * motifs.Cdiv(e, tkBitsPerWord) * idx
		dst = append(dst, ew(tk, tk*idx, tk*idx64, 0, 0, g), ew(tk, tk*idx64, tk*idx/2, 0, 0, g), ew(t, 0, bits, 0, 0, g),
			small(motifs.Cdiv(t, tkPackRows), tkTopkThreads, tk*motifs.Cdiv(e, tkBitsPerWord), 0, tk*idx/2+bits, 1, g),
			ew(tk, tk*idx/2, tk, 1, 0, g), ew(tk, tk*(bf16+1), tk*bf16, 1, 0, g), meta, meta, meta, meta)
	}
	if s.Flags&FlagKernels36 != 0 {
		dst = append(dst, meta, meta, ew(tk, tk*idx64, tk*idx, 0, 0, g))
	}
	return dst, nil
}

// TKReduce is the reduction of each token's k expert rows (KernelTKReduce). Shape: M tokens, N
// hidden, Batch top_k; FlagGraph.
func TKReduce(_ facts.Instance, s motif.Shape, _ motif.Load, _ facts.KernelFacts, _ *motif.Env, dst []motif.Work) ([]motif.Work, error) {
	t, h, k := max(s.M, 1), s.N, s.Batch
	return append(dst, ew(t*h, t*k*h*bf16, t*h*bf16, k, 0, motifs.Graph(&s))), nil
}

const mxBlock, nvBlock, mxScaleBits, bitsPerByte = 32, 16, 8, 8

// microscaledBytes is the bytes an element of an MX format takes, num/den: its payload d and an 8-bit scale per 32 elements.
func microscaledBytes(d plan.Dtype) (num, den int64) {
	return int64(d.Bits())*mxBlock + mxScaleBits, bitsPerByte * mxBlock
}

// weightBytes is a weight format's bytes per element as num/den: the payload bits and the block
// scale per block (MXFP4: 4-bit E2M1 and one 8-bit E8M0 scale per 32, 0.5 + 1/32 bytes).
func weightBytes(d plan.Dtype) (num, den int64, err error) {
	switch d {
	case plan.DtypeMXFP4:
		num, den = microscaledBytes(d)
		return num, den, nil
	case plan.DtypeNVFP4: // an e4m3 scale per 16 elements
		return int64(d.Bits())*nvBlock + mxScaleBits, bitsPerByte * nvBlock, nil
	case plan.DtypeINT4: // a bf16 scale per 32 elements
		return int64(d.Bits())*mxBlock + int64(plan.DtypeBF16.Bits()), bitsPerByte * mxBlock, nil
	}
	return 0, 0, fmt.Errorf("moe: weight type %q has no lowering (MXFP4, NVFP4 and int4 only)", d)
}

// grouped is one grouped GEMM over the active experts (lower_moe.py gemm): tiles row tiles of bm
// rows (expected over the routing) by ⌈N/bn⌉ column tiles over the full K. rows is the token rows a
// tile's tensor work runs (bm, or fewer where the kernel issues a narrower MMA).
type grouped struct {
	tiles, active float64
	bm, rows, bn  int64
	n, k          int64
	aRows, pairs  int64
	wNum, wDen    int64
	ccNum, ccDen  int64 // CUDA-core dequantisation operations per weight element per tile
	aNum, aDen    int64 // bytes per A element with its scales, aNum/aDen (0: bf16)
	nTiles        int64
	flops, deq    float64
	hbm, l2       float64
	work          float64
}

func (g *grouped) eval() {
	g.nTiles = motifs.Cdiv(g.n, g.bn)
	g.work = max(g.tiles*float64(g.nTiles), 1)
	g.flops = g.tiles * float64(g.rows*g.nTiles*g.bn*g.k*2)
	g.deq = g.tiles * float64(g.nTiles*g.bn*g.k*g.ccNum) / float64(g.ccDen)
	out := float64(g.pairs * g.n * bf16)
	an, ad := g.aNum, g.aDen
	if ad == 0 {
		an, ad = bf16, 1
	}
	g.hbm = g.active*float64(g.n*g.k*g.wNum)/float64(g.wDen) + float64(g.aRows*g.k*an)/float64(ad) + out
	g.l2 = g.tiles*float64(g.nTiles)*(float64(g.bm*g.k*an)/float64(ad)+float64(g.bn*g.k*g.wNum)/float64(g.wDen)) + out
}

// rowsRead is the A rows a grouped GEMM reads from HBM: the tokens once (w13 gathers them) or every
// token-expert row (w2 reads the intermediate).
func rowsRead(s *motif.Shape, r Routing) int64 {
	if s.Flags&FlagDown != 0 {
		return r.Pairs()
	}
	return min(r.T, r.Pairs())
}

// TritonMeasured prices matmul_ogs by its compiled loop's clocks (trtform.OGSBlocks). Off, it is round 3's operation count with a
// guessed dequantisation, about twice too fast against the public rows; only the checks against round 3's frozen prices
// turn it off.
var TritonMeasured = true

// matmulOGSRound3 is round 3's matmul_ogs: 2 CUDA-core operations per weight element per tile (guessed), and every block of
// RoutingData.n_blocks (routing.py:81-85) launched: rows <= experts gives one block per row, else every expert's partial
// block plus full blocks.
func matmulOGSRound3(inst facts.Instance, s *motif.Shape, r Routing, g grouped, regs int64) motif.Work {
	bm, bn, bk := int64(inst.Tile[0]), int64(inst.Tile[1]), int64(inst.Tile[2])
	g.ccNum = 2
	g.eval()
	nblk := r.Pairs()
	if nblk > r.E {
		nblk = motifs.Cdiv(nblk-r.E+1, bm) + r.E - 1
	}
	units := max(float64(nblk*g.nTiles), g.work)
	// triton_kernels compute_num_stages: the weight's payload bits only (opt_flags_nvidia.py, v3.5.1).
	stage := bm*bk*bf16 + bk*bn*int64(s.In.Bits())/8
	w := motif.NewWork()
	w.Grid, w.Units = units, units
	w.Occ = float64(occ(int64(inst.Warps)*32, int64(inst.Stages)*stage, regs))
	w.TCBF16 = g.flops / units
	w.CC = g.deq / units
	w.HBM, w.L2 = g.hbm, max(g.l2, g.hbm)
	w.Dep = 2
	w.Graph = motifs.Graph(s)
	// Triton lowers tl.dot to wgmma only for block_m % 64 == 0 with a multiple of 4 warps
	// and block_k >= 256/16 for 16-bit operands (round 3 lowering/triton_mma.py); else mma.sync.
	if bm%64 != 0 || inst.Warps%4 != 0 || bn%16 != 0 || bk*bf16*8 < 256 {
		w.MMAV2 = 1
	}
	return w
}

// MatmulOGS is triton_kernels' matmul_ogs (KernelMatmulOGS), not persistent on sm_90 for 4-bit
// weights: one CTA per (row block, column tile) of RoutingData.n_blocks, idle blocks exiting
// early. Shape: M tokens, N output features, K input features, Batch top_k, Groups experts, In the
// weight type; FlagDown for w2; FlagGraph. Instance: Tile (block_m, block_n, block_k), Stages, Warps.
// Its clocks per block are the compiled loop's (trtform.OGSBlocks): the weights' expansion on the CUDA cores dominates, in
// v3.6.0 as in v3.5.1.
func MatmulOGS(inst facts.Instance, s motif.Shape, _ motif.Load, k facts.KernelFacts, env *motif.Env, dst []motif.Work) ([]motif.Work, error) {
	bm, bn, bk := int64(inst.Tile[0]), int64(inst.Tile[1]), int64(inst.Tile[2])
	if bm <= 0 || bn <= 0 || bk <= 0 || inst.Stages == 0 || inst.Warps == 0 {
		return dst, fmt.Errorf("matmul_ogs: instance %+v states no tile, stages or warps", inst)
	}
	if s.Groups <= 0 || s.Batch <= 0 || s.N <= 0 || s.K <= 0 {
		return dst, fmt.Errorf("matmul_ogs: shape %+v", s)
	}
	num, den, err := weightBytes(s.In)
	if err != nil {
		return dst, err
	}
	r := Routing{T: max(s.M, 1), E: s.Groups, K: s.Batch, Spread: s.Spread, Growth: s.SpreadGrowth, Fresh: s.Fresh, Balanced: BalancedRouting}
	g := grouped{tiles: r.Tiles(bm), active: r.Active(), bm: bm, rows: bm, bn: bn, n: s.N, k: s.K,
		aRows: rowsRead(&s, r), pairs: r.Pairs(), wNum: num, wDen: den, ccNum: 0, ccDen: 1}
	if !TritonMeasured {
		return append(dst, matmulOGSRound3(inst, &s, r, g, int64(k.Regs))), nil
	}
	g.eval()
	// RoutingData.n_blocks (routing.py:81-85) also launches a block for every idle expert; those exit early and hold an
	// SM for no time worth pricing. 8 warps of bf16 rows and expanded weights fill the register file: one CTA per SM.
	units, sms := g.work, float64(env.SMs)
	w := motif.NewWork()
	w.Grid, w.Units, w.Occ = units, units, 1
	pass, ok := trtform.OGSBlocks[bm]
	if !ok || bk != trtform.OGSDepth || bn > trtform.OGSCols {
		return dst, fmt.Errorf("matmul_ogs: no compiled loop counted at a tile of %d by %d by %d", bm, bn, bk)
	}
	steps := float64(motifs.Cdiv(s.K, bk))
	w.Clocks, w.Once = steps*pass.Step(), pass.Up
	if s.Flags&FlagDown != 0 {
		w.Once = pass.Down
	}
	// The expected block count is an average, so the last wave is charged by its fill.
	w.Skew = max(units/sms, 1) / math.Ceil(max(units/sms, 1))
	w.HBM, w.L2 = g.hbm, max(g.l2, g.hbm)
	// A block's first depth step waits for its own operands: only the later ones are fetched behind the products.
	w.MemSerial, w.HitsQueue, w.OwnStart = 1/steps, true, true
	w.Graph = motifs.Graph(&s)
	return append(dst, w), nil
}
