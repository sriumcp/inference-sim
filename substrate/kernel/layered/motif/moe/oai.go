// Original to blis. EXPERIMENTAL (DESIGN_R4 §2, Layer 3). Ports breadth/lower_moe.py lower_oai (vLLM
// >= 0.24 branch) and gemm (non-persistent) at 88021c79a. Kernel sources: vLLM@3b3ffc97
// vllm/model_executor/layers/fused_moe/experts/gpt_oss_triton_kernels_moe.py:665-675,762-856
// (triton_kernels routing, two matmul_ogs, the top-k reduction) running triton_kernels v3.5.1
// (cmake/external_projects/triton_kernels.cmake:16-19@3b3ffc97 for CUDA): routing.py:81-85
// (RoutingData.n_blocks), matmul_ogs.py:356,364-371 (no TMA for 4-bit weights on sm_90: not persistent).

package moe

import (
	"fmt"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/facts"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/motifs"
)

// Launch configuration of the triton_kernels routing kernels (round 3's lowering: threads per CTA,
// tokens per CTA of the top-k kernel, pairs per CTA of the bitmatrix kernels).
const (
	tkTopkThreads = 128
	tkTopkRows    = 32
	tkMetaThreads = 1024
	tkMetaRows    = 1024
	tkTopkOps     = 3 // CUDA-core operations per logit besides the k comparisons
)

// TKRouting is triton_kernels' routing (KernelTKRouting): topk over the router logits, the bitmatrix
// column sums and sort, the ragged metadata, and the gate-scale gather. Shape: M tokens, Groups
// experts, Batch top_k; FlagGraph. Five launches.
func TKRouting(_ facts.Instance, s motif.Shape, _ motif.Load, _ facts.KernelFacts, _ *motif.Env, dst []motif.Work) ([]motif.Work, error) {
	t, e, k := max(s.M, 1), s.Groups, s.Batch
	if e <= 0 || k <= 0 {
		return dst, fmt.Errorf("moe routing: experts %d, top_k %d", e, k)
	}
	g := motifs.Graph(&s)
	tk := t * k
	dst = append(dst, small(motifs.Cdiv(t, tkTopkRows), tkTopkThreads, t*e*(tkTopkOps+k), 0, t*e*bf16+tk*rowBytesTopk, 1, g))
	meta := small(motifs.Cdiv(tk, tkMetaRows), tkMetaThreads, tk*rowBytesTopk, 0, tk*rowBytesMeta+e*expertRowMeta, 2, g)
	dst = append(dst, meta, meta, meta)
	return append(dst, ew(tk, tk*idx64, tk*idx, 0, 0, g)), nil
}

// TKReduce is the reduction of each token's k expert rows (KernelTKReduce). Shape: M tokens, N
// hidden, Batch top_k; FlagGraph.
func TKReduce(_ facts.Instance, s motif.Shape, _ motif.Load, _ facts.KernelFacts, _ *motif.Env, dst []motif.Work) ([]motif.Work, error) {
	t, h, k := max(s.M, 1), s.N, s.Batch
	return append(dst, ew(t*h, t*k*h*bf16, t*h*bf16, k, 0, motifs.Graph(&s))), nil
}

// weightBytes is a weight format's bytes per element as num/den: the payload bits and the block
// scale per block (MXFP4: 4-bit E2M1 and one 8-bit E8M0 scale per 32, 0.5 + 1/32 bytes).
func weightBytes(d plan.Dtype) (num, den int64, err error) {
	const mxBlock, mxScaleBits, bitsPerByte = 32, 8, 8
	switch d {
	case plan.DtypeMXFP4:
		return int64(d.Bits())*mxBlock + mxScaleBits, bitsPerByte * mxBlock, nil
	}
	return 0, 0, fmt.Errorf("moe: weight type %q has no lowering (MXFP4 only)", d)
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

// MatmulOGS is triton_kernels' matmul_ogs (KernelMatmulOGS), not persistent on sm_90 for 4-bit
// weights: one CTA per (row block, column tile) of RoutingData.n_blocks, idle blocks exiting
// early. Shape: M tokens, N output features, K input features, Batch top_k, Groups experts, In the
// weight type; FlagDown for w2; FlagGraph. Instance: Tile (block_m, block_n, block_k), Stages, Warps.
// MXFP4 weights are decoded in registers and multiplied transposed (tl.dot(w, x, acc.trans()),
// triton_kernels v3.5.1 matmul_ogs_details/_matmul_ogs.py:334-342), so Triton's wgmma rule reads BLOCK_N as
// the dot's M; the decode is the compiled k-loop's issued instructions, overlapped with the asynchronous
// tensor work (PREREG4 amendment T).
func MatmulOGS(inst facts.Instance, s motif.Shape, _ motif.Load, f facts.KernelFacts, _ *motif.Env, dst []motif.Work) ([]motif.Work, error) {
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
	r := Routing{T: max(s.M, 1), E: s.Groups, K: s.Batch}
	g := grouped{tiles: r.Tiles(bm), active: r.Active(), bm: bm, rows: bm, bn: bn, n: s.N, k: s.K,
		aRows: rowsRead(&s, r), pairs: r.Pairs(), wNum: num, wDen: den, ccNum: 2, ccDen: 1}
	g.eval()
	// RoutingData.n_blocks (routing.py:81-85): rows <= experts -> one block per row, else every
	// expert's partial block plus full blocks.
	mg := r.Pairs()
	nblk := mg
	if mg > r.E {
		nblk = motifs.Cdiv(mg-r.E+1, bm) + r.E - 1
	}
	units := max(float64(nblk*g.nTiles), g.work)
	threads := int64(inst.Warps) * 32
	// triton_kernels compute_num_stages: the weight's payload bits only (opt_flags_nvidia.py, v3.5.1).
	stage := bm*bk*bf16 + bk*bn*int64(s.In.Bits())/8
	w := motif.NewWork()
	w.Grid, w.Units = units, units
	w.Occ = float64(occ(threads, int64(inst.Stages)*stage, int64(f.Regs)))
	w.TCBF16 = g.flops / units
	w.CC = g.deq / units
	w.HBM, w.L2 = g.hbm, max(g.l2, g.hbm)
	w.Dep = 2
	w.Graph = motifs.Graph(&s)
	// Triton lowers tl.dot to wgmma only for block_m % 64 == 0 with a multiple of 4 warps
	// and block_k >= 256/16 for 16-bit operands (round 3 lowering/triton_mma.py); else mma.sync.
	dotM, dotN := bm, bn
	if s.In == plan.DtypeMXFP4 {
		dotM, dotN = bn, bm
		issue, weights, err := facts.OGSIssuePerWeight(bm)
		if err != nil {
			return dst, err
		}
		w.CC = g.deq * float64(g.ccDen*issue*marlinIssueOps) / float64(g.ccNum*weights) / units
		w.ILP = 2
	}
	if dotM%64 != 0 || inst.Warps%4 != 0 || dotN%16 != 0 || bk*bf16*8 < 256 {
		w.MMAV2 = 1
	}
	return append(dst, w), nil
}
