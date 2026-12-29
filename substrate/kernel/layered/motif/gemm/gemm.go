// Original to blis. EXPERIMENTAL (substrate/registry/experiments/invariance/DESIGN_R4.md §2, Layer 3).
// Ports breadth/lower_gemm.py gemm() on its generic (cuBLAS) path, gemm_dtype bfloat16 and
// kernel_source torch.nn.functional.linear, collection vllm/0.31.0 (the GEMM_COLL of
// step/recipes/vllm-0.35.0.py), with gemm_hw.py phi's candidate geometry, at round 3 (88021c79a),
// in the step context step/compose.py sets: every layer has its own weights, so none is L2-resident
// between launches (compose.py overrides gemm.copies with 1e6 copies, and lower_gemm's residency
// hit 1/(1 + (wset/50e6)^8) is then 0 to the last bit for any K*N >= 4096: HBM is all the bytes).
// The candidates are lowering/cublas_bf16.md's alternatives.

// Package gemm is Layer 3 for the dense GEMMs: the launches one candidate configuration of a
// closed-library GEMM issues for a problem.
package gemm

import (
	"fmt"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/facts"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/exceptions"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/motifs"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/trtform"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/theta"
)

// KernelCublas is a cuBLAS(Lt) bf16 GEMM configuration of the generic candidate space (range
// 10-19, motifs). Its Instance: Tile {BM, BN, BK}, Stages, Split (split-K factor; 0 or 1: none),
// Algo bit 0 for a persistent schedule (the launch is the same either way) and bits 1-3 the log2 of
// the cluster's CTAs along N (ClusterAlgo; 0: no cluster); Config is the candidate's index in the
// dispatch rule's list (round 3's alt; nvjet's small-M configurations sit past it).
const KernelCublas facts.KernelID = 10

// ClusterAlgo is the Algo bits of a cluster of c CTAs along N (c a power of two, 1 to 4): the grid
// rounds the N tiles up to whole clusters, and the padding CTAs hold SMs but carry no work.
func ClusterAlgo(c int64) uint8 {
	b := uint8(0)
	for c > 1 {
		c /= 2
		b++
	}
	return b << 1
}

// AlgoPersistentGrid is the Algo bit of a persistent kernel whose grid is at most the SMs (one
// CTA each): its CTAs loop over the tiles (nvjet when the tiles exceed the SMs).
const AlgoPersistentGrid uint8 = 1 << 4

// AlgoTiled is the Algo bit of a candidate on compute capability 10, which runs as the other dense products there do (tiled).
const AlgoTiled uint8 = 1 << 5

// cluster is the cluster's CTAs along N that Algo states.
func cluster(algo uint8) int64 { return int64(1) << ((algo >> 1) & 7) }

// Integers of the kernel and of the collector protocol round 3 lowered (lowering/cublas_bf16.md,
// gemm.py copies, lower_gemm.py).
const (
	// BK is the k-block of every candidate.
	BK = 64
	// bf16Bytes is a bf16 element's bytes (A, B and the output); partialBytes an fp32 split-K
	// partial's.
	bf16Bytes    = 2
	partialBytes = 4
	// reduceElems is the elements one CTA of cuBLASLt's splitKreduce_kernel reduces, and
	// reduceOcc its resident CTAs per SM.
	reduceElems = 4096
	reduceOcc   = 8
)

// Valid is whether instance inst can run a problem of depth k: no split, or each split's depth
// at least two k-blocks (gemm_hw.py phi).
func Valid(inst facts.Instance, k int64) bool {
	sp := int64(max(inst.Split, 1))
	return sp == 1 || motifs.Cdiv(k, sp) >= 2*int64(inst.Tile[2])
}

// Cublas is KernelCublas's launches for Shape {M, N, K, In bf16, Out bf16, Flags FlagGraph}: the
// main loop, and with a split the splitkreduce kernel. M below 1 runs as 1. An AlgoTiled candidate also takes In fp8, one
// scale a tensor (FlashInfer's bmm_fp8, csrc/bmm_fp8.cu, calls cuBLASLt): the same blocks on one-byte operands.
func Cublas(inst facts.Instance, s motif.Shape, _ motif.Load, _ facts.KernelFacts, env *motif.Env, dst []motif.Work) ([]motif.Work, error) {
	if s.In != plan.DtypeBF16 && (s.In != plan.DtypeFP8 || inst.Algo&AlgoTiled == 0) || s.Out != plan.DtypeBF16 {
		return dst, fmt.Errorf("layer 3 (cost): cuBLAS GEMM motif prices bf16, and fp8 on compute capability 10, not %q -> %q", s.In, s.Out)
	}
	bm, bn, bk := int64(inst.Tile[0]), int64(inst.Tile[1]), int64(inst.Tile[2])
	if bm <= 0 || bn <= 0 || bk != BK {
		return dst, fmt.Errorf("layer 3 (cost): cuBLAS GEMM tile %v", inst.Tile)
	}
	m, n, k := max(s.M, 1), s.N, s.K
	if n <= 0 || k <= 0 {
		return dst, fmt.Errorf("layer 3 (cost): cuBLAS GEMM N %d, K %d", n, k)
	}
	if !Valid(inst, k) {
		return dst, fmt.Errorf("layer 3 (cost): cuBLAS GEMM split %d over K %d leaves under two k-blocks", inst.Split, k)
	}
	sp := int64(max(inst.Split, 1))
	tiles := motifs.Cdiv(m, bm) * motifs.Cdiv(n, bn)
	nk := motifs.Cdiv(motifs.Cdiv(k, sp), bk)
	units := tiles * sp
	// B tiles multicast to a cluster pair on the big tiles (A never: mcA 1).
	mcB := int64(1)
	if bm >= 128 && bn >= 128 {
		mcB = 2
	}
	out := m * n * bf16Bytes
	u := (m*k+k*n)*operandOf(s.In).bytes + out
	if sp > 1 {
		u += 2 * sp * m * n * partialBytes
	}
	l2 := max(units*(bm+bn/mcB)*bk*nk*bf16Bytes+out, u)

	w := motif.NewWork()
	w.Units = float64(units)
	grid := motifs.Cdiv(motifs.Cdiv(n, bn), cluster(inst.Algo)) * cluster(inst.Algo) * motifs.Cdiv(m, bm) * sp
	if inst.Algo&AlgoPersistentGrid != 0 && env != nil && env.SMs > 0 {
		grid = min(grid, int64(env.SMs))
	}
	w.Grid = float64(grid)
	w.TCBF16 = float64(2 * bm * bn * bk * nk)
	w.HBM = float64(u) // cold weights: every byte from HBM
	w.L2 = float64(l2)
	w.Graph = motifs.Graph(&s)
	motifs.Pipelined(&w, int64(inst.Stages), (bm+bn/mcB)*bk*bf16Bytes) // the multicast pair splits B
	if inst.Algo&AlgoTiled != 0 {
		if env == nil || env.SMs <= 0 {
			return dst, fmt.Errorf("layer 3 (cost): cuBLAS GEMM on compute capability 10 needs the chip's SMs")
		}
		t := tiledOf(inst, s.In, m, n)
		w = t.work(m, n, motifs.Cdiv(k, sp), env, &s)
		w.HBM = float64(u)
		w.OwnStart, w.Dep, w.UGdep = true, 0, 0
		if w.Outside = exceptions.HGEMM.Beyond(m, n, k); s.In == plan.DtypeFP8 {
			w.Outside = &exceptions.HGEMM // its step was timed on bf16 products alone
		}
	}
	dst = append(dst, w)
	if sp > 1 {
		g := motifs.Cdiv(m*n, reduceElems)
		r := motif.NewWork()
		r.Grid, r.Units, r.Occ = float64(g), float64(g), reduceOcc
		r.HBM = float64(m * n * (partialBytes*sp + bf16Bytes))
		r.L2 = r.HBM
		r.CC = ratio(m*n*sp, g)
		if motif.SerialPath {
			r.Dep = 1 // the sum waits on the partials' loads
		}
		r.Graph = motifs.Graph(&s)
		dst = append(dst, r)
	}
	return dst, nil
}

// CublasRange is KernelCublas's launches at every M from s.M to hi (dispatch.RangeFunc): each launch's
// fields lie between the two returned. Every field of Cublas grows with M or does not read it, but
// the reduction's elements per CTA, m·n over ⌈m·n/reduceElems⌉ CTAs: never above reduceElems, and
// never below what they are with one CTA more than full ones.
func CublasRange(inst facts.Instance, s motif.Shape, hi int64, env *motif.Env, loDst, hiDst []motif.Work) (los, his []motif.Work, err error) {
	if los, err = Cublas(inst, s, motif.Load{}, facts.KernelFacts{}, env, loDst); err != nil {
		return nil, nil, err
	}
	n := max(s.M, 1) * s.N
	s.M = hi
	if his, err = Cublas(inst, s, motif.Load{}, facts.KernelFacts{}, env, hiDst); err != nil {
		return nil, nil, err
	}
	if len(los) > 1 {
		sp := int64(inst.Split)
		los[1].CC = ratio(n*reduceElems*sp, n+reduceElems)
		his[1].CC = float64(reduceElems * sp)
	}
	return los, his, nil
}

// operand is what a product's tiles take from the type its operands are stored in.
type operand struct {
	flops float64
	bytes int64
}

var bf16Operand, fp8Operand = operand{trtform.ProductFlops, bf16Bytes}, operand{trtform.FP8Flops, fp8Bytes}

// operandOf is the operand of a product Cublas accepts.
func operandOf(in plan.Dtype) *operand {
	if in == plan.DtypeFP8 {
		return &fp8Operand
	}
	return &bf16Operand
}

// tiledOf is an AlgoTiled candidate's product of operands stored as in, at m rows of tokens and n of weights.
func tiledOf(inst facts.Instance, in plan.Dtype, m, n int64) tiled {
	bm, bn, o := int64(inst.Tile[0]), int64(inst.Tile[1]), operandOf(in)
	return tiled{tiles: motifs.Cdiv(m, bm) * motifs.Cdiv(n, bn) * int64(max(inst.Split, 1)), rows: bn, cols: bm, in: [2]int64{n, m},
		flops: o.flops, num: o.bytes, den: 1, static: inst.Algo&1 == 0, paired: true, step: motifs.Ratio(tiledDepth, BK) * exceptions.HGEMM.Clocks}
}

// CublasFloor is a time KernelCublas's launches at every M from s.M on surely take, for little work: an AlgoTiled
// candidate's own clocks. 0 is none known (dispatch.Floor).
func CublasFloor(inst facts.Instance, s *motif.Shape, env *motif.Env) float64 {
	if inst.Algo&AlgoTiled == 0 || env.SMs <= 0 || env.Chip.SMClockMHz <= 0 {
		return 0
	}
	t := tiledOf(inst, s.In, max(s.M, 1), s.N)
	c := t.clocks(motifs.Cdiv(s.K, int64(max(inst.Split, 1))), int64(env.SMs))
	return (c.body + c.tail) / theta.FromMega(env.Chip.SMClockMHz)
}

func ratio(a, b int64) float64 { return float64(a) / float64(b) }

func init() { motifs.Register(KernelCublas, Cublas) }
