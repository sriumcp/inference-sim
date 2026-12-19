package nccl

import (
	"errors"
	"fmt"
	"math"
)

// ErrNoTunerModel is returned for a collective NCCL does not select with
// its tuner (AllToAll: lowered to send/recv, src/enqueue.cc:3070-3083@v2.30.7-1).
var ErrNoTunerModel = errors.New("nccl: collective has no tuner model in NCCL 2.30.7")

// ErrInvalidInput wraps every validation failure.
var ErrInvalidInput = errors.New("nccl: invalid input")

// ErrNoAlgorithm mirrors topoGetAlgoInfo's "No algorithm/protocol available"
// (src/enqueue.cc:2052-2065@v2.30.7-1).
var ErrNoAlgorithm = errors.New("nccl: no algorithm/protocol available")

func invalid(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrInvalidInput, fmt.Sprintf(format, args...))
}

// Select returns the algorithm and protocol NCCL 2.30.7's default tuner
// picks for one collective call, with NCCL's internal time estimate,
// the channel/warp counts, the full cost table and the source lines used.
func Select(in Input) (Choice, error) {
	if err := validateCall(in); err != nil {
		return Choice{}, err
	}
	// taskAppend: empty collectives are discarded, src/enqueue.cc:3024@v2.30.7-1.
	if in.Bytes == 0 {
		return Choice{Algorithm: AlgoNone, Protocol: ProtoNone, NoOp: true,
			Citations: []string{cite("src/enqueue.cc:3023-3024")}}, nil
	}
	// FP8 reductions need sm_90, src/enqueue.cc:3026-3031@v2.30.7-1.
	if in.DataType.isFP8() && in.Topology.CompCap < 90 && in.Op != AllGather && in.Op != Broadcast {
		return Choice{}, invalid("FP8 reduction support begins with sm90 (enqueue.cc:3026-3031)")
	}
	// One rank: ncclLaunchOneRank, no selection, src/enqueue.cc:3039-3041@v2.30.7-1.
	if in.NRanks == 1 {
		return Choice{Algorithm: AlgoNone, Protocol: ProtoNone, OneRank: true,
			Citations: []string{cite("src/enqueue.cc:3039-3041")}}, nil
	}
	if err := validateTopology(in.Topology); err != nil {
		return Choice{}, err
	}

	m := tuneModel(in.Topology)
	coll := in.Op.ncclFunc()
	// nBytes = elementSize * ncclFuncMaxSendRecvCount, src/enqueue.cc:2126-2127,
	// src/include/enqueue.h:39-41@v2.30.7-1.
	nBytes := in.Bytes
	if in.Op == AllGather || in.Op == ReduceScatter {
		nBytes = in.Bytes * int64(in.NRanks)
	}
	table := m.costTable(in, coll, nBytes)

	ch := Choice{Algorithm: AlgoNone, Protocol: ProtoNone}
	for a := Algorithm(0); a < numAlgos; a++ {
		for p := Protocol(0); p < numProtos; p++ {
			v := table[a][p]
			ch.Candidates = append(ch.Candidates, Candidate{
				Algorithm: a, Protocol: p,
				Enabled:             v != algoProtoIgnore && v >= 0,
				NCCLEstimatedTimeUs: float64(v),
				BusBwGBs:            float64(m.bandwidths[coll][a][p]),
				LatencyUs:           float64(m.latencies[coll][a][p]),
			})
		}
	}

	var minTime float32
	ch.Algorithm, ch.Protocol, minTime = argmin(&table)
	if ch.Algorithm == AlgoNone || ch.Protocol == ProtoNone { // enqueue.cc:2052-2065
		return Choice{}, fmt.Errorf("%w for %s", ErrNoAlgorithm, in.Op)
	}
	ch.NCCLEstimatedTimeUs = float64(minTime) // enqueue.cc:2048,2067
	ch.NChannels, ch.NWarps = m.channelsAndWarps(ch.Algorithm, ch.Protocol, nBytes)
	ch.Citations = citationsFor(ch.Algorithm, ch.Protocol, in)
	return ch, nil
}

// argmin ports the selection loop of topoGetAlgoInfo,
// src/enqueue.cc:2032-2044@v2.30.7-1: strict '<' over algorithm then
// protocol, so ties go to the lower (algorithm, protocol) index; cells at
// NCCL_ALGO_PROTO_IGNORE or negative are skipped.
func argmin(table *[numAlgos][numProtos]float32) (Algorithm, Protocol, float32) {
	minTime := float32(math.MaxFloat32) // FLT_MAX, enqueue.cc:2032
	algo, proto := AlgoNone, ProtoNone  // enqueue.cc:2033-2034
	for a := Algorithm(0); a < numAlgos; a++ {
		for p := Protocol(0); p < numProtos; p++ {
			if table[a][p] == algoProtoIgnore { // enqueue.cc:2037
				continue
			}
			if table[a][p] >= 0.0 && table[a][p] < minTime { // enqueue.cc:2038-2042
				algo, proto, minTime = a, p, table[a][p]
			}
		}
	}
	return algo, proto, minTime
}

// costTable ports updateCollCostTable, src/enqueue.cc:1989-2026@v2.30.7-1,
// for nRanks > 1 with collNetSupport = 0 (enqueue.cc:1966) and numPipeOps = 1.
func (m *model) costTable(in Input, coll int, nBytes int64) [numAlgos][numProtos]float32 {
	var table [numAlgos][numProtos]float32
	for a := range table { // initCollCostTable, enqueue.cc:1979-1986
		for p := range table[a] {
			table[a][p] = algoProtoIgnore
		}
	}
	dop := toDevRedOp(in.RedOp, in.DataType)
	// nvlsSupport for this call, src/enqueue.cc:425-426@v2.30.7-1.
	nvlsSupport := in.Topology.NVLSSupport && (nvlsSupported(dop, in.DataType) || in.Op == AllGather)
	for a := Algorithm(0); a < numAlgos; a++ {
		if a == AlgoCollNetDirect || a == AlgoCollNetChain { // enqueue.cc:1999 (collNetSupport != 1)
			continue
		}
		if (a == AlgoNVLS || a == AlgoNVLSTree) &&
			(!nvlsSupport || (in.Op != AllReduce && in.Topology.RanksPerNode > maxNVLSArity)) { // enqueue.cc:2004-2007
			continue
		}
		if a == AlgoNVLS && m.nNodes > 1 { // enqueue.cc:2008 (collNetSupport != 1)
			continue
		}
		if a == AlgoPAT && in.Op == ReduceScatter && (dop == devPreMulSum || dop == devSumPostDiv) { // enqueue.cc:2010-2012
			continue
		}
		for p := Protocol(0); p < numProtos; p++ {
			table[a][p] = m.algoTime(coll, a, p, nBytes)              // enqueue.cc:2014
			if in.DataType.isFP8() && a == AlgoRing && m.nRanks > 8 { // enqueue.cc:2017-2020
				table[a][p] *= 1024.0
			}
		}
	}
	return table
}

// nvlsSupported ports ncclNvlsSupported, src/include/device.h:587-602@v2.30.7-1.
func nvlsSupported(op devRedOp, d DataType) bool {
	switch d {
	case Int32, Uint32, Int64, Uint64, Float16, BFloat16:
		return op == devSum || op == devMinMax
	case Float32, Float64:
		return op == devSum
	}
	return false
}

// channelsAndWarps ports the tail of topoGetAlgoInfo,
// src/enqueue.cc:2070-2115@v2.30.7-1 (CollNet branch not modelled).
func (m *model) channelsAndWarps(a Algorithm, p Protocol, nBytes int64) (int, int) {
	nc, nt := m.channelsThreads(a, p, nBytes)
	if p == ProtoSimple { // enqueue.cc:2106-2110
		if a == AlgoRing {
			nt += warpSize
		}
		if a == AlgoTree {
			nt += 4 * warpSize
		}
	}
	if nt/warpSize < 3 { // enqueue.cc:2111
		nt = 3 * warpSize
	}
	if a == AlgoTree || a == AlgoPAT { // enqueue.cc:2112-2113
		nt = maxNThreads
	}
	return int(nc), int(nt / warpSize) // enqueue.cc:2114-2115
}

// channelsThreads is the size-driven part of topoGetAlgoInfo,
// src/enqueue.cc:2070-2105@v2.30.7-1: start from comm->nChannels and
// maxThreads, then shed channels, then halve threads, while
// nBytes < nc*nt*threadThreshold.
func (m *model) channelsThreads(a Algorithm, p Protocol, nBytes int64) (nc, nt int64) {
	nc = int64(m.t.CommChannels)            // enqueue.cc:2070
	nt = int64(m.maxThreads[a][p])          // enqueue.cc:2071
	thr := m.threadThresholds[a][p]         // enqueue.cc:2072
	if a == AlgoNVLS || a == AlgoNVLSTree { // enqueue.cc:2084-2090 (multi-node NVLS needs CollNet: not reached)
		nc = int64(m.t.NVLSChannels)
	} else { // enqueue.cc:2092-2096
		for nBytes < nc*nt*thr {
			if nc >= 2 {
				nc--
			} else {
				break
			}
		}
	}
	if a != AlgoNVLS && a != AlgoNVLSTree { // enqueue.cc:2099-2105
		for nBytes < nc*nt*thr {
			if nt%128 == 0 {
				nt /= 2
			} else {
				break
			}
		}
	}
	return nc, nt
}

func citationsFor(a Algorithm, p Protocol, in Input) []string {
	c := []string{
		cite("src/enqueue.cc:2126-2127"),    // nBytes
		cite("src/enqueue.cc:1989-2026"),    // cost table
		cite("src/graph/tuning.cc:630-655"), // ncclTopoGetAlgoTime
		cite("src/enqueue.cc:2032-2044"),    // argmin
		cite("src/graph/tuning.cc:306-324"), // base bandwidth
		cite("src/graph/tuning.cc:377-384"), // bus->algo bw, base latency
		cite("src/graph/tuning.cc:498-541"), // algo/proto enable
		cite("src/enqueue.cc:2070-2115"),    // nChannels / nWarps
	}
	switch a {
	case AlgoRing:
		c = append(c, cite("src/graph/tuning.cc:393-413"))
		if p == ProtoLL {
			c = append(c, cite("src/graph/tuning.cc:327"))
		}
		if p == ProtoLL128 {
			c = append(c, cite("src/graph/tuning.cc:328-329"))
		}
		if p == ProtoSimple && in.Op == AllReduce && in.Topology.NNodes > 1 {
			c = append(c, cite("src/graph/tuning.cc:647-650"))
		}
	case AlgoTree:
		c = append(c, cite("src/graph/tuning.cc:330-336"), cite("src/graph/tuning.cc:414-417"),
			cite("src/graph/tuning.cc:623-642"))
	case AlgoNVLS:
		c = append(c, cite("src/graph/tuning.cc:307-323"), cite("src/graph/tuning.cc:424-426"),
			cite("src/enqueue.cc:425-426"), cite("src/include/device.h:587-602"))
	case AlgoNVLSTree:
		c = append(c, cite("src/graph/tuning.cc:307-323"), cite("src/graph/tuning.cc:427-428"),
			cite("src/graph/tuning.cc:643-646"))
	case AlgoPAT:
		c = append(c, cite("src/graph/tuning.cc:216-223"), cite("src/graph/tuning.cc:337"),
			cite("src/graph/tuning.cc:429-434"))
	}
	if p == ProtoLL128 {
		c = append(c, cite("src/graph/tuning.cc:518-536"))
	}
	return c
}

func finitePos(x float64) bool { return x > 0 && !math.IsInf(x, 0) && !math.IsNaN(x) }

// validateCall checks the per-call fields; topology graphs are checked only
// when NCCL would run selection (nRanks > 1, count > 0).
func validateCall(in Input) error {
	switch in.Op {
	case AllReduce, AllGather, ReduceScatter, Broadcast, Reduce:
	case AllToAll:
		return ErrNoTunerModel
	default:
		return invalid("unknown op %d", int(in.Op))
	}
	es := in.DataType.size()
	if es == 0 {
		return invalid("unknown data type %d", int(in.DataType))
	}
	if in.Op.reduces() {
		if in.RedOp < Sum || in.RedOp > Avg {
			return invalid("%s needs a reduction op, got %d", in.Op, int(in.RedOp))
		}
	} else if in.RedOp != RedOpNone {
		return invalid("%s takes no reduction op (NCCL passes ncclSum, collectives.cc:143,193)", in.Op)
	}
	if in.Bytes < 0 {
		return invalid("negative bytes %d", in.Bytes)
	}
	if in.Bytes%es != 0 {
		return invalid("bytes %d not a multiple of the element size %d", in.Bytes, es)
	}
	t := in.Topology
	if t.Version != Version2307 {
		return invalid("NCCL version %q not covered (only %s)", t.Version, Version2307)
	}
	if in.NRanks < 1 {
		return invalid("nRanks %d < 1", in.NRanks)
	}
	if t.NNodes < 1 || t.RanksPerNode < 1 {
		return invalid("nodes %d / ranks per node %d must be >= 1", t.NNodes, t.RanksPerNode)
	}
	if t.NNodes > 1<<20 || t.RanksPerNode > 1<<12 || int64(t.NNodes)*int64(t.RanksPerNode) != int64(in.NRanks) {
		return invalid("nRanks %d != nodes %d x ranks per node %d", in.NRanks, t.NNodes, t.RanksPerNode)
	}
	if in.Bytes > math.MaxInt64/int64(in.NRanks) {
		return invalid("bytes %d x nRanks %d overflows", in.Bytes, in.NRanks)
	}
	// ncclPatEnable requires SM60 (tuning.cc:218); the port covers sm_60 .. sm_1xx.
	if t.CompCap < 60 || t.CompCap > 199 {
		return invalid("compute capability %d outside [60, 199]", t.CompCap)
	}
	return nil
}

func validateGraph(name string, g Graph, maxCh int) error {
	if g.NChannels < 1 || g.NChannels > maxCh {
		return invalid("%s graph nChannels %d outside [1, %d]", name, g.NChannels, maxCh)
	}
	if !finitePos(g.BwIntra) || !finitePos(g.BwInter) || g.BwIntra > 1e6 || g.BwInter > 1e6 {
		return invalid("%s graph bandwidths %g/%g must be finite and > 0", name, g.BwIntra, g.BwInter)
	}
	if g.TypeIntra < PathLOC || g.TypeIntra >= PathDIS || g.TypeInter < PathLOC || g.TypeInter >= PathDIS {
		return invalid("%s graph path types %d/%d outside [LOC, NET]", name, g.TypeIntra, g.TypeInter)
	}
	if g.LatencyInterUs < 0 || math.IsNaN(g.LatencyInterUs) || g.LatencyInterUs > 1e6 {
		return invalid("%s graph latencyInter %g", name, g.LatencyInterUs)
	}
	return nil
}

func validateTopology(t Topology) error {
	if t.CPUArch < CPUArchX86 || t.CPUArch > CPUArchMixed {
		return invalid("unknown CPU arch %d", int(t.CPUArch))
	}
	if t.CPUVendor < CPUVendorIntel || t.CPUVendor > CPUVendorOther {
		return invalid("unknown CPU vendor %d", int(t.CPUVendor))
	}
	if t.TreePattern < TreePatternBalanced || t.TreePattern > TreePatternTree {
		return invalid("unknown tree pattern %d", int(t.TreePattern))
	}
	if t.CommChannels < 1 || t.CommChannels > maxChannels {
		return invalid("comm nChannels %d outside [1, %d]", t.CommChannels, maxChannels)
	}
	// Ring graph search caps at MAXCHANNELS/2 (src/init.cc:1177@v2.30.7-1).
	if err := validateGraph("ring", t.Ring, maxChannels/2); err != nil {
		return err
	}
	if err := validateGraph("tree", t.Tree, maxChannels/2); err != nil {
		return err
	}
	// src/init.cc:1459@v2.30.7-1 forces equal ring/tree channel counts.
	if t.Ring.NChannels != t.Tree.NChannels {
		return invalid("ring (%d) and tree (%d) nChannels differ; NCCL sets both to their min (init.cc:1459)",
			t.Ring.NChannels, t.Tree.NChannels)
	}
	if t.NVLSSupport {
		// NVLS search needs sm_90 (search.cc:1124), NVLS init >= 2 local GPUs
		// (nvls.cc:262), and a graph with channels (init.cc:1453).
		if t.CompCap < 90 {
			return invalid("NVLS support with compute capability %d < 90 (search.cc:1124)", t.CompCap)
		}
		if t.RanksPerNode < 2 {
			return invalid("NVLS support with < 2 local GPUs (nvls.cc:262)")
		}
		if err := validateGraph("nvls", t.NVLS, maxChannels); err != nil {
			return err
		}
		if t.NVLSChannels < 1 || t.NVLSChannels > maxChannels {
			return invalid("nvlsChannels %d outside [1, %d]", t.NVLSChannels, maxChannels)
		}
	} else if t.NVLS != (Graph{}) || t.NVLSChannels != 0 {
		return invalid("NVLS graph/channels given without NVLS support (init.cc:1453 zeroes them)")
	}
	return nil
}
