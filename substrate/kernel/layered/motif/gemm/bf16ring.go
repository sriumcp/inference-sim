package gemm

import (
	"fmt"

	"github.com/inference-sim/inference-sim/substrate/kernel/layered/facts"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/motifs"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/trtform"
)

// KernelBF16Ring is FlashInfer's bf16 product for up to 32 token rows (dense_bf16_gemm_warp_splitk.py, flashinfer 0.7): a block
// computes Tile[0] outputs by Tile[1] tokens. Its loader warps copy the operands into a ring of Split shared-memory stages, each
// Tile[2] elements of the depth, and its four compute warps each take a quarter of a stage on mma.sync and add their sums at
// the end.
const KernelBF16Ring facts.KernelID = 242

const (
	ringWarps  = 4 // compute warps
	ringGroup  = 32
	ringPadded = 34 // values a group of 32 partial sums takes in shared memory
	// RingSmem is the shared memory of a block on compute capability 10, and RingReserved what the driver keeps of each block's.
	RingSmem     int64 = 232448
	RingReserved int64 = 1024
)

// RingBytes is the shared memory a block takes (_smem_bytes).
func RingBytes(outs, tokens, depth, stages int64) int64 {
	up := func(v, a int64) int64 { return (v + a - 1) / a * a }
	at := up(outs*depth*bf16Bytes*stages, 1024)
	at = up(at+tokens*depth*bf16Bytes*stages, 16)
	at = up(at+ringWarps*(outs*tokens/ringGroup)*ringPadded*4, 8)
	return up(at+stages*8, 8) + stages*8
}

// BF16Ring (KernelBF16Ring). Shape: M tokens, N, K, bf16 throughout; FlagGraph.
func BF16Ring(inst facts.Instance, s motif.Shape, _ motif.Load, _ facts.KernelFacts, _ *motif.Env, dst []motif.Work) ([]motif.Work, error) {
	m, n, k, outs, tokens, err := bf16Few(inst, &s)
	if err != nil {
		return dst, err
	}
	depth, stages := int64(inst.Tile[2]), int64(inst.Split)
	if depth <= 0 || stages <= 0 {
		return dst, fmt.Errorf("layer 3 (cost): ring of %d stages of %d elements", stages, depth)
	}
	w := motif.NewWork()
	w.Grid = float64(motifs.Cdiv(n, outs) * motifs.Cdiv(m, tokens))
	w.Units, w.Graph = w.Grid, motifs.Graph(&s)
	w.Occ = float64(max((RingSmem+RingReserved)/(RingBytes(outs, tokens, depth, stages)+RingReserved), 1))
	w.TCSync = float64(2*outs*tokens*k) / trtform.MMASyncBlackwell
	w.HBM = float64((m*k + n*k + m*n) * bf16Bytes)
	w.L2 = w.Grid*float64((outs+tokens)*k*bf16Bytes) + float64(m*n*bf16Bytes)
	w.InFlight = float64(stages * (outs + tokens) * depth * bf16Bytes)
	w.Dep, w.UChain = 1, motifs.ReduceRounds
	return append(dst, w), nil
}

func init() { motifs.Register(KernelBF16Ring, BF16Ring) }
