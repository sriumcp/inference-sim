// Original to blis. EXPERIMENTAL (substrate/registry/experiments/invariance/DESIGN_R4.md §2, Layer 3).
// Kernels that exchange rows through symmetric memory with no library's protocol, read at vLLM 3b3ffc97.

package coll

import (
	"fmt"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/facts"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/motifs"
)

const (
	packBytes      = 16   // one 16-byte pack a thread at a time
	lamportGather  = 128  // csrc/custom_all_gather_reduce_scatter.cuh kMnnvlLamportAgThreads
	lamportScatter = 256  // kMnnvlLamportRsThreads
	pushBytes      = 2048 // vllm/v1/attention/ops/shardq.py _PUSH_BLOCK, 1024 bf16 elements
	pushOcc        = 8    // Triton blocks an SM holds, as the other streaming launches state
)

// Lamport (KernelLamport): mnnvl_lamport_all_gather and mnnvl_lamport_reduce_scatter_kernel
// (csrc/custom_all_gather_reduce_scatter.cuh:347-489@3b3ffc97). Every pack has one thread. It writes its input into the
// buffers of the ranks that need it, clears as much of the stage used two calls before, and then polls its own memory for
// the other ranks' packs, one rank after another. The data are the flags, so the ranks meet once. Coll.Bytes S is the
// gathered output, or the scattered input: the gather writes S/n through the switch to all and reads S back; the
// reduce-scatter writes each other rank its part and sums n parts of S/n.
func Lamport(_ facts.Instance, s motif.Shape, _ motif.Load, _ facts.KernelFacts, env *motif.Env, dst []motif.Work) ([]motif.Work, error) {
	n, S, err := group(&s)
	if err != nil {
		return dst, err
	}
	if env.SMs < 1 {
		return dst, fmt.Errorf("lamport exchange: %d SMs", env.SMs)
	}
	packs := motifs.Cdiv(S, n*packBytes) // a rank's
	threads, blocks := int64(lamportGather), motifs.Cdiv(packs, lamportGather)
	w := motif.NewWork()
	w.HBM = ratio(4*n+1, S, n) // the input's part; the arrivals, their polls, the clearing and the output of S each
	if s.Flags&FlagReduceScatter != 0 {
		threads, blocks = lamportScatter, n*motifs.Cdiv(packs, lamportScatter)
		w.HBM = ratio(2*n+2*(n-1)+1, S, n) // the input and the clearing of S each; the arrivals and their polls; the output's part
	}
	w.LinkBytes = ratio(n-1, S, n)
	w.Remote[0] = motif.RemoteTrips{Count: 1}
	w.LocalTrips, w.Barriers, w.OwnStart = float64(n-1), 1, true
	w.Grid, w.Units, w.Occ = float64(blocks), float64(blocks), float64(smThreads/threads)
	w.CommSMs = float64(min(blocks, int64(env.SMs)))
	w.L2, w.Graph = w.HBM, motifs.Graph(&s)
	return append(dst, w), nil
}

// TokenPush (KernelTokenPush): the exchange of ShardQ (vllm/v1/attention/ops/shardq.py:392-545@3b3ffc97 shard_q, unshard_out).
// The ranks meet, so that none still reads the buffers; a Triton launch copies each row's part for each rank into that
// rank's buffer, one block for every 1024 elements of it; and they meet again. Shape: M the rows a rank sends each other one,
// N the elements of a row's part, In their type (fp8, else bf16), Coll the group and Bytes all it sends, its own part included.
func TokenPush(_ facts.Instance, s motif.Shape, _ motif.Load, _ facts.KernelFacts, _ *motif.Env, dst []motif.Work) ([]motif.Work, error) {
	n, S, err := group(&s)
	if err != nil {
		return dst, err
	}
	if s.M <= 0 || s.N <= 0 || s.Flags&FlagTokenPush == 0 {
		return dst, fmt.Errorf("token push: %d rows of %d elements, flags %#x", s.M, s.N, s.Flags)
	}
	g := motifs.Graph(&s)
	meet := motif.NewWork()
	meet.Barriers, meet.OwnStart, meet.CommSMs, meet.Graph = 1, true, 1, g
	w := motif.NewWork()
	elem := int64(elemBytes)
	if s.In == plan.DtypeFP8 {
		elem = 1
	}
	blocks := s.M * n * motifs.Cdiv(s.N*elemBytes, pushBytes)
	w.Grid, w.Units, w.Occ = float64(blocks), float64(blocks), pushOcc
	w.CC = float64(S) / float64(blocks*elem)
	w.HBM, w.LinkBytes = float64(2*S), ratio(n-1, S, n) // its rows read, and as many written by the others
	w.Remote[0] = motif.RemoteTrips{Count: 1}
	w.OwnStart = true
	w.L2, w.Graph = w.HBM, g
	return append(dst, meet, w, meet), nil
}

func init() {
	motifs.Register(KernelLamport, Lamport)
	motifs.Register(KernelTokenPush, TokenPush)
}
