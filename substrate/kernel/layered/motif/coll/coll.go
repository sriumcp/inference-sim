// Original to blis. EXPERIMENTAL (substrate/registry/experiments/invariance/DESIGN_R4.md §2, Layer 3).
// Ports round 3's collective lowerings at 3b3ffc97 (88021c79a): step/shared.py ar_norm, fused_ar_norm,
// allreduce and ew, and breadth/lower_comm_misc.py nccl_launch, ca_vllm_kernel, _ar_kernel and
// copy_launch.

// Package coll is the collective motifs (kernels 40-59): the residual add+RMSNorm that follows a
// hidden-state all-reduce, FlashInfer's fused all-reduce+add+RMSNorm, vLLM's custom all-reduce,
// torch symmetric-memory all-reduce, and NCCL's ring/tree/NVLS all-reduce, all-gather and
// reduce-scatter.
//
// Shape convention (every motif here):
//
//	Coll.Group  ranks n;  Coll.Bytes  the bytes S each rank contributes (all-reduce: the buffer;
//	            all-gather: the gathered output, n x the per-rank send; reduce-scatter: the total
//	            send buffer, n x the per-rank recv, as round 3 step/shared.py dp_comm passes
//	            dp x T x H x 2 for vLLM's naive DP+EP combine)
//	M, N        tokens and hidden size of the add+RMSNorm (FlagNorm) and of the fused kernel
//	Flags       motifs.FlagGraph (captured), FlagNorm (the following add+RMSNorm runs after the
//	            collective, unfused), FlagAllGather (NCCL: all-gather), FlagReduceScatter (NCCL:
//	            reduce-scatter); neither: all-reduce
//
// The choice (Layer 4) is carried in facts.Instance: Algo the algorithm (custom AR stages, symm
// variant, NCCL algorithm), Config the NCCL protocol, Split the CTA count, Tile[0] and Tile[1] the
// NCCL chunk loops (low and high 16 bits).
package coll

import (
	"fmt"

	"github.com/inference-sim/inference-sim/substrate/kernel/layered/facts"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/motifs"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/trtform"
)

// The kernels.
const (
	// KernelAddRMSNorm is the Inductor add+RMSNorm alone (no all-reduce: one rank).
	KernelAddRMSNorm facts.KernelID = 40
	// KernelFusedARNorm is FlashInfer trtllm_allreduce_fusion, one-shot Lamport all-reduce with the
	// add+RMSNorm; an eager call adds the rmsNormLamport pass.
	KernelFusedARNorm facts.KernelID = 41
	// KernelCustomAR is vLLM's custom all-reduce (Algo: AlgoOneStage or AlgoTwoStage); an eager
	// call first copies the input into the registered IPC buffer.
	KernelCustomAR facts.KernelID = 42
	// KernelSymmAR is torch symmetric-memory all-reduce (Algo: AlgoMultimem or AlgoTwoShot; Split
	// the CTAs), between the copies into and out of the symmetric buffer.
	KernelSymmAR facts.KernelID = 43
	// KernelNCCL is one NCCL collective kernel (Algo the NCCL algorithm, Config the protocol,
	// Split the channels, Tile the chunk loops).
	KernelNCCL facts.KernelID = 44
)

// Motif flags (bits 8 and up; motifs.FlagGraph is bit 0).
const (
	// FlagNorm: the residual add+RMSNorm over M tokens x N hidden follows, unfused.
	FlagNorm uint32 = 1 << (8 + iota)
	// FlagAllGather: an NCCL all-gather (else an all-reduce).
	FlagAllGather
	// FlagReduceScatter: an NCCL reduce-scatter (else an all-reduce); exclusive with FlagAllGather.
	FlagReduceScatter
)

// Algorithms (facts.Instance.Algo) of the custom and symmetric-memory all-reduces.
const (
	AlgoOneStage uint8 = 1 // vLLM custom AR cross_device_reduce_1stage
	AlgoTwoStage uint8 = 2 // vLLM custom AR cross_device_reduce_2stage
	AlgoMultimem uint8 = 3 // torch multimem_all_reduce_ (NVLink SHARP ld_reduce + st)
	AlgoTwoShot  uint8 = 4 // torch two_shot_all_reduce_
	// SGLang's JIT all-reduce (jit_kernel/csrc/distributed/custom_all_reduce.cuh).
	AlgoPushOneShot uint8 = 5 // 1shot_push: each rank writes its data to every peer, which polls its own memory
	AlgoPushTwoShot uint8 = 6 // 2shot_push: each chunk goes to the rank that sums it, and its sum to every peer
	AlgoPullTwoShot uint8 = 7 // 2shot_pull: each rank reads its chunk from every peer and writes the sum back
)

// NCCL algorithms and protocols (NCCL's own numbering, src/include/device.h).
const (
	NCCLTree   uint8 = 0
	NCCLRing   uint8 = 1
	NCCLNVLS   uint8 = 4
	NCCLLL     uint8 = 0
	NCCLLL128  uint8 = 1
	NCCLSimple uint8 = 2
)

// NCCL is an NCCL kernel's launch as Layer 4 chose it.
type NCCL struct {
	Algo, Proto uint8
	Channels    int64 // CTAs (channels of the busiest split)
	Loops       int64 // chunk loops of the busiest channel
}

// Instance is n as a KernelNCCL instance.
func (n NCCL) Instance() (facts.Instance, error) {
	if n.Channels < 1 || n.Channels > 0xffff || n.Loops < 0 || n.Loops > 0xffffffff {
		return facts.Instance{}, fmt.Errorf("nccl launch: %d channels, %d loops out of range", n.Channels, n.Loops)
	}
	return facts.Instance{Kernel: KernelNCCL, Algo: n.Algo, Config: facts.ConfigID(n.Proto), Split: uint16(n.Channels),
		Tile: [3]uint16{uint16(n.Loops & 0xffff), uint16(n.Loops >> 16)}}, nil
}

// NCCLOf reads an NCCL launch back from its instance.
func NCCLOf(inst facts.Instance) NCCL {
	return NCCL{Algo: inst.Algo, Proto: uint8(inst.Config), Channels: int64(inst.Split),
		Loops: int64(inst.Tile[0]) | int64(inst.Tile[1])<<16}
}

// Launch configuration constants as the kernels' launch code states them (integers).
const (
	ewThreads  = 256  // shared.ew threads per CTA
	ewVec      = 8    // shared.ew elements per thread
	smThreads  = 2048 // resident threads per SM, compute capability 9.0
	ewMaxCTAs  = 32   // resident CTAs per SM, compute capability 9.0
	ewOcc      = min(ewMaxCTAs, smThreads/ewThreads)
	normRW     = 4    // add+RMSNorm bytes read (x, residual) and written (out, residual) per element
	normCC     = 5    // add+RMSNorm CUDA-core operations per element (round 3, guessed)
	fiCC       = 8    // fused AR+norm CUDA-core operations per element over the SMs (round 3)
	copyPerCTA = 512  // torch elementwise copy: 128 threads x 4 elements (CUDALoops.cuh)
	copyOcc    = 16   // torch elementwise copy CTAs per SM
	caCTAs     = 36   // custom AR max blocks (custom_all_reduce.cuh)
	caPerCTA   = 4096 // custom AR bf16 elements per block: 8 per pack x 512 threads
	pullCTAs90 = 64   // SGLang's JIT all-reduce, num_pull_blocks on compute capability 9.0
	pullCTAs   = 96   // and on 10
	elemBytes  = 2    // bf16
)

// Dependent NVLink traversals per kernel, lower_comm_misc.py CA_STEPS (custom_all_reduce.cuh
// barriers and pulls; NCCL symk RSxLD(MC)_AGxST(MC)).
const (
	stepsOneStage = 4
	stepsTwoStage = 6
	stepsSync2    = 6
	stepsPush     = 1
	// stepsTwoShotPush: the two-shot Lamport form's two push rounds.
	stepsTwoShotPush = 2
	// stepsPullTwoShot: SGLang's 2shot_pull signals once, reads (a round trip), then writes the sum with the closing signal
	// behind it (sync_enter_pull, reduce_impl<true>, sync_exit_pull).
	stepsPullTwoShot = 4
)

// ratio is a*b/c in float, from integers (a byte share such as (n-1)/n x S).
func ratio(a, b, c int64) float64 { return float64(a*b) / float64(c) }

// norm is the Inductor add+RMSNorm launch: shared.ew("add_rmsnorm_inductor", T*H, 4TH, 4TH, cc=5).
func norm(s *motif.Shape, graph float64) motif.Work {
	w := ew(s.M*s.N, normRW*s.M*s.N, normRW*s.M*s.N, normCC, graph)
	if motif.SerialPath {
		// The row's variance waits on its loads, and the block's sum is two shared-memory rounds
		// (the warps' partials, then the broadcast of the total) before the scaled store.
		w.Dep, w.UChain = 1, motifs.ReduceRounds
	}
	return w
}

// ew is shared.ew: one 256-thread CTA per 2048 elements, CTAs per SM min(32, 2048/256).
func ew(elems, rbytes, wbytes, cc int64, graph float64) motif.Work {
	elems = max(elems, 1)
	grid := max(motifs.Cdiv(elems, ewThreads*ewVec), 1)
	w := motif.NewWork()
	w.Grid, w.Units = float64(grid), float64(grid)
	w.Occ = ewOcc
	w.CC = float64(cc*elems) / float64(grid)
	w.HBM = float64(rbytes + wbytes)
	w.L2 = w.HBM
	w.Graph = graph
	return w
}

// copyLaunch is lower_comm_misc.copy_launch: read S, write S; grid ceil(numel/512) unless given.
func copyLaunch(S int64, grid int64, graph float64) motif.Work {
	if grid <= 0 {
		grid = max(motifs.Cdiv(max(S/elemBytes, 1), copyPerCTA), 1)
	}
	w := motif.NewWork()
	w.Grid, w.Units = float64(grid), float64(grid)
	w.Occ = copyOcc
	w.HBM = float64(2 * S)
	w.L2 = w.HBM
	w.Graph = graph
	if motif.SerialPath {
		w.Dep = 1 // each store waits on its load
	}
	return w
}

func group(s *motif.Shape) (int64, int64, error) {
	n, S := int64(s.Coll.Group), s.Coll.Bytes
	if n < 2 || S <= 0 {
		return 0, 0, fmt.Errorf("collective: group %d, %d bytes", n, S)
	}
	return n, S, nil
}

func withNorm(s *motif.Shape, dst []motif.Work) []motif.Work {
	if s.Flags&FlagNorm != 0 {
		dst = append(dst, norm(s, motifs.Graph(s)))
	}
	return dst
}

// AddRMSNorm is KernelAddRMSNorm: the add+RMSNorm launch alone.
func AddRMSNorm(_ facts.Instance, s motif.Shape, _ motif.Load, _ facts.KernelFacts, _ *motif.Env, dst []motif.Work) ([]motif.Work, error) {
	return append(dst, norm(&s, motifs.Graph(&s))), nil
}

// FusedARNorm is KernelFusedARNorm (shared.fused_ar_norm): one CTA per SM, one-shot Lamport push
// ((n-1)S out, (n+1)S + 2S DRAM), one dependent traversal; eager adds rmsNormLamport. Algo
// AlgoTwoShot is the two-shot form (FlashInfer allreduce_fusion_kernel_twoshot_sync): a
// reduce-scatter push of S/n chunks then the all-gather of the reduced chunks (2(n-1)/n S over
// links, two Lamport rounds), DRAM the input, the received chunks, the gathered sum, the residual
// and the output (5S). Algo 0 is the one-shot.
func FusedARNorm(inst facts.Instance, s motif.Shape, _ motif.Load, _ facts.KernelFacts, env *motif.Env, dst []motif.Work) ([]motif.Work, error) {
	n, S, err := group(&s)
	if err != nil {
		return dst, err
	}
	sms := int64(env.SMs)
	if sms < 1 {
		return dst, fmt.Errorf("fused all-reduce+norm: %d SMs", sms)
	}
	w := motif.NewWork()
	w.Grid, w.Units, w.CommSMs = float64(sms), float64(sms), float64(sms)
	w.HBM = float64((n + 3) * S)
	w.L2 = w.HBM
	w.Dep = 1
	w.LinkBytes, w.LinkSteps = float64((n-1)*S), stepsPush
	switch inst.Algo {
	case 0:
	case AlgoTwoShot:
		w.HBM = float64(5 * S)
		w.LinkBytes, w.LinkSteps = ratio(2*(n-1), S, n), stepsTwoShotPush
	default:
		return dst, fmt.Errorf("fused all-reduce+norm: algorithm %d", inst.Algo)
	}
	w.LinkSteps += pushWait(env)
	w.L2 = w.HBM
	w.CC = float64(fiCC*s.M*s.N) / float64(sms)
	w.Graph = motifs.Graph(&s)
	dst = append(dst, w)
	if w.Graph == 0 {
		dst = append(dst, norm(&s, 0))
	}
	return dst, nil
}

// pushWait is the round trips a push-based all-reduce waits for the slowest GPU (trtform.FusedWait).
func pushWait(env *motif.Env) float64 {
	if capability10(env) {
		return trtform.FusedWait
	}
	return 0
}

func capability10(env *motif.Env) bool {
	if env.Chip == nil {
		return false
	}
	major, ok := env.Chip.CapabilityMajor()
	return ok && major == 10
}

// jitAR is SGLang's JIT all-reduce over blocks of one per SM (the pushes) or a fixed count (the pull). A push needs no
// barrier: its data are their own signal, so the only link latency is the write's.
func jitAR(algo uint8, n, S int64, env *motif.Env) (motif.Work, error) {
	sms := int64(env.SMs)
	if sms < 1 {
		return motif.Work{}, fmt.Errorf("custom all-reduce: %d SMs", sms)
	}
	w := motif.NewWork()
	blocks := sms
	switch algo {
	case AlgoPushOneShot: // reads S, receives n S in its own memory, writes S
		w.HBM = float64((n + 2) * S)
		w.LinkBytes, w.LinkSteps = float64((n-1)*S), stepsPush+pushWait(env)
	case AlgoPushTwoShot: // reads S, receives S of parts and S of sums, writes S
		w.HBM = float64(4 * S)
		w.LinkBytes, w.LinkSteps = ratio(2*(n-1), S, n), stepsTwoShotPush+pushWait(env)
	case AlgoPullTwoShot: // its peers read S and write S back; its own chunk's sum is written once
		w.HBM = ratio(2*n+1, S, n)
		w.LinkBytes, w.LinkSteps = ratio(2*(n-1), S, n), stepsPullTwoShot
		blocks = pullCTAs90
		if capability10(env) {
			blocks = pullCTAs
		}
	}
	w.Grid, w.Units, w.CommSMs = float64(blocks), float64(blocks), float64(blocks)
	w.Dep = 1
	return w, nil
}

// CustomAR is KernelCustomAR (shared.allreduce "custom", lower_comm_misc.ca_vllm_kernel): blocks
// min(36, ceil(numel/4096)), 1-stage pull ((n-1)S over links, nS+S DRAM) or 2-stage RS+AG
// (2(n-1)/n S, 3S+S/n); an eager call first copies S into the IPC buffer with one CTA per SM.
func CustomAR(inst facts.Instance, s motif.Shape, _ motif.Load, _ facts.KernelFacts, env *motif.Env, dst []motif.Work) ([]motif.Work, error) {
	n, S, err := group(&s)
	if err != nil {
		return dst, err
	}
	g := motifs.Graph(&s)
	if inst.Algo >= AlgoPushOneShot && inst.Algo <= AlgoPullTwoShot {
		w, err := jitAR(inst.Algo, n, S, env)
		if err != nil {
			return dst, err
		}
		if g == 0 && inst.Algo == AlgoPullTwoShot { // the pushes read their input where it is
			dst = append(dst, copyLaunch(S, int64(env.SMs), 0))
		}
		w.L2, w.Graph = w.HBM, g
		return withNorm(&s, append(dst, w)), nil
	}
	if g == 0 {
		dst = append(dst, copyLaunch(S, int64(env.SMs), 0))
	}
	blocks := min(caCTAs, max(1, motifs.Cdiv(S/elemBytes, caPerCTA)))
	w := motif.NewWork()
	w.Grid, w.Units, w.CommSMs = float64(blocks), float64(blocks), float64(blocks)
	w.Graph = g
	switch inst.Algo {
	case AlgoOneStage:
		w.HBM = float64(n*S + S)
		w.LinkBytes, w.LinkSteps = float64((n-1)*S), stepsOneStage
	case AlgoTwoStage:
		w.HBM = ratio(3*n+1, S, n)
		w.LinkBytes, w.LinkSteps = ratio(2*(n-1), S, n), stepsTwoStage
	default:
		return dst, fmt.Errorf("custom all-reduce: algorithm %d", inst.Algo)
	}
	w.L2 = w.HBM
	return withNorm(&s, append(dst, w)), nil
}

// SymmAR is KernelSymmAR (shared.allreduce "symm", lower_comm_misc._ar_kernel): copy in, the
// multimem two-shot (NVLS (n+1)/n S, DRAM moved by the switch: 0) or the two-shot (links
// 2(n-1)/n S, 3S), copy out; Split CTAs.
func SymmAR(inst facts.Instance, s motif.Shape, _ motif.Load, _ facts.KernelFacts, _ *motif.Env, dst []motif.Work) ([]motif.Work, error) {
	n, S, err := group(&s)
	if err != nil {
		return dst, err
	}
	g := motifs.Graph(&s)
	ctas := int64(inst.Split)
	if ctas < 1 {
		return dst, fmt.Errorf("symmetric-memory all-reduce: %d CTAs", ctas)
	}
	dst = append(dst, copyLaunch(S, 0, g))
	w := motif.NewWork()
	w.Grid, w.Units, w.CommSMs = float64(ctas), float64(ctas), float64(ctas)
	w.Graph = g
	w.LinkSteps = stepsSync2
	switch inst.Algo {
	case AlgoMultimem:
		w.NVLSBytes = ratio(n+1, S, n)
	case AlgoTwoShot:
		w.HBM = float64(3 * S)
		w.LinkBytes = ratio(2*(n-1), S, n)
	default:
		return dst, fmt.Errorf("symmetric-memory all-reduce: algorithm %d", inst.Algo)
	}
	w.L2 = w.HBM
	dst = append(dst, w, copyLaunch(S, 0, g))
	return withNorm(&s, dst), nil
}

// NCCLKernel is KernelNCCL (lower_comm_misc.nccl_launch at round 11): bytes by algorithm, wire
// factor by protocol (LL 2, LL128 128/120, Simple 1), dependent traversals and per-round sync by
// the device code's chunk loops and slices. Reduce-scatter is all-gather's pricing
// (lower_comm_misc.py:203-211: (n-1)/n S on the ring or the switch, 2S DRAM, n-1 sends in n
// primitives per loop: send, n-2 recvReduceSend, recvReduceCopy) except the NVLS chunk's critical
// path, 6 traversals for all-gather's 5 (lower_comm_misc.py:109-117: the multimem.ld_reduce is a
// load, 2, where all-gather's multimem.st is 1); both hand off twice per NVLS loop (:232).
func NCCLKernel(inst facts.Instance, s motif.Shape, _ motif.Load, _ facts.KernelFacts, _ *motif.Env, dst []motif.Work) ([]motif.Work, error) {
	n, S, err := group(&s)
	if err != nil {
		return dst, err
	}
	c := NCCLOf(inst)
	if c.Channels < 1 || c.Loops < 1 {
		return dst, fmt.Errorf("nccl: %d channels, %d loops", c.Channels, c.Loops)
	}
	var wireNum, wireDen, hopRT int64
	switch c.Proto {
	case NCCLLL:
		wireNum, wireDen, hopRT = 2, 1, 1
	case NCCLLL128:
		wireNum, wireDen, hopRT = 128, 120, 1
	case NCCLSimple:
		wireNum, wireDen, hopRT = 1, 1, 3
	default:
		return dst, fmt.Errorf("nccl: protocol %d", c.Proto)
	}
	nvls := c.Algo == NCCLNVLS
	w := motif.NewWork()
	var steps, opsSend, opsAll, nvlsSteps, nvlsHops int64
	gather := s.Flags & (FlagAllGather | FlagReduceScatter)
	if gather == FlagAllGather|FlagReduceScatter {
		return dst, fmt.Errorf("nccl: all-gather and reduce-scatter flags both set")
	}
	if gather == 0 {
		if nvls {
			w.NVLSBytes = ratio(n+1, S, n)
		} else {
			w.LinkBytes = ratio(2*(n-1)*wireNum, S, n*wireDen)
			steps = 2 * (n - 1) * hopRT
		}
		w.HBM = ratio(2*n+2*(n-1), S, n)
		opsSend, opsAll, nvlsSteps, nvlsHops = 2*(n-1), 2*n-1, 7, 3
	} else {
		if nvls {
			w.NVLSBytes = ratio(n-1, S, n)
		} else {
			w.LinkBytes = ratio((n-1)*wireNum, S, n*wireDen)
			steps = (n - 1) * hopRT
		}
		w.HBM = ratio(n+1+(n-1), S, n)
		opsSend, opsAll, nvlsSteps, nvlsHops = n-1, n, 5, 2
		if gather == FlagReduceScatter {
			nvlsSteps = 6 // lower_comm_misc.py:117 NVLS_STEPS["reduce_scatter"]
		}
	}
	var hops, chain int64
	switch {
	case nvls: // first loop the hand-off chain, each further loop one FIFO hand-off
		hops = nvlsHops + (c.Loops - 1)
		steps = nvlsSteps + 2*(c.Loops-1)
	case c.Proto == NCCLSimple: // 2 slices per chunk, every primitive's rounds serial
		rounds := c.Loops * 2 * opsAll
		steps = c.Loops * 2 * opsSend * hopRT
		hops, chain = 2*rounds, 2*rounds
	default:
		steps *= c.Loops
		hops = steps / hopRT
	}
	w.Grid, w.Units, w.CommSMs = float64(c.Channels), float64(c.Channels), float64(c.Channels)
	w.L2 = w.HBM
	w.UGdep = float64(2 + hops)
	w.UChain = float64(chain)
	w.LinkSteps = float64(steps)
	w.Graph = motifs.Graph(&s)
	return withNorm(&s, append(dst, w)), nil
}

func init() {
	motifs.Register(KernelAddRMSNorm, AddRMSNorm)
	motifs.Register(KernelFusedARNorm, FusedARNorm)
	motifs.Register(KernelCustomAR, CustomAR)
	motifs.Register(KernelSymmAR, SymmAR)
	motifs.Register(KernelNCCL, NCCLKernel)
}
