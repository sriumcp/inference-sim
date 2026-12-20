package nccl

import (
	"errors"
	"math"
	"testing"
)

// FuzzSelect: no panic on any input; every error is one of the package's
// sentinels; every success obeys the argmin law, the disable rules, the
// channel/warp bounds and, for one larger size, per-cell time monotonicity
// (outside the tree-corrected cells) and the envelope law (non-AllReduce).
func FuzzSelect(f *testing.F) {
	f.Add(uint8(1), int64(1<<20), uint8(10), uint8(1), uint16(1), uint16(8), uint8(90), uint8(1), uint8(1),
		uint8(32), uint8(16), 40.0, 40.0, uint8(1), uint8(4), 0.0, true, uint8(1), true, uint8(16), 40.0, uint8(16), false, uint8(3))
	f.Add(uint8(2), int64(4096), uint8(8), uint8(0), uint16(8), uint16(1), uint8(90), uint8(1), uint8(2),
		uint8(4), uint8(2), 24.0, 24.0, uint8(0), uint8(5), 1.0, false, uint8(3), false, uint8(0), 0.0, uint8(0), false, uint8(2))
	f.Add(uint8(6), int64(0), uint8(0), uint8(9), uint16(0), uint16(0), uint8(0), uint8(0), uint8(0),
		uint8(0), uint8(0), math.NaN(), -1.0, uint8(11), uint8(12), -1.0, false, uint8(0), true, uint8(0), math.Inf(1), uint8(0), true, uint8(0))
	f.Fuzz(func(t *testing.T, op uint8, bytes int64, dt uint8, rop uint8, nodes, rpn uint16, cc uint8,
		arch, vendor, commCh, nch uint8, bwIntra, bwInter float64, tIntra, tInter uint8, latInter float64,
		same bool, pattern uint8, nvls bool, nvlsCh uint8, nvlsBw float64, nvlsGraphCh uint8, offload bool, extra uint8) {
		g := Graph{NChannels: int(nch), BwIntra: bwIntra, BwInter: bwInter, TypeIntra: PathType(tIntra),
			TypeInter: PathType(tInter), LatencyInterUs: latInter, SameChannels: same}
		topo := Topology{Version: Version2307, NNodes: int(nodes), RanksPerNode: int(rpn), CompCap: int(cc),
			CPUArch: CPUArch(arch), CPUVendor: CPUVendor(vendor), CommChannels: int(commCh),
			Ring: g, Tree: g, TreePattern: TreePattern(pattern), NVLSSupport: nvls, NetDeviceOffload: offload}
		if extra%2 == 1 {
			topo.Tree.BwIntra = bwInter // let tree differ from ring
		}
		if nvls {
			topo.NVLS = Graph{NChannels: int(nvlsGraphCh), BwIntra: nvlsBw, BwInter: nvlsBw,
				TypeIntra: PathNVL, TypeInter: PathType(tInter)}
			topo.NVLSChannels = int(nvlsCh)
		}
		in := Input{Op: Op(op % 8), Bytes: bytes, DataType: DataType(dt % 14), RedOp: RedOp(rop % 7),
			NRanks: int(nodes) * int(rpn), Topology: topo}
		c, err := Select(in)
		if err != nil {
			if !errors.Is(err, ErrInvalidInput) && !errors.Is(err, ErrNoTunerModel) && !errors.Is(err, ErrNoAlgorithm) {
				t.Fatalf("unexpected error kind: %v", err)
			}
			return
		}
		if c.NoOp || c.OneRank {
			if c.Algorithm != AlgoNone || c.NoOp == c.OneRank {
				t.Fatalf("short-circuit choice malformed: %+v", c)
			}
			return
		}
		checkChoice(t, in, c)
		// Second size: per-cell time monotone and (non-AllReduce) envelope law.
		if bytes > math.MaxInt64/int64(4*in.NRanks+4) {
			return
		}
		in2 := in
		in2.Bytes = bytes*2 + bytes/2
		in2.Bytes -= in2.Bytes % in.DataType.size()
		c2, err := Select(in2)
		if err != nil {
			t.Fatalf("larger size failed: %v", err)
		}
		checkChoice(t, in2, c2)
		for i, k := range c2.Candidates {
			k1 := c.Candidates[i]
			if k.Enabled != k1.Enabled {
				t.Fatalf("%s/%s enablement depends on size", k.Algorithm, k.Protocol)
			}
			if k.Enabled && !(in.Op == AllReduce && (k.Algorithm == AlgoTree || k.Algorithm == AlgoNVLSTree)) &&
				k.NCCLEstimatedTimeUs < k1.NCCLEstimatedTimeUs {
				t.Fatalf("%s/%s estimate fell %g -> %g", k.Algorithm, k.Protocol, k1.NCCLEstimatedTimeUs, k.NCCLEstimatedTimeUs)
			}
		}
		if in.Op != AllReduce {
			b1 := cell(c, c.Algorithm, c.Protocol).BusBwGBs
			b2 := cell(c2, c2.Algorithm, c2.Protocol).BusBwGBs
			if b2 < b1*(1-1e-6) {
				t.Fatalf("%s: chosen bandwidth fell %g -> %g", in.Op, b1, b2)
			}
		}
	})
}

func checkChoice(t *testing.T, in Input, c Choice) {
	t.Helper()
	topo := in.Topology
	chosen := cell(c, c.Algorithm, c.Protocol)
	if !chosen.Enabled || chosen.NCCLEstimatedTimeUs != c.NCCLEstimatedTimeUs {
		t.Fatalf("chosen cell %+v vs choice %+v", chosen, c)
	}
	if math.IsNaN(c.NCCLEstimatedTimeUs) || math.IsInf(c.NCCLEstimatedTimeUs, 0) || c.NCCLEstimatedTimeUs < 0 {
		t.Fatalf("estimate %g", c.NCCLEstimatedTimeUs)
	}
	for _, k := range c.Candidates {
		if k.Enabled && k.NCCLEstimatedTimeUs < c.NCCLEstimatedTimeUs {
			t.Fatalf("argmin violated: %s/%s %g < %g", k.Algorithm, k.Protocol, k.NCCLEstimatedTimeUs, c.NCCLEstimatedTimeUs)
		}
		if !k.Enabled {
			continue
		}
		a, p := k.Algorithm, k.Protocol
		switch {
		case a == AlgoCollNetDirect || a == AlgoCollNetChain:
			t.Fatal("CollNet enabled")
		case (a == AlgoNVLS || a == AlgoNVLSTree) && (!topo.NVLSSupport || p != ProtoSimple):
			t.Fatalf("%s/%s enabled without NVLS support or off Simple", a, p)
		case a == AlgoNVLS && topo.NNodes > 1:
			t.Fatal("multi-node NVLS without CollNet")
		case a == AlgoNVLSTree && topo.NNodes == 1:
			t.Fatal("single-node NVLSTree")
		case a == AlgoPAT && (topo.RanksPerNode != 1 || topo.NetDeviceOffload || in.Op == AllReduce || p != ProtoSimple):
			t.Fatal("PAT enabled against tuning.cc:216-223,298,302")
		case p == ProtoLL128 && (topo.CompCap < 70 || topo.graphFor(a).TypeIntra > PathNVB):
			t.Fatal("LL128 enabled against tuning.cc:531-534")
		case (in.Op == Broadcast || in.Op == Reduce) && a != AlgoRing:
			t.Fatal("non-ring Broadcast/Reduce")
		case a == AlgoTree && in.Op != AllReduce:
			t.Fatal("Tree for a non-AllReduce")
		}
	}
	if c.NWarps < 3 || c.NWarps > maxNThreads/warpSize || c.NChannels < 1 || c.NChannels > maxChannels {
		t.Fatalf("nChannels %d / nWarps %d out of range", c.NChannels, c.NWarps)
	}
}
