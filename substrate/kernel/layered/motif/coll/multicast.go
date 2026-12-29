// Original to blis. EXPERIMENTAL (substrate/registry/experiments/invariance/DESIGN_R4.md §2, Layer 3).
// All-reduces a model's own kernels run over a multicast mapping of the ranks' memory, counted from SGLang's
// kernels/jit/csrc/inkling/{inkling_all_reduce,inkling_ar_fused_decode,inkling_ar_scattered_sconv}.cuh@c4af57ff.

package coll

import (
	"fmt"

	"github.com/inference-sim/inference-sim/substrate/kernel/layered/facts"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/motifs"
)

// KernelMulticastAR is one launch that sums the ranks' rows through a multicast address, with the short convolution that
// follows the sum inside it where Shape.K states the convolution's width, and with FlagNorm the residual sum and the norm
// too. Split is its blocks.
const KernelMulticastAR facts.KernelID = 47

// The algorithms of KernelMulticastAR.
const (
	// AlgoMulticastPush: each rank stores its rows once, the switch copies them to every rank, the ranks meet once and
	// each sums the copies in its own memory. A block takes one token.
	AlgoMulticastPush uint8 = 8
	// AlgoInPlace: the switch sums a rank's share of the columns as the rank loads them (multimem.ld_reduce) and copies the
	// sum to every rank (multimem.st), between two meetings, in the buffer the rows were written to.
	AlgoInPlace uint8 = 9
)

const (
	convOps    = 4 // a tap's two conversions, product and sum
	pushOps    = 2 // a rank's copy converted and added
	normedOps  = 6 // the residual's sum, its square's, the scale by the norm and by the weight, two conversions
	pushOccupy = 2 // blocks of up to 1024 threads an SM holds
)

// MulticastAR is KernelMulticastAR. Shape {M tokens, N hidden, K the convolution's width or 0, Coll, Flags FlagGraph and
// FlagNorm}.
func MulticastAR(inst facts.Instance, s motif.Shape, _ motif.Load, _ facts.KernelFacts, env *motif.Env, dst []motif.Work) ([]motif.Work, error) {
	n, S, err := group(&s)
	if err != nil {
		return dst, err
	}
	blocks := int64(inst.Split)
	if blocks < 1 || s.M < 1 || s.N < 1 || s.K < 0 || env.SMs < 1 {
		return dst, fmt.Errorf("multicast all-reduce: %d blocks, %d tokens of %d, convolution %d", blocks, s.M, s.N, s.K)
	}
	elems := s.M * s.N
	// The convolution reads and writes its width less one rows a token and reads its weights once.
	conv := int64(0)
	if s.K > 0 {
		conv = 2*(s.K-1)*S + s.K*s.N*elemBytes
	}
	w := motif.NewWork()
	switch inst.Algo {
	case AlgoMulticastPush:
		blocks = s.M
		w.HBM = float64((2*n+1)*S + conv)
		ops := pushOps*n + convOps*s.K
		if s.Flags&FlagNorm != 0 {
			w.HBM += float64(3*S + s.N*elemBytes) // the residual read and written, the output, the norm's weight
			w.UChain = motifs.ReduceRounds
			ops += normedOps
		}
		push(&w, n, S)
		w.LinkBytes, w.NVLSBytes = 0, float64((n-1)*S) // the copies of the others' rows that arrive
		w.CC = float64(ops * s.N)
		w.Occ = pushOccupy
		w.CommSMs = float64(min(blocks, int64(env.SMs)))
	case AlgoInPlace:
		// The convolution runs over the rank's own columns, a share of every token's, before their sums are stored. The cache
		// takes each request's last rows alone, which a prompt hides.
		w.NVLSBytes = ratio(n+1, S, n)
		w.LinkSteps = stepsSync2
		w.CC = float64(convOps*s.K*elems) / float64(n*blocks)
		w.CommSMs = float64(min(blocks, int64(env.SMs)))
	default:
		return dst, fmt.Errorf("multicast all-reduce: algorithm %d", inst.Algo)
	}
	w.Grid, w.Units = float64(blocks), float64(blocks)
	w.L2 = w.HBM
	w.Graph = motifs.Graph(&s)
	dst = append(dst, w)
	if s.Flags&FlagNorm != 0 && inst.Algo != AlgoMulticastPush {
		dst = append(dst, norm(&s, w.Graph))
	}
	return dst, nil
}

func init() { motifs.Register(KernelMulticastAR, MulticastAR) }
