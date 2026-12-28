// Original to blis. EXPERIMENTAL (substrate/registry/experiments/invariance/DESIGN_R4.md §2, Layer 4,
// §2.6.3). Ports round 3's NCCL launch builder at 3b3ffc97 (88021c79a): breadth/nccl_tune.py
// (comm_setup's graph search, choose's channel split, calc_chunking) and
// breadth/lower_comm_misc.py nccl_choose/nccl_loops, at the NCCL decision round 3 prices vLLM 0.35
// with (step/shared.py NCCL_VER 2.28.9-1).

// Package ncclsel is Layer 4's NCCL rule: the algorithm and protocol NCCL's default tuner picks
// (substrate/kernel/libsel/nccl, the 2.30.7 port, given the graph-search outputs of one HGX
// NVSwitch node), then the channels and chunk loops of the busiest channel
// (scheduleCollTasksToPlan's cell split and calcCollChunking, ported from round 3's Python).
// Integer arithmetic throughout; the only floats are the graph bandwidths handed to libsel/nccl.
package ncclsel

import (
	"fmt"
	"strings"

	"github.com/inference-sim/inference-sim/substrate/kernel/layered/dispatch"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/dispatch/rules"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/memo"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/coll"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/motifs"
	"github.com/inference-sim/inference-sim/substrate/kernel/libsel/nccl"
)

// Op is the collective.
type Op uint8

// The collectives NCCL prices here.
const (
	AllReduce Op = iota
	AllGather
	// ReduceScatter is ncclReduceScatter: S the total send buffer per rank (n x the recv), bf16 sum
	// (vLLM's naive DP+EP MoE combine, round 3 step/shared.py dp_comm).
	ReduceScatter
)

// The node the graph search runs on (round 3, LOWER_comm_misc.md "Topology"): one HGX node, each
// GPU 18 NVLink4 links into the NVSwitch fabric at SM90_NVLINK_BW 20.6 GB/s per link
// (nccl@v2.28.9-1:src/graph/topo.h:20), held in 0.1 GB/s so the search compares integers.
const (
	nvLinks       = 18
	deci          = 10
	maxChannels   = 64 // device.h MAXCHANNELS
	nvlsChunk     = 128 << 10
	minTraffic    = 16 << 10 // enqueue.cc scheduleCollTasksToPlan, 2.28.9 (2.29.2: 32 KiB)
	ncclSteps     = 8
	ringChunkStep = ncclSteps / 2 // ALLREDUCE/ALLGATHER_CHUNKSTEPS
	elem          = 2             // bf16
)

// node is what NCCL's graph search and channel choice read from the GPU generation of a single node on an NVSwitch.
type node struct {
	compCap      int
	linkBWDeci   int64   // topo.h SM90_NVLINK_BW, SM100_NVLINK_BW (one link, 0.1 GB/s)
	speeds       []int64 // search.cc sm90SpeedArrayIntra, sm100SpeedArrayIntra (GB/s)
	nvlsChannels int64   // nvls.cc NVLS_NCHANNELS_SM90, NVLS_NCHANNELS_SM100_NVL
}

// nodes are the Hopper and the Blackwell node (nccl@v2.30.7-1).
var nodes = [...]node{
	{90, 206, []int64{60, 50, 40, 30, 24, 20, 15, 12, 11, 6, 3}, 16},
	{100, 401, []int64{90, 80, 70, 60, 50, 45, 40, 30, 24, 20, 19, 18}, 24},
}

// nodeOf is the node of GPUs of compute capability cc: 100 and 103 are Blackwell.
func nodeOf(cc int) *node {
	if cc >= 100 {
		return &nodes[1]
	}
	return &nodes[0]
}

// buffSize and grain are per protocol (LL, LL128, Simple): DEFAULT_*_BUFFSIZE and
// ncclProtoGrainSize.
var (
	buffSize = [3]int64{8 * 512 * ncclSteps * 16, 120 * 640 * ncclSteps * 8, 1 << 22}
	grain    = [3]int64{16, 32 * 8 / 16 * 15 * 8, 512}
)

func divup(a, b int64) int64 { return (a + b - 1) / b }

// graphs is nccl_tune.comm_setup for n ranks: ring and tree channels and speed, the NVLS heads
// and intra/inter speed (GB/s), and the communicator's channels.
type graphs struct {
	ringCh, ringBW, treeCh, treeBW, nvlsCh, nvlsIntra, nvlsInter, commCh int64
}

func (h *node) search(n int64) (graphs, error) {
	L := nvLinks * h.linkBWDeci
	sp := h.speeds
	last := len(sp) - 1
	// ring (search.cc ncclTopoCompute pass 1, ncclTopoDupChannels, pass 2)
	i := 0
	for sp[i]*deci > L && i < last {
		i++
	}
	var bestN, bestBW int64
	for {
		s := sp[i]
		nch := min(maxChannels/2, L/(deci*s))
		if nch*s > bestN*bestBW {
			bestN, bestBW = nch, s
		}
		if bestN*bestBW*deci >= L {
			break
		}
		if i < last && (bestN == 0 || 100*sp[i+1] > 49*bestBW) {
			i++
			continue
		}
		break
	}
	nch, bw := bestN, bestBW
	if bw >= 25 && (bw >= 50 || nch <= 4) {
		dup := min(nch*2, maxChannels/2)
		d := divup(dup, nch)
		if bw%d != 0 {
			return graphs{}, fmt.Errorf("ncclsel: ring speed %d GB/s over %d is not whole", bw, d)
		}
		bw, nch = bw/d, dup
	}
	for _, s := range sp {
		if s > bw && nch*s*deci <= L {
			bw = s
			break
		}
	}
	g := graphs{ringCh: nch, ringBW: bw}
	// tree: BALANCED_TREE, channels = ring channels; totalBw = L n/(n-1)
	i = 0
	for (sp[i]*deci > L || sp[i]*nch*deci*(n-1) > L*n) && i < last {
		i++
	}
	for nch*sp[i]*deci > L && i < last {
		i++
	}
	g.treeCh, g.treeBW = nch, sp[i]
	// NVLS: nHeads = min(32, n) channels, (n+1) bw <= L; bwInter raised while < 2 bwIntra
	vn := min(32, n)
	i = 0
	for (sp[i]*deci > L || sp[i]*vn*deci*(n-1) > L*n) && i < last {
		i++
	}
	for (vn+1)*sp[i]*deci > L && i < last {
		i++
	}
	g.nvlsCh, g.nvlsIntra = vn, sp[i]
	inter := sp[i]
	for i > 0 && inter < 2*g.nvlsIntra {
		i--
		inter = sp[i]
	}
	g.nvlsInter = inter
	g.commCh = min(maxChannels, 2*min(g.treeCh, g.ringCh)) // init.cc:1243, connect.cc:452
	return g, nil
}

func graph(nch, intra, inter int64) nccl.Graph {
	return nccl.Graph{NChannels: int(nch), BwIntra: float64(intra), BwInter: float64(inter),
		TypeIntra: nccl.PathNVL, TypeInter: nccl.PathPIX, SameChannels: true}
}

// Choose is NCCL's launch for op over n ranks of S bytes (all-reduce: the buffer; all-gather: the
// gathered output; reduce-scatter: the total send buffer, n x the recv), captured in a CUDA graph or not: the algorithm and protocol of libsel/nccl,
// the channels of the busiest split and its chunk loops.
func Choose(op Op, n int, S int64, capture bool) (coll.NCCL, error) {
	return ChooseAt(nccl.Version2307, op, n, S, capture)
}

// ChooseAt is Choose with NCCL's tuner at version v (libsel/nccl: 2.30.7, the vLLM pin's, or
// 2.31.2, the SGLang release image's, docker/Dockerfile:23,531-535@c4af57ff); the graph search is
// the same node's.
func ChooseAt(v string, op Op, n int, S int64, capture bool) (coll.NCCL, error) {
	return ChooseIn(Env{Version: v, NVLS: true}, op, n, S, capture)
}

// Env is the NCCL a process runs: the tuner's version and whether NVLS is enabled
// (NCCL_NVLS_ENABLE; NCCL's default, 2, enables it wherever the node supports it, as on this one).
type Env struct {
	Version string
	NVLS    bool
	CompCap int // the GPUs' compute capability; 0 is 90. A rule fills it from the kernel's row.
}

// comm is one communicator: the graph search's channels and the tuner on them.
type comm struct {
	g     graphs
	top   nccl.Topology
	tuner *nccl.Tuner
}

type commKey struct {
	e Env
	n int
}

// comms are the communicators asked for, a few a process: each is a pure function of its key.
var comms memo.Shared[commKey, *comm]

func newComm(k commKey) (*comm, error) {
	e, n := k.e, k.n
	h := nodeOf(e.CompCap)
	g, err := h.search(int64(n))
	if err != nil {
		return nil, err
	}
	top := nccl.Topology{Version: e.Version, NNodes: 1, RanksPerNode: n, CompCap: h.compCap,
		CPUArch: nccl.CPUArchX86, CPUVendor: nccl.CPUVendorIntel, CommChannels: int(g.commCh),
		Ring: graph(g.ringCh, g.ringBW, g.ringBW), Tree: graph(g.treeCh, g.treeBW, g.treeBW),
		TreePattern: nccl.TreePatternBalanced, NVLSSupport: e.NVLS}
	if e.NVLS {
		top.NVLS, top.NVLSChannels = graph(g.nvlsCh, g.nvlsIntra, g.nvlsInter), int(h.nvlsChannels)
	}
	tuner, err := nccl.NewTuner(top)
	if err != nil {
		return nil, err
	}
	return &comm{g: g, top: top, tuner: tuner}, nil
}

// ChooseIn is ChooseAt in the process's NCCL environment e. With NVLS disabled the tuner never
// considers NVLS (nccl@v2.31.2-1:src/transport/nvls.cc ncclNvlsInit: nvlsSupport = 0 when
// NCCL_NVLS_ENABLE is 0, so tuning.cc leaves NVLS's bandwidth at 0).
func ChooseIn(e Env, op Op, n int, S int64, capture bool) (coll.NCCL, error) {
	if n < 2 {
		return coll.NCCL{}, fmt.Errorf("ncclsel: %d ranks", n)
	}
	S = max(S, 2)
	N := int64(n)
	comm, err := comms.Get(commKey{e, n}, newComm)
	if err != nil {
		return coll.NCCL{}, err
	}
	g, top := comm.g, comm.top
	in := nccl.Input{DataType: nccl.BFloat16, NRanks: n, Topology: top}
	// _sizes: count, element size, traffic, bytes per element of the busiest channel
	var count, es, traffic, gbpe, tpb int64
	switch op {
	case AllReduce:
		in.Op, in.RedOp, in.Bytes = nccl.AllReduce, nccl.Sum, S
		count, es, traffic, gbpe, tpb = S/elem, elem, 2*S, elem, 2
	case AllGather:
		if S%N != 0 {
			return coll.NCCL{}, fmt.Errorf("ncclsel: all-gather of %d bytes over %d ranks", S, n)
		}
		in.Op, in.RedOp, in.Bytes = nccl.AllGather, nccl.RedOpNone, S/N
		count, es, traffic, gbpe, tpb = S/N, 1, S, N, N
	case ReduceScatter:
		// nccl_tune.py:246-250 _sizes RS: count in bf16 elements of the per-rank recv, traffic the
		// send buffer, n x elem bytes per element of the busiest channel; tpb n
		// (nccl@v2.28.9-1:src/enqueue.cc:90 ncclFuncTrafficPerByte). libsel/nccl takes the per-rank
		// recv bytes and multiplies by n itself (its select.go:54). Ring Simple chunks are
		// REDUCESCATTER_CHUNKSTEPS = NCCL_STEPS/2 (src/include/collectives.h:24), ringChunkStep.
		if S%(N*elem) != 0 {
			return coll.NCCL{}, fmt.Errorf("ncclsel: reduce-scatter of %d bytes over %d ranks", S, n)
		}
		in.Op, in.RedOp, in.Bytes = nccl.ReduceScatter, nccl.Sum, S/N
		count, es, traffic, gbpe, tpb = S/(N*elem), elem, S, N*elem, N
	default:
		return coll.NCCL{}, fmt.Errorf("ncclsel: op %d", op)
	}
	c, err := comm.tuner.Pick(in)
	if err != nil {
		return coll.NCCL{}, err
	}
	var a, p uint8
	switch c.Algorithm {
	case nccl.AlgoRing:
		a = coll.NCCLRing
	case nccl.AlgoTree:
		a = coll.NCCLTree
	case nccl.AlgoNVLS:
		a = coll.NCCLNVLS
	default:
		return coll.NCCL{}, fmt.Errorf("ncclsel: algorithm %s not modelled", c.Algorithm)
	}
	switch c.Protocol {
	case nccl.ProtoLL:
		p = coll.NCCLLL
	case nccl.ProtoLL128:
		p = coll.NCCLLL128
	case nccl.ProtoSimple:
		p = coll.NCCLSimple
	default:
		return coll.NCCL{}, fmt.Errorf("ncclsel: protocol %s", c.Protocol)
	}
	nMax := int64(c.NChannels)
	kindMax := g.commCh
	if a == coll.NCCLNVLS {
		kindMax = nodeOf(e.CompCap).nvlsChannels
		if capture {
			nMax = nvlsRegChannels(op, e.CompCap, g.nvlsCh)
		}
	}
	// scheduleCollTasksToPlan's cell split (2.28.9)
	taskTraffic := traffic
	if p == coll.NCCLLL {
		taskTraffic *= 4
		tpb *= 4
	}
	tb := max(int64(minTraffic), taskTraffic)
	tpc := max(int64(minTraffic), tb/min(nMax, kindMax))
	cellSize := divup(divup(minTraffic, tpb), 16) * 16
	epc := cellSize / es
	cells := divup(count*es, cellSize)
	tpcell := cellSize * tpb
	cpc := min(cells, divup(tpc, tpcell))
	cellsLo := min(cells, divup(tpc, tpcell))
	if kindMax == 1 {
		cellsLo = cells
	}
	nMid := (cells - cellsLo) / cpc
	cellsHi := (cells - cellsLo) % cpc
	nCh := nMid
	if cellsLo != 0 {
		nCh++
	}
	if cellsHi != 0 {
		nCh++
	}
	if kindMax < nCh {
		nMid = kindMax - 2
		cpc = (cells - cellsLo) / (nMid + 1)
		cellsHi = cpc + (cells-cellsLo)%(nMid+1)
	}
	if cellsHi == 0 && nMid != 0 {
		cellsHi = cpc
		nMid--
	}
	var countMid int64
	if nMid != 0 {
		countMid = cpc * epc
	}
	countLo, countHi := cellsLo*epc, cellsHi*epc
	excess := cells*epc - count
	if countHi != 0 {
		countHi -= excess
	} else {
		countLo -= excess
	}
	nCh = nMid
	if countLo != 0 {
		nCh++
	}
	if cellsHi != 0 {
		nCh++
	}
	loops := chunkLoops(a, p, gbpe*max(countLo, countMid, countHi), N, g.nvlsCh)
	return coll.NCCL{Algo: a, Proto: p, Channels: max(1, nCh), Loops: max(1, loops)}, nil
}

// nvlsRegChannels is the channel cap a captured NVLS call gets once ncclRegisterCollNvlsBuffers
// graph-registers its user buffers, after the algorithm is chosen, in one node: DIVUP(factor*8, nHeads), the factor 4 for
// all-gather, 5 for reduce-scatter and 4 for all-reduce below compute capability 100, 6 and 8 from it on
// (nccl@v2.30.7-1:src/transport/nvls.cc:1086-1108 ncclNvlsRegResourcesQuery).
func nvlsRegChannels(op Op, compCap int, heads int64) int64 {
	factor := int64(4)
	switch blackwell := compCap >= 100; {
	case op == ReduceScatter && blackwell:
		factor = 6
	case op == ReduceScatter:
		factor = 5
	case op == AllReduce && blackwell:
		factor = 8
	}
	return divup(factor*8, heads)
}

// chunkLoops is calc_chunking on one channel: the chunk the protocol's buffer holds, NVLS and
// Tree LL128 reductions, the grain, then the loops over nBytes.
func chunkLoops(a, p uint8, nBytes, n, heads int64) int64 {
	chunk := buffSize[p] / ncclSteps
	if p == coll.NCCLSimple && a == coll.NCCLRing {
		chunk *= ringChunkStep
	}
	switch p {
	case coll.NCCLLL:
		chunk /= 2
	case coll.NCCLLL128:
		chunk = chunk / 16 * 15
	}
	switch {
	case a == coll.NCCLNVLS:
		chunk = min(chunk, nvlsChunk)
		if nBytes < 64*heads*chunk && chunk > 65536 {
			chunk = 65536
		}
		if nBytes < 8*heads*chunk && chunk > 32768 {
			chunk = 32768
		}
		if nBytes < 2*heads*chunk && chunk > 16384 {
			chunk = 16384
		}
	case a == coll.NCCLTree && p == coll.NCCLLL128: // q < (1 + n/10) 64/n, in integers
		for 10*n*(nBytes/chunk) < 64*(10+n) && chunk > 131072 {
			chunk /= 2
		}
		for 10*n*(nBytes/chunk) < 16*(10+n) && chunk > 32768 {
			chunk /= 2
		}
	}
	chunk = chunk / grain[p] * grain[p]
	perLoop := n
	switch a {
	case coll.NCCLNVLS:
		perLoop = heads
	case coll.NCCLTree:
		perLoop = 1
	}
	if nBytes == 0 {
		return 0
	}
	return divup(nBytes, perLoop*chunk)
}

// Rule is the NCCL rule for a collective problem (coll's Shape convention): all-gather when
// coll.FlagAllGather, reduce-scatter when coll.FlagReduceScatter (both is refused), else all-reduce; captured when motifs.FlagGraph. The graph search is that of
// the row's HGX node, sm_90 or sm_10x; a row of another architecture or a group across nodes is refused.
func Rule(q *dispatch.Query, env dispatch.Env) (dispatch.KernelChoice, error) {
	return RuleAt(nccl.Version2307)(q, env)
}

// RuleAt is Rule with NCCL's tuner at version v.
func RuleAt(v string) rules.Rule {
	return RuleIn(Env{Version: v, NVLS: true})
}

// RuleIn is Rule in the process's NCCL environment e.
func RuleIn(e Env) rules.Rule {
	return func(q *dispatch.Query, _ dispatch.Env) (dispatch.KernelChoice, error) {
		return rule(e, q)
	}
}

func rule(e Env, q *dispatch.Query) (dispatch.KernelChoice, error) {
	s := &q.Desc.Shape
	if q.Desc.Kind != dispatch.ProblemCollective {
		return dispatch.KernelChoice{}, fmt.Errorf("layer 4 (ncclsel): problem kind %d is no collective", q.Desc.Kind)
	}
	if !strings.HasPrefix(q.Row.Arch, "sm_90") && !strings.HasPrefix(q.Row.Arch, "sm_10") || s.Coll.CrossesNodes {
		return dispatch.KernelChoice{}, fmt.Errorf("layer 4 (ncclsel): only one sm_90 or sm_10x NVSwitch node is modelled (row %s, crosses nodes %v)", q.Row.Arch, s.Coll.CrossesNodes)
	}
	if e.CompCap = 90; strings.HasPrefix(q.Row.Arch, "sm_10") {
		e.CompCap = 100
	}
	op := AllReduce
	switch s.Flags & (coll.FlagAllGather | coll.FlagReduceScatter) {
	case coll.FlagAllGather:
		op = AllGather
	case coll.FlagReduceScatter:
		op = ReduceScatter
	case coll.FlagAllGather | coll.FlagReduceScatter:
		return dispatch.KernelChoice{}, fmt.Errorf("layer 4 (ncclsel): all-gather and reduce-scatter flags both set")
	}
	c, err := ChooseIn(e, op, int(s.Coll.Group), s.Coll.Bytes, s.Flags&motifs.FlagGraph != 0)
	if err != nil {
		return dispatch.KernelChoice{}, fmt.Errorf("layer 4: %w", err)
	}
	inst, err := c.Instance()
	if err != nil {
		return dispatch.KernelChoice{}, fmt.Errorf("layer 4: %w", err)
	}
	return dispatch.NewKernelChoice(inst), nil
}

// Set is the NCCL rules: NCCL's collective kernel row.
func Set() rules.Set {
	return rules.Set{ByRow: map[rules.RowKey]rules.Rule{{Library: "nccl", Variant: "ncclDevKernel"}: Rule}}
}

// SetAt is Set with NCCL's tuner at version v.
func SetAt(v string) rules.Set {
	return SetIn(Env{Version: v, NVLS: true})
}

// SetIn is Set in the process's NCCL environment e.
func SetIn(e Env) rules.Set {
	return rules.Set{ByRow: map[rules.RowKey]rules.Rule{{Library: "nccl", Variant: "ncclDevKernel"}: RuleIn(e)}}
}
