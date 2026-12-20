// Package nccl ports NCCL's open algorithm/protocol selection (the default
// topology tuner, no plugin) to Go, as code analysis of the pinned release.
//
// Source: NVIDIA NCCL, tag v2.30.7-1 (commit
// 73cf112295c33aee2b895f329f592f2a9b4b0f97), files src/graph/tuning.cc
// (ncclTopoTuneModel, ncclTopoGetAlgoTime) and src/enqueue.cc
// (taskAppend, updateCollCostTable, topoGetAlgoInfo). Every constant and
// branch below cites `src/<file>:<line>@v2.30.7-1`.
//
// Version provenance: vLLM 0.35.0 pins torch==2.14.0
// (requirements/cuda.txt:7@3b3ffc97), whose cu132 wheel metadata (sha256
// 589099233eca4436fbf69129041aecce59b1d562fe759ccd7d3e14c42179a5dc)
// requires nvidia-nccl-cu13==2.30.7. SGLang 1.0.0 pins torch==2.14.1
// (python/pyproject.toml:6@c4af57ff), whose cu132 wheel metadata
// (https://download.pytorch.org/whl/cu132/torch-2.14.1%2Bcu132-cp312-cp312-manylinux_2_28_x86_64.whl.metadata,
// sha256 9bb5d2fd8513010ef72c21a24e87b217b9a4b91912b2dd603103985b339fdf25)
// also requires nvidia-nccl-cu13==2.30.7: that is the pip install. SGLang's release image
// reinstalls NCCL 2.31.2 (docker/Dockerfile:23,531-535@c4af57ff), whose tuner is rewritten
// (src/tuning/*, src/enqueue/enqueue.cc ncclGetAlgoInfo). That release is ported beside
// 2.30.7 from tag v2.31.2-1 (commit 7b83616df3ae082a1f32bb74c27458bfe8153a13): Topology.Version
// selects it, and its constants and branches cite `src/<file>:<line>@v2.31.2-1` (see BASIS.md for
// every behavioural difference). Any other version is refused.
//
// The time this package returns is NCCL's internal estimate (the value
// topoGetAlgoInfo stores in ncclSimInfo.estimatedTime, enqueue.cc:2067); it
// is the quantity NCCL ranks candidates by, not a BLIS timing claim.
package nccl

import "fmt"

// Version2307 is the NCCL release pip installs with torch for vLLM 0.35.0 and
// SGLang 1.0.0 (see package doc).
const Version2307 = "2.30.7"

// Version2312 is the NCCL release SGLang 1.0.0's image reinstalls
// (docker/Dockerfile:23,531-535@c4af57ff). These two are the only versions covered.
const Version2312 = "2.31.2"

// tag and tag2312 are appended to every citation of the respective release.
const (
	tag     = "@v2.30.7-1"
	tag2312 = "@v2.31.2-1"
)

func cite(fileLine string) string     { return fileLine + tag }
func cite2312(fileLine string) string { return fileLine + tag2312 }

// Op is an NCCL collective. The zero value is invalid.
type Op int

// Collectives. NCCL's tuner models the first five
// (NCCL_NUM_FUNCTIONS 5, src/include/nccl_common.h:72@v2.30.7-1).
const (
	OpUnset Op = iota
	AllReduce
	AllGather
	ReduceScatter
	Broadcast
	Reduce
	// AllToAll has no tuner model: ncclFuncAlltoAll = 8 lies outside
	// NCCL_NUM_FUNCTIONS (src/include/nccl_common.h:72,82@v2.30.7-1) and
	// taskAppend lowers it to per-peer send/recv (src/enqueue.cc:3070-3083@v2.30.7-1).
	// Select returns ErrNoTunerModel for it.
	AllToAll
)

func (o Op) String() string {
	switch o {
	case AllReduce:
		return "AllReduce"
	case AllGather:
		return "AllGather"
	case ReduceScatter:
		return "ReduceScatter"
	case Broadcast:
		return "Broadcast"
	case Reduce:
		return "Reduce"
	case AllToAll:
		return "AllToAll"
	}
	return fmt.Sprintf("Op(%d)", int(o))
}

// ncclFunc index (src/include/nccl_common.h:74-78@v2.30.7-1).
const (
	funcBroadcast     = 0
	funcReduce        = 1
	funcAllGather     = 2
	funcReduceScatter = 3
	funcAllReduce     = 4
	numFuncs          = 5 // nccl_common.h:72
)

func (o Op) ncclFunc() int {
	switch o {
	case Broadcast:
		return funcBroadcast
	case Reduce:
		return funcReduce
	case AllGather:
		return funcAllGather
	case ReduceScatter:
		return funcReduceScatter
	case AllReduce:
		return funcAllReduce
	}
	return -1
}

func (o Op) reduces() bool { return o == AllReduce || o == ReduceScatter || o == Reduce }

// Algorithm values equal NCCL's indices
// (src/include/plugin/nccl_tuner.h:27-34@v2.30.7-1); the index order is
// the argmin tie-break order (src/enqueue.cc:2035-2041@v2.30.7-1).
type Algorithm int

// Algorithms.
const (
	AlgoNone          Algorithm = -1 // NCCL_ALGO_UNDEF
	AlgoTree          Algorithm = 0
	AlgoRing          Algorithm = 1
	AlgoCollNetDirect Algorithm = 2
	AlgoCollNetChain  Algorithm = 3
	AlgoNVLS          Algorithm = 4
	AlgoNVLSTree      Algorithm = 5
	AlgoPAT           Algorithm = 6
	numAlgos                    = 7 // NCCL_NUM_ALGORITHMS_V5, tuner_v5.h:19
)

func (a Algorithm) String() string {
	switch a {
	case AlgoNone:
		return "None"
	case AlgoTree:
		return "Tree"
	case AlgoRing:
		return "Ring"
	case AlgoCollNetDirect:
		return "CollNetDirect"
	case AlgoCollNetChain:
		return "CollNetChain"
	case AlgoNVLS:
		return "NVLS"
	case AlgoNVLSTree:
		return "NVLSTree"
	case AlgoPAT:
		return "PAT"
	}
	return fmt.Sprintf("Algorithm(%d)", int(a))
}

// Protocol values equal NCCL's indices
// (src/include/plugin/nccl_tuner.h:37-40@v2.30.7-1).
type Protocol int

// Protocols.
const (
	ProtoNone   Protocol = -1 // NCCL_PROTO_UNDEF
	ProtoLL     Protocol = 0
	ProtoLL128  Protocol = 1
	ProtoSimple Protocol = 2
	numProtos            = 3 // NCCL_NUM_PROTOCOLS_V5, tuner_v5.h:20
)

func (p Protocol) String() string {
	switch p {
	case ProtoNone:
		return "None"
	case ProtoLL:
		return "LL"
	case ProtoLL128:
		return "LL128"
	case ProtoSimple:
		return "Simple"
	}
	return fmt.Sprintf("Protocol(%d)", int(p))
}

// DataType is an NCCL element type. The zero value is invalid.
type DataType int

// Data types (ncclDataType_t, src/nccl.h.in:382-393@v2.30.7-1).
const (
	DataTypeUnset DataType = iota
	Int8
	Uint8
	Int32
	Uint32
	Int64
	Uint64
	Float16
	Float32
	Float64
	BFloat16
	Float8E4M3
	Float8E5M2
)

// size is ncclTypeSize (src/include/collectives.h:44-65@v2.30.7-1); 0 = invalid.
func (d DataType) size() int64 {
	switch d {
	case Int8, Uint8, Float8E4M3, Float8E5M2:
		return 1
	case Float16, BFloat16:
		return 2
	case Int32, Uint32, Float32:
		return 4
	case Int64, Uint64, Float64:
		return 8
	}
	return 0
}

func (d DataType) isFP8() bool { return d == Float8E4M3 || d == Float8E5M2 }

func (d DataType) isInt() bool {
	switch d {
	case Int8, Uint8, Int32, Uint32, Int64, Uint64:
		return true
	}
	return false
}

// RedOp is the reduction operator of a reducing collective. It must be
// RedOpNone for AllGather and Broadcast (NCCL passes ncclSum internally,
// src/collectives.cc:143,193@v2.30.7-1) and set for the others.
type RedOp int

// Reduction operators (ncclRedOp_t).
const (
	RedOpNone RedOp = iota
	Sum
	Prod
	Min
	Max
	Avg
)

// devRedOp classes used by the selection rules (hostToDevRedOp,
// src/enqueue.cc:2508-2570@v2.30.7-1).
type devRedOp int

const (
	devSum devRedOp = iota
	devProd
	devMinMax
	devPreMulSum
	devSumPostDiv
)

func toDevRedOp(op RedOp, d DataType) devRedOp {
	switch op {
	case Prod:
		return devProd // enqueue.cc:2512-2513
	case Min, Max:
		return devMinMax // enqueue.cc:2515-2517
	case Avg:
		if d.isInt() {
			return devSumPostDiv // enqueue.cc:2527-2536
		}
		return devPreMulSum // enqueue.cc:2540-2565
	}
	return devSum // enqueue.cc:2509-2510; also AllGather/Broadcast (collectives.cc:143,193)
}

// PathType is NCCL's topology path class (src/include/graph.h:117-154@v2.30.7-1).
type PathType int

// Path types.
const (
	PathLOC PathType = 0
	PathNVL PathType = 1
	PathNVB PathType = 2
	PathC2C PathType = 3
	PathPIX PathType = 4
	PathPXB PathType = 5
	PathP2C PathType = 6
	PathPXN PathType = 7
	PathPHB PathType = 8
	PathSYS PathType = 9
	PathNET PathType = 10
	PathDIS PathType = 11
)

// CPUArch is NCCL's CPU architecture class (src/include/graph.h:78-81@v2.30.7-1).
// The zero value is invalid.
type CPUArch int

// CPU architectures.
const (
	CPUArchUnset CPUArch = 0
	CPUArchX86   CPUArch = 1
	CPUArchPower CPUArch = 2
	CPUArchARM   CPUArch = 3
	CPUArchMixed CPUArch = 4
)

// CPUVendor is NCCL's CPU vendor class (src/include/graph.h:82-85@v2.30.7-1).
// CPUVendorOther covers a vendor NCCL does not name (e.g. on ARM). The zero
// value is invalid.
type CPUVendor int

// CPU vendors.
const (
	CPUVendorUnset   CPUVendor = 0
	CPUVendorIntel   CPUVendor = 1
	CPUVendorAMD     CPUVendor = 2
	CPUVendorZhaoxin CPUVendor = 3
	CPUVendorMixed   CPUVendor = 4
	CPUVendorOther   CPUVendor = 5
)

// TreePattern is the tree graph's search pattern
// (src/include/graph.h:160-166@v2.30.7-1); comm->maxTreePattern is its max
// over ranks (src/init.cc:1447@v2.30.7-1). The zero value is invalid.
type TreePattern int

// Tree patterns.
const (
	TreePatternUnset    TreePattern = 0
	TreePatternBalanced TreePattern = 1
	TreePatternSplit    TreePattern = 2
	TreePatternTree     TreePattern = 3
)

// Graph is one ncclTopoGraph after the cross-rank min/max reduction of
// src/init.cc:1435-1446@v2.30.7-1. NCCL measures these at init with the
// graph search ncclTopoCompute (src/graph/search.cc:1074-1300@v2.30.7-1),
// so they are inputs here, not constants. Bandwidths are GB/s per channel
// as NCCL stores them (float); LatencyInterUs is the NIC latency the search
// copies from the net properties (search.cc:745).
type Graph struct {
	NChannels      int
	BwIntra        float64
	BwInter        float64
	TypeIntra      PathType
	TypeInter      PathType
	LatencyInterUs float64
	SameChannels   bool
}

// Topology is everything ncclTopoTuneModel and topoGetAlgoInfo read from
// the communicator. Ranks are homogeneous: every node has RanksPerNode
// GPUs of one compute capability (minCompCap == maxCompCap).
type Topology struct {
	Version      string // Version2307 or Version2312; anything else is an error
	NNodes       int    // comm->nNodes
	RanksPerNode int    // comm->localRanks == comm->maxLocalRanks
	CompCap      int    // e.g. 90 (sm_90, H100/H200), 100 (sm_100, B200)
	CPUArch      CPUArch
	CPUVendor    CPUVendor

	// CommChannels is comm->nChannels after ncclTopoPostset
	// (src/graph/connect.cc:460-505@v2.30.7-1, typically 2x the ring graph's
	// channels, clamped by NCCL_MIN/MAX_NCHANNELS and the CTA config).
	CommChannels int

	// Ring, Tree, NVLS are graphs[RING], graphs[TREE] (also used for PAT)
	// and graphs[NVLS] (also used for NVLS_TREE)
	// (src/init.cc:980-981@v2.30.7-1). Ring and Tree have equal NChannels
	// (src/init.cc:1459@v2.30.7-1).
	Ring, Tree, NVLS Graph
	TreePattern      TreePattern

	// NVLSSupport is comm->nvlsSupport: NVLS_ENABLE (default 2) with
	// CU_DEVICE_ATTRIBUTE_MULTICAST_SUPPORTED and >= 2 local GPUs
	// (src/transport/nvls.cc:262-276@v2.30.7-1), cleared when the NVLS graph
	// found no channels (src/init.cc:1453@v2.30.7-1; the NVLS search needs an
	// NVSwitch and sm_90+, src/graph/search.cc:1124@v2.30.7-1).
	NVLSSupport bool
	// NVLSChannels is comm->nvlsChannels (ncclNvlsTuning,
	// src/transport/nvls.cc:202-238@v2.30.7-1: 16 on sm_90, 24 on sm_100
	// single node, 32 on sm_100 multi-node, before CTA clamps).
	NVLSChannels int
	// NetDeviceOffload is comm->netDeviceType != NCCL_NET_DEVICE_HOST
	// (IB and socket transports report HOST, src/transport/net_ib/init.cc:562@v2.30.7-1).
	NetDeviceOffload bool
	// MinNetBwGBs is comm->minNetBw: the smallest bandwidth (GB/s) of any network
	// device local to a rank, reduced over ranks (src/init.cc:1522,1539@v2.31.2-1).
	// Only Version2312 reads it, in the NVLSTree size correction on ARM
	// (src/tuning/nvls.cc:159-165@v2.31.2-1); 2.30.7 ignores it. Zero is allowed.
	MinNetBwGBs float64
}

// Input is one collective call.
type Input struct {
	Op Op
	// Bytes is count*sizeof(DataType) as passed to the NCCL API: the
	// per-rank send count for AllGather and recv count for ReduceScatter
	// (src/collectives.cc:141,247@v2.30.7-1). NCCL sizes the model on
	// ncclFuncMaxSendRecvCount (src/include/enqueue.h:39-41@v2.30.7-1).
	Bytes    int64
	DataType DataType
	RedOp    RedOp
	NRanks   int // must equal NNodes*RanksPerNode
	Topology Topology
}

// Candidate is one (algorithm, protocol) cell of NCCL's cost table
// (collCostTable, src/enqueue.cc:1989-2026@v2.30.7-1).
type Candidate struct {
	Algorithm Algorithm
	Protocol  Protocol
	// Enabled is false when NCCL leaves the cell at NCCL_ALGO_PROTO_IGNORE
	// or the model returns a negative time (bandwidth 0).
	Enabled bool
	// NCCLEstimatedTimeUs is NCCL's internal estimate for this cell
	// (ncclTopoGetAlgoTime, src/graph/tuning.cc:630-655@v2.30.7-1), with the
	// fp8 penalty of enqueue.cc:2017-2020. Meaningful only when Enabled.
	NCCLEstimatedTimeUs float64
	// BusBwGBs and LatencyUs are comm->bandwidths / comm->latencies for this
	// cell before the per-size corrections of ncclTopoGetAlgoTime.
	BusBwGBs  float64
	LatencyUs float64
}

// Choice is NCCL's selection for one call.
type Choice struct {
	Algorithm Algorithm
	Protocol  Protocol
	// NCCLEstimatedTimeUs is NCCL's internal estimate of the chosen cell
	// (minTime, src/enqueue.cc:2048,2067@v2.30.7-1). Not a BLIS timing claim.
	NCCLEstimatedTimeUs float64
	// NChannels and NWarps are info->nMaxChannels / info->nWarps
	// (src/enqueue.cc:2070-2115@v2.30.7-1).
	NChannels int
	NWarps    int
	// NoOp: count == 0, NCCL discards the call (src/enqueue.cc:3024@v2.30.7-1).
	NoOp bool
	// OneRank: nRanks == 1, NCCL launches a one-rank copy/reduction and runs
	// no selection (src/enqueue.cc:3039-3041@v2.30.7-1).
	OneRank    bool
	Candidates []Candidate
	Citations  []string
}
