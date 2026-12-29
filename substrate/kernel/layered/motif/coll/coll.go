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
	// KernelLamport is vLLM's all-gather or, by FlagReduceScatter, reduce-scatter over multicast symmetric memory (lamport.go).
	KernelLamport facts.KernelID = 45
	// KernelTokenPush is a launch that writes rows straight into the other ranks' memory, between two meetings of the ranks.
	KernelTokenPush facts.KernelID = 46
)

// Motif flags (bits 8 and up; motifs.FlagGraph is bit 0).
const (
	// FlagNorm: the residual add+RMSNorm over M tokens x N hidden follows, unfused.
	FlagNorm uint32 = 1 << (8 + iota)
	// FlagAllGather: an NCCL all-gather (else an all-reduce).
	FlagAllGather
	// FlagReduceScatter: an NCCL reduce-scatter (else an all-reduce); exclusive with FlagAllGather.
	FlagReduceScatter
	// FlagInPlace: the rows already stand in the symmetric buffer the all-reduce runs in, and its sum is read there.
	FlagInPlace
)

// FlagTokenPush: the group's ranks exchange rows by writing them into each other's memory (TokenPush). It is clear of bits
// 8-15, which name motif/gdn's kernels on the row the push runs on.
const FlagTokenPush uint32 = 1 << 16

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
	ewThreads      = 256  // shared.ew threads per CTA
	ewVec          = 8    // shared.ew elements per thread
	smThreads      = 2048 // resident threads per SM, compute capability 9.0
	ewMaxCTAs      = 32   // resident CTAs per SM, compute capability 9.0
	ewOcc          = min(ewMaxCTAs, smThreads/ewThreads)
	normRW         = 4       // add+RMSNorm bytes read (x, residual) and written (out, residual) per element
	normCC         = 5       // add+RMSNorm CUDA-core operations per element (round 3, guessed)
	fiCC           = 8       // fused AR+norm CUDA-core operations per element over the SMs (round 3)
	copyPerCTA     = 512     // torch elementwise copy: 128 threads x 4 elements (CUDALoops.cuh)
	copyOcc        = 16      // torch elementwise copy CTAs per SM
	caCTAs         = 36      // custom AR max blocks (custom_all_reduce.cuh)
	caBlockBytes   = 8192    // custom AR bytes a block reads from a rank at once: 16 per thread x 512 threads
	pullBlockBytes = 1 << 14 // SGLang's JIT pull: 16 per thread x 1024 threads
	fusedVec       = 8       // bf16 elements per thread of FlashInfer's fused all-reduce (kBytesPerAccess 16)
	barrierFlags   = 256     // flags a barrier of FlashInfer's two-shot writes a rank (kBarrierFlagCount)
	pullCTAs90     = 64      // SGLang's JIT all-reduce, num_pull_blocks on compute capability 9.0
	pullCTAs       = 96      // and on 10
	elemBytes      = 2       // bf16
)

// Dependent NVLink traversals per kernel, lower_comm_misc.py CA_STEPS (custom_all_reduce.cuh
// barriers and pulls; NCCL symk RSxLD(MC)_AGxST(MC)).
const (
	stepsSync2 = 6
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

// FusedARNorm is KernelFusedARNorm, FlashInfer's all-reduce with the add+RMSNorm behind it (trtllm_allreduce_fusion.cuh).
// Its loops run one after the other, over tokens a cluster of blocks takes one at a time (fusedRounds).
//
// Algo 0 is the one-shot (allreduce_fusion_kernel_oneshot_lamport): the first loop writes S to every rank, the second
// polls the rank's own memory for the n parts, then reads the residual and writes it and the norm's output (see push).
//
// AlgoTwoShot (allreduce_fusion_kernel_twoshot_sync) copies S into the rank's own buffer, one rank's part after another;
// meets the others; reads its part from every rank and writes the sum to every rank; meets them again; and walks the n
// parts a second time for the norm. A barrier writes barrierFlags flags, whatever the blocks launched.
//
// Batch, where not 0, is the experts a token takes, Groups the ranks that share them: their last reduction and the shared
// expert's sum run in this launch (SGLang kernels/ops/communication/all_reduce_fusion.py moe_finalize_all_reduce_residual_norm).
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
	blocks := sms
	switch inst.Algo {
	case 0:
		w.HBM = float64((n + 3) * S)
		push(&w, n, S)
	case AlgoTwoShot:
		var rounds int64
		blocks, rounds = fusedRounds(motifs.Cdiv(s.M, n), s.N, sms)
		w.HBM = float64(8 * S)
		w.LinkBytes = ratio(n-1, S, n) // the sums, written to every rank; the parts are read
		w.Remote[0] = motif.RemoteTrips{Count: float64(rounds), Bytes: ratio(n-1, S, n*rounds)}
		w.BodyTrips = float64(2 * n * rounds)
		w.Barriers = float64(2 * motifs.Cdiv(barrierFlags, blocks))
		w.OwnStart = true
	default:
		return dst, fmt.Errorf("fused all-reduce+norm: algorithm %d", inst.Algo)
	}
	w.Grid, w.Units, w.CommSMs = float64(blocks), float64(blocks), float64(sms)
	w.L2 = w.HBM
	w.CC = float64(fiCC*s.M*s.N) / float64(blocks)
	if s.Batch > 0 {
		// The routed experts' rows of a token and the shared expert's, converted and added where one summed row was read, behind
		// the read of where they lie.
		rows := float64(s.Batch) / float64(max(s.Groups, 1))
		w.HBM += rows * float64(S)
		w.L2 = w.HBM
		w.CC += 2 * (rows + 1) * float64(s.M*s.N) / float64(blocks)
		w.LocalTrips++
	}
	w.Graph = motifs.Graph(&s)
	dst = append(dst, w)
	if w.Graph == 0 {
		dst = append(dst, norm(&s, 0))
	}
	return dst, nil
}

// push is the waits and link bytes of a one-shot push of S to n-1 ranks: a thread reads its input, writes it to every
// rank, and polls until theirs are there. The ranks so meet once, with their data as the flags.
func push(w *motif.Work, n, S int64) {
	w.LinkBytes, w.LocalTrips, w.Barriers, w.OwnStart = float64((n-1)*S), 1, 1, true
	w.Remote[0] = motif.RemoteTrips{Count: 1}
}

// fusedRounds is the blocks FlashInfer launches for tokens of hidden size N and the tokens each cluster then takes
// (allreduce_fusion_kernel_launcher): a token is spread over a cluster of at most 8 blocks of at least 128 threads, and
// clusters give way to wider blocks while the grid exceeds the SMs.
func fusedRounds(tokens, N, sms int64) (blocks, rounds int64) {
	threads, cluster := max(1, N/fusedVec), int64(8)
	for threads%cluster != 0 && cluster > 1 {
		cluster /= 2
	}
	block := threads / cluster
	for block < 128 && cluster >= 2 {
		block, cluster = 2*block, cluster/2
	}
	for tokens*cluster > sms && cluster > 1 && block <= 512 {
		block, cluster = 2*block, cluster/2
	}
	clusters := max(1, min(sms, tokens*cluster)/cluster)
	return clusters * cluster, motifs.Cdiv(tokens, clusters)
}

func capability10(env *motif.Env) bool {
	if env.Chip == nil {
		return false
	}
	major, ok := env.Chip.CapabilityMajor()
	return ok && major == 10
}

// jitAR is SGLang's JIT all-reduce over blocks of one per SM (the pushes) or a fixed count (the pull).
func jitAR(algo uint8, n, S int64, env *motif.Env) (motif.Work, error) {
	sms := int64(env.SMs)
	if sms < 1 {
		return motif.Work{}, fmt.Errorf("custom all-reduce: %d SMs", sms)
	}
	w := motif.NewWork()
	blocks := sms
	switch algo {
	case AlgoPushOneShot: // reads S, receives, polls and clears n S in its own memory, writes S
		w.HBM = float64((2*n + 1) * S)
		push(&w, n, S)
	case AlgoPushTwoShot: // two pushes, of parts and of sums
		w.HBM = float64(4 * S)
		push(&w, n, S)
		w.LinkBytes = ratio(2*(n-1), S, n)
		w.LocalTrips, w.Barriers, w.Remote[0].Count = 2, 2, 2
	case AlgoPullTwoShot: // meets, reads its part from every rank and writes the sum to every rank, meets
		w.HBM = ratio(2*n+1, S, n)
		blocks = pullCTAs90
		if capability10(env) {
			blocks = pullCTAs
		}
		part := motifs.Cdiv(S, n)
		rounds := max(1, motifs.Cdiv(part, blocks*pullBlockBytes))
		w.LinkBytes = ratio(n-1, S, n)
		w.Remote[0] = motif.RemoteTrips{Count: float64(rounds), Bytes: ratio(n-1, S, n*rounds)}
		w.Barriers, w.OwnStart = 2, true
	}
	w.Grid, w.Units, w.CommSMs = float64(blocks), float64(blocks), float64(blocks)
	return w, nil
}

// CustomAR is KernelCustomAR (vLLM's custom_all_reduce.cuh). Blocks of 512 threads, min(36, ceil(chunk/8 KB)) of them,
// walk a stage's chunk 8 KB a rank at a time and touch no flag in the loop, so what a round costs is its reads:
//
//   - one stage: meet, read S from every rank at once, meet;
//   - two stages: meet, read the rank's own part from every rank at once, meet behind a fence, and copy the n parts of
//     the sum from the ranks one after the other.
//
// An eager call first copies S into the IPC buffer with one CTA per SM.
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
		dst = withNorm(&s, append(dst, w))
		if s.Flags&FlagNorm != 0 { // sgl_kernel/elementwise.py fused_add_rmsnorm, behind a reduction that triggers
			dst[len(dst)-1].Linked = g != 0
		}
		return dst, nil
	}
	if g == 0 {
		dst = append(dst, copyLaunch(S, int64(env.SMs), 0))
	}
	w := motif.NewWork()
	w.Graph = g
	chunk := S
	switch inst.Algo {
	case AlgoOneStage:
		w.HBM = float64(n*S + S)
	case AlgoTwoStage:
		chunk = motifs.Cdiv(S, n)
		w.HBM = ratio(3*n+1, S, n)
	default:
		return dst, fmt.Errorf("custom all-reduce: algorithm %d", inst.Algo)
	}
	blocks := min(caCTAs, max(1, motifs.Cdiv(chunk, caBlockBytes)))
	rounds := max(1, motifs.Cdiv(chunk, caBlockBytes*blocks))
	a := float64(rounds)
	part := float64(chunk) / a // of one rank, a round
	w.Barriers = 2
	w.Remote[0] = motif.RemoteTrips{Count: a, Bytes: float64(n-1) * part}
	if inst.Algo == AlgoTwoStage {
		w.Barriers, w.Fences = 3, 1
		w.Remote[1] = motif.RemoteTrips{Count: a * float64(n-1), Bytes: part}
		w.LocalTrips = a
	}
	w.Grid, w.Units, w.CommSMs = float64(blocks), float64(blocks), float64(blocks)
	w.OwnStart, w.Overlapped = true, true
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

// nvlsStages and nvlsStageHops count NCCL's one-node NVLS all-reduce (nccl@v2.27.5-1:src/device/all_reduce.h:408-454): three
// groups of threads scatter a loop's chunks to the heads, reduce and broadcast them through the switch, and gather them. A
// stage posts a chunk only once all of it is copied (prims_simple.h, SlicePerChunk 1), so the last loop leaves nvlsStages-1
// loops after the first could. In each loop the reducing stage polls its peers' tails (a load through the switch, two
// traversals), loads the data (two), stores it behind a system fence, and posts (one).
const (
	nvlsStages    = 3
	nvlsStageHops = 5
)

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
	case nvls && gather == 0: // see nvlsStages
		hops = nvlsHops + (c.Loops - 1)
		steps = nvlsStageHops * (c.Loops + nvlsStages - 1)
		w.Fences = float64(c.Loops + nvlsStages - 1)
		w.Overlapped = true        // the stages run at once, so the scatter's and gather's memory traffic hides behind the switch's
		if motifs.Graph(&s) == 0 { // a captured call registers the user's buffers, so scatter and gather move nothing
			w.NVLSBytes *= motifs.Ratio(c.Loops+nvlsStages-1, c.Loops)
		}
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
