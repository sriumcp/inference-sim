package nccl

import (
	"math/rand"
	"sort"
)

// Test fixtures. Graph values are hypothetical graph-search outputs chosen
// from NCCL's own search speed arrays (src/graph/search.cc:1050-1065@v2.30.7-1);
// they are not claims about any machine and are not exported presets.

func nvlGraph(nch int, bw float64) Graph {
	return Graph{NChannels: nch, BwIntra: bw, BwInter: bw, TypeIntra: PathNVL, TypeInter: PathPIX, SameChannels: true}
}

// nvswitchNode: one node, 8 GPUs on NVSwitch with NVLS.
func nvswitchNode(cc int) Topology {
	nvlsCh := 16
	if cc >= 100 {
		nvlsCh = 24
	}
	return Topology{Version: Version2307, NNodes: 1, RanksPerNode: 8, CompCap: cc,
		CPUArch: CPUArchX86, CPUVendor: CPUVendorIntel, CommChannels: 32,
		Ring: nvlGraph(16, 40), Tree: nvlGraph(16, 40), TreePattern: TreePatternBalanced,
		NVLSSupport: true, NVLS: nvlGraph(16, 40), NVLSChannels: nvlsCh}
}

// multiNode: n nodes x 8 GPUs, NVLink inside, NIC per GPU behind a PCIe switch.
func multiNode(n, cc int) Topology {
	t := nvswitchNode(cc)
	t.NNodes = n
	for _, g := range []*Graph{&t.Ring, &t.Tree, &t.NVLS} {
		g.BwInter = 24
		g.TypeInter = PathPXB
	}
	if cc >= 100 {
		t.NVLSChannels = 32
	}
	if cc < 90 { // the NVLS search needs sm_90 (search.cc:1124)
		t.NVLSSupport, t.NVLS, t.NVLSChannels = false, Graph{}, 0
	}
	return t
}

// onePerNode: n nodes x 1 GPU (the PAT case).
func onePerNode(n int) Topology {
	g := Graph{NChannels: 2, BwIntra: 24, BwInter: 24, TypeIntra: PathLOC, TypeInter: PathPXB}
	return Topology{Version: Version2307, NNodes: n, RanksPerNode: 1, CompCap: 90,
		CPUArch: CPUArchX86, CPUVendor: CPUVendorAMD, CommChannels: 4,
		Ring: g, Tree: g, TreePattern: TreePatternTree}
}

// pcieNode: one node, 4 GPUs over PCIe host bridge, no NVLink.
func pcieNode() Topology {
	g := Graph{NChannels: 2, BwIntra: 12, BwInter: 12, TypeIntra: PathPHB, TypeInter: PathPIX}
	return Topology{Version: Version2307, NNodes: 1, RanksPerNode: 4, CompCap: 80,
		CPUArch: CPUArchX86, CPUVendor: CPUVendorIntel, CommChannels: 4,
		Ring: g, Tree: g, TreePattern: TreePatternBalanced}
}

type namedTopo struct {
	name string
	t    Topology
}

func fixtures() []namedTopo {
	return []namedTopo{
		{"nvswitch-sm90", nvswitchNode(90)},
		{"nvswitch-sm100", nvswitchNode(100)},
		{"2x8-sm90", multiNode(2, 90)},
		{"4x8-sm90", multiNode(4, 90)},
		{"16x8-sm100", multiNode(16, 100)},
		{"8x1-pat", onePerNode(8)},
		{"pcie-sm80", pcieNode()},
	}
}

func nranks(t Topology) int { return t.NNodes * t.RanksPerNode }

var tunedOps = []Op{AllReduce, AllGather, ReduceScatter, Broadcast, Reduce}

func redOpFor(op Op) RedOp {
	if op.reduces() {
		return Sum
	}
	return RedOpNone
}

func call(op Op, bytes int64, t Topology) Input {
	return Input{Op: op, Bytes: bytes, DataType: BFloat16, RedOp: redOpFor(op), NRanks: nranks(t), Topology: t}
}

// sweep is sorted even byte counts that straddle every power of two from
// 4 B to 16 GiB (so tree-correction bucket edges are hit from both sides).
func sweep() []int64 {
	var s []int64
	for k := 2; k <= 34; k++ {
		p := int64(1) << k
		for _, b := range []int64{p - 2, p, p + 2, p + p/4, p + p/2} {
			if b > 0 {
				s = append(s, b&^1)
			}
		}
	}
	sort.Slice(s, func(i, j int) bool { return s[i] < s[j] })
	return s
}

// randomTopology draws a valid topology over the whole input space the
// port accepts (including unrealistic corners).
func randomTopology(r *rand.Rand) Topology {
	nodes := []int{1, 1, 2, 3, 4, 8, 16, 64}[r.Intn(8)]
	rpn := []int{1, 2, 4, 8, 16}[r.Intn(5)]
	if nodes == 1 && rpn == 1 {
		rpn = 2
	}
	cc := []int{60, 70, 80, 86, 90, 100, 120}[r.Intn(7)]
	speeds := []float64{90, 60, 50, 40, 30, 24, 20, 15, 12, 11, 6, 3, 1.2, 0.24}
	nch := 1 + r.Intn(32)
	g := func(ch int) Graph {
		return Graph{NChannels: ch, BwIntra: speeds[r.Intn(len(speeds))], BwInter: speeds[r.Intn(len(speeds))],
			TypeIntra: PathType(r.Intn(11)), TypeInter: PathType(r.Intn(11)),
			LatencyInterUs: float64(r.Intn(4)) * 0.5, SameChannels: r.Intn(2) == 0}
	}
	t := Topology{Version: Version2307, NNodes: nodes, RanksPerNode: rpn, CompCap: cc,
		CPUArch: CPUArch(1 + r.Intn(4)), CPUVendor: CPUVendor(1 + r.Intn(5)),
		CommChannels: 1 + r.Intn(64), TreePattern: TreePattern(1 + r.Intn(3)),
		Ring: g(nch), Tree: g(nch), NetDeviceOffload: r.Intn(4) == 0}
	if cc >= 90 && rpn >= 2 && r.Intn(2) == 0 {
		t.NVLSSupport = true
		t.NVLS = g(1 + r.Intn(32))
		t.NVLSChannels = 1 + r.Intn(32)
	}
	return t
}

func randomTopologies(n int, seed int64) []Topology {
	r := rand.New(rand.NewSource(seed))
	out := make([]Topology, n)
	for i := range out {
		out[i] = randomTopology(r)
	}
	return out
}

func cell(c Choice, a Algorithm, p Protocol) Candidate {
	return c.Candidates[int(a)*numProtos+int(p)]
}

// sizeCorrected reports whether NCCL applies a size-dependent correction
// to this cell in ncclTopoGetAlgoTime (src/graph/tuning.cc:640-650@v2.30.7-1).
func sizeCorrected(op Op, a Algorithm, p Protocol, t Topology) bool {
	if op != AllReduce {
		return false
	}
	switch {
	case a == AlgoTree:
		return true
	case a == AlgoNVLSTree:
		return t.CompCap >= 100 && t.CPUArch == CPUArchX86
	case a == AlgoRing && p == ProtoSimple:
		return t.NNodes > 1
	}
	return false
}
