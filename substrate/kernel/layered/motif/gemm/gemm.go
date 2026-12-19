// Original to blis. EXPERIMENTAL (substrate/registry/experiments/invariance/DESIGN_R4.md §2, Layer 3).
// Ports breadth/lower_gemm.py gemm() on its generic (cuBLAS) path, gemm_dtype bfloat16 and
// kernel_source torch.nn.functional.linear, collection vllm/0.31.0 (the GEMM_COLL of
// step/recipes/vllm-0.35.0.py), with gemm_hw.py phi's candidate geometry and gemm.py copies(), at
// round 3 (88021c79a). The candidates are lowering/cublas_bf16.md's alternatives.

// Package gemm is Layer 3 for the dense GEMMs: the launches one candidate configuration of a
// closed-library GEMM issues for a problem.
package gemm

import (
	"fmt"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/facts"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/motifs"
)

// KernelCublas is a cuBLAS(Lt) bf16 GEMM configuration of the generic candidate space (range
// 10-19, motifs). Its Instance: Tile {BM, BN, BK}, Stages, Split (split-K factor; 0 or 1: none),
// Algo 1 for a persistent schedule (the launch is the same either way); Config is the candidate's
// index in the dispatch rule's list (round 3's alt).
const KernelCublas facts.KernelID = 10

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
	// weightCopies is the weight copies the vLLM GEMM collector's timed replay cycles through, all
	// sharing one input (gemm.py copies, vllm collections; bf16): the L2-residency working set.
	weightCopies = 6
	// residentBytes is the L2 size the residency term compares that working set to
	// (lower_gemm.py L2_BYTES = 50e6, lowering/hopper_facts.md).
	residentBytes int64 = 50_000_000
)

// Valid is whether instance inst can run a problem of depth k: no split, or each split's depth
// at least two k-blocks (gemm_hw.py phi).
func Valid(inst facts.Instance, k int64) bool {
	sp := int64(max(inst.Split, 1))
	return sp == 1 || motifs.Cdiv(k, sp) >= 2*int64(inst.Tile[2])
}

// Cublas is KernelCublas's launches for Shape {M, N, K, In bf16, Out bf16, Flags FlagGraph}: the
// main loop, and with a split the splitkreduce kernel. M below 1 runs as 1.
func Cublas(inst facts.Instance, s motif.Shape, _ motif.Load, _ facts.KernelFacts, _ *motif.Env, dst []motif.Work) ([]motif.Work, error) {
	if s.In != plan.DtypeBF16 || s.Out != plan.DtypeBF16 {
		return dst, fmt.Errorf("layer 3 (cost): cuBLAS GEMM motif prices bf16 only, not %q -> %q", s.In, s.Out)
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
	u := (m*k+k*n)*bf16Bytes + out
	if sp > 1 {
		u += 2 * sp * m * n * partialBytes
	}
	wset := weightCopies*k*n*bf16Bytes + m*k*bf16Bytes + out
	l2 := max(units*(bm+bn/mcB)*bk*nk*bf16Bytes+out, u)

	w := motif.NewWork()
	w.Grid, w.Units = float64(units), float64(units)
	w.TCBF16 = float64(2 * bm * bn * bk * nk)
	w.HBM = float64(u) * missed(wset, residentBytes)
	w.L2 = float64(l2)
	w.Graph = motifs.Graph(&s)
	dst = append(dst, w)
	if sp > 1 {
		g := motifs.Cdiv(m*n, reduceElems)
		r := motif.NewWork()
		r.Grid, r.Units, r.Occ = float64(g), float64(g), reduceOcc
		r.HBM = float64(m * n * (partialBytes*sp + bf16Bytes))
		r.L2 = r.HBM
		r.CC = ratio(m*n*sp, g)
		r.Graph = motifs.Graph(&s)
		dst = append(dst, r)
	}
	return dst, nil
}

// missed is the share of the bytes that miss L2: 1 - 1/(1 + (wset/l2)^8), a smooth step at the L2
// size (lower_gemm.py), in round 3's order of operations.
func missed(wset, l2 int64) float64 {
	x := ratio(wset, l2)
	x2 := x * x
	x4 := x2 * x2
	return 1 - 1/(1+x4*x4)
}

func ratio(a, b int64) float64 { return float64(a) / float64(b) }

func init() { motifs.Register(KernelCublas, Cublas) }
