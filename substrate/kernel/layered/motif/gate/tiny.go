package gate

import (
	"fmt"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/facts"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/motifs"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/trtform"
)

// SGLang's bf16 product for a handful of token rows (kernels/ops/gemm/tiny_gemm.py and jit/csrc/gemm/tiny_gemm@c4af57ff), which
// writes the gate's scores in fp32. It has two forms: one on the CUDA cores and one on mma.sync.
const (
	// KernelTinyCores: a block reads Tile[0] experts' weights whole, a sixteenth of K a thread, and up to Tile[1] token rows.
	KernelTinyCores facts.KernelID = 240
	// KernelTinyTensor: Tile[0] blocks of a cluster and Warps warps of each share K for 16 experts and up to Tile[1] token rows.
	KernelTinyTensor facts.KernelID = 241
)

// FlagTiny marks a gate on that product, and FlagTinyTensor one whose release has both forms.
const (
	FlagTiny uint32 = 1 << (9 + iota)
	FlagTinyTensor
)

const (
	tinyLane = 16 // elements of K a thread holds (simt.cuh SIMTTrait)
	// tinyWarpSum is the operations of a thread in a sum over its warp: a shuffle and an add in each of five rounds.
	tinyWarpSum = 10

	// TinyTileN and TinyTileM are the experts and the token rows of the tensor form's work tile (mma.cuh MMATrait).
	TinyTileN, TinyTileM = 16, 8
	// TinyReduction is the SM clocks SGLang's choice between the forms charges the tensor form's sum (tiny_gemm.py
	// _MMA_FIXED_CYCLES). It decides which form runs and prices nothing.
	TinyReduction = 300
	// tinySum is the waits of the tensor form's sum over warps, or over blocks: a barrier and a read of the others' parts.
	tinySum = 2
)

func tiny(s *motif.Shape, inst facts.Instance) (m, n, k int64, err error) {
	m, n, k = max(s.M, 1), s.N, s.K
	if s.In != plan.DtypeBF16 || n <= 0 || k <= 0 || inst.Tile[0] == 0 || inst.Tile[1] == 0 {
		err = fmt.Errorf("layer 3 (cost): tiny gemm %+v of shape %+v", inst, *s)
	}
	return
}

// TinyCores (KernelTinyCores). Shape: M token rows, N experts, K hidden, In bf16, Out fp32; FlagGraph.
func TinyCores(inst facts.Instance, s motif.Shape, _ motif.Load, _ facts.KernelFacts, env *motif.Env, dst []motif.Work) ([]motif.Work, error) {
	m, n, k, err := tiny(&s, inst)
	if err != nil {
		return dst, err
	}
	outs, rows := int64(inst.Tile[0]), int64(inst.Tile[1])
	blocks := motifs.Cdiv(m, rows)
	r := motifs.Cdiv(m, blocks)
	w := motif.NewWork()
	w.Grid = float64(motifs.Cdiv(n, outs) * blocks)
	w.Units, w.Occ, w.Graph = w.Grid, 1, motifs.Graph(&s)
	ops := 2*r*outs*k + tinyWarpSum*r*outs*(k/tinyLane)
	if !capability10(env) { // Blackwell multiplies and adds bf16 operands as they are (common.cuh dot_product)
		ops += 2 * (r + outs) * k
	}
	w.CC = float64(ops)
	w.HBM = float64((m*k+n*k)*bf16 + m*n*fp32)
	w.L2 = w.Grid*float64((r+outs)*k*bf16) + float64(m*n*fp32)
	w.Dep, w.UChain = 1, motifs.ReduceRounds // the tokens are read behind the wait for the kernel before
	return append(dst, w), nil
}

// TinyTensor (KernelTinyTensor). Shape: as TinyCores.
func TinyTensor(inst facts.Instance, s motif.Shape, _ motif.Load, _ facts.KernelFacts, env *motif.Env, dst []motif.Work) ([]motif.Work, error) {
	m, n, k, err := tiny(&s, inst)
	if err != nil {
		return dst, err
	}
	cluster, warps := int64(inst.Tile[0]), int64(inst.Warps)
	tiles := motifs.Cdiv(m, TinyTileM)
	blocks := motifs.Cdiv(tiles, int64(inst.Tile[1])/TinyTileM)
	r := TinyTileM * motifs.Cdiv(tiles, blocks)
	w := motif.NewWork()
	w.Grid = float64(motifs.Cdiv(n, TinyTileN) * cluster * blocks)
	w.Units, w.Occ, w.Graph = w.Grid, 1, motifs.Graph(&s)
	if warps <= 8 {
		w.Occ = 2
	}
	sync := trtform.MMASync
	if capability10(env) {
		sync = trtform.MMASyncBlackwell
	}
	w.TCSync = float64(2*r*TinyTileN*k) / float64(cluster) / sync
	w.HBM = float64((m*k+n*k)*bf16 + m*n*fp32)
	w.L2 = w.Grid*float64((r+TinyTileN)*k*bf16)/float64(cluster) + float64(m*n*fp32)
	w.Dep = 1
	if warps > 1 {
		w.UChain += tinySum
	}
	if cluster > 1 {
		w.UChain += tinySum
	}
	return append(dst, w), nil
}

func init() {
	motifs.Register(KernelTinyCores, TinyCores)
	motifs.Register(KernelTinyTensor, TinyTensor)
}
