package nccl

import (
	"errors"
	"math"
	"strings"
	"testing"
)

func mustSelect(t *testing.T, in Input) Choice {
	t.Helper()
	c, err := Select(in)
	if err != nil {
		t.Fatalf("Select(%s, %d B): %v", in.Op, in.Bytes, err)
	}
	return c
}

// Law (argmin, src/enqueue.cc:2032-2044): the chosen cell is enabled, has
// the minimum estimate among enabled cells, ties go to the lowest
// (algorithm, protocol) index, and the reported estimate is that cell's.
func TestSelect_ArgminOverEnabledCandidates(t *testing.T) {
	topos := append(randomTopologies(400, 1), func() []Topology {
		var ts []Topology
		for _, f := range fixtures() {
			ts = append(ts, f.t)
		}
		return ts
	}()...)
	for _, topo := range topos {
		for _, op := range tunedOps {
			for _, b := range []int64{4, 4096, 1 << 20, 1 << 27} {
				c := mustSelect(t, call(op, b, topo))
				chosen := cell(c, c.Algorithm, c.Protocol)
				if !chosen.Enabled {
					t.Fatalf("%s %d B: chose disabled %s/%s", op, b, c.Algorithm, c.Protocol)
				}
				if c.NCCLEstimatedTimeUs != chosen.NCCLEstimatedTimeUs {
					t.Fatalf("estimate %g != chosen cell %g", c.NCCLEstimatedTimeUs, chosen.NCCLEstimatedTimeUs)
				}
				for _, k := range c.Candidates {
					if !k.Enabled {
						continue
					}
					idx := int(k.Algorithm)*numProtos + int(k.Protocol)
					cidx := int(c.Algorithm)*numProtos + int(c.Protocol)
					if k.NCCLEstimatedTimeUs < chosen.NCCLEstimatedTimeUs ||
						(k.NCCLEstimatedTimeUs == chosen.NCCLEstimatedTimeUs && idx < cidx) {
						t.Fatalf("%s %d B: %s/%s (%g) beats chosen %s/%s (%g)", op, b,
							k.Algorithm, k.Protocol, k.NCCLEstimatedTimeUs, c.Algorithm, c.Protocol, chosen.NCCLEstimatedTimeUs)
					}
				}
			}
		}
	}
}

// Law (ncclTopoGetAlgoTime, tuning.cc:653): an uncorrected cell's estimate
// is latency + bytes/(1000*bandwidth).
func TestSelect_EstimateIsLatencyPlusBytesOverBandwidth(t *testing.T) {
	for _, f := range fixtures() {
		for _, op := range tunedOps {
			b := int64(3 << 20)
			c := mustSelect(t, call(op, b, f.t))
			nBytes := float64(b)
			if op == AllGather || op == ReduceScatter {
				nBytes *= float64(nranks(f.t))
			}
			for _, k := range c.Candidates {
				if !k.Enabled || sizeCorrected(op, k.Algorithm, k.Protocol, f.t) {
					continue
				}
				want := k.LatencyUs + nBytes/(1000*k.BusBwGBs)
				if math.Abs(k.NCCLEstimatedTimeUs-want) > 1e-4*want {
					t.Errorf("%s %s %s/%s: estimate %g, lat+bytes/bw %g", f.name, op, k.Algorithm, k.Protocol, k.NCCLEstimatedTimeUs, want)
				}
			}
		}
	}
}

// Law: each cell's estimate is non-decreasing in bytes, except where NCCL's
// own model applies the per-size tree correction table (Tree AllReduce;
// NVLSTree AllReduce on sm_100+/x86, tuning.cc:640-646), which can lower
// the estimate at a power-of-two bucket edge. The ring plateau
// (tuning.cc:647-650) only raises it.
func TestSelect_CellTimeNonDecreasingInBytes(t *testing.T) {
	sizes := sweep()
	for _, topo := range randomTopologies(300, 2) {
		for _, op := range tunedOps {
			var prev []Candidate
			for _, b := range sizes {
				c := mustSelect(t, call(op, b, topo))
				for i, k := range c.Candidates {
					if prev != nil && k.Enabled && prev[i].Enabled &&
						!(op == AllReduce && (k.Algorithm == AlgoTree || k.Algorithm == AlgoNVLSTree)) &&
						k.NCCLEstimatedTimeUs < prev[i].NCCLEstimatedTimeUs {
						t.Fatalf("%s %s/%s: estimate fell %g -> %g at %d B", op, k.Algorithm, k.Protocol,
							prev[i].NCCLEstimatedTimeUs, k.NCCLEstimatedTimeUs, b)
					}
				}
				prev = c.Candidates
			}
		}
	}
}

// The exception above is real NCCL behaviour, not a port artefact: Tree
// AllReduce's estimate drops across a correction-table bucket edge.
func TestSelect_TreeCorrectionMakesTreeAllReduceNonMonotone(t *testing.T) {
	topo := multiNode(4, 90)
	fell := false
	sizes := sweep()
	for i := 1; i < len(sizes); i++ {
		a := cell(mustSelect(t, call(AllReduce, sizes[i-1], topo)), AlgoTree, ProtoSimple)
		b := cell(mustSelect(t, call(AllReduce, sizes[i], topo)), AlgoTree, ProtoSimple)
		if a.Enabled && b.Enabled && b.NCCLEstimatedTimeUs < a.NCCLEstimatedTimeUs {
			fell = true
		}
	}
	if !fell {
		t.Fatal("expected the tree correction factors (tuning.cc:623-642) to lower Tree/Simple AllReduce at some bucket edge")
	}
}

// Law (lower envelope of affine costs): for collectives with no size
// correction (all but AllReduce), the chosen cell's bandwidth is
// non-decreasing in bytes; so, within any one algorithm, the protocol
// never regresses Simple -> LL128/LL or LL128 -> LL.
func TestSelect_EnvelopeAndPerAlgorithmProtocolMonotone(t *testing.T) {
	sizes := sweep()
	topos := randomTopologies(400, 3)
	for _, f := range fixtures() {
		topos = append(topos, f.t)
	}
	for _, topo := range topos {
		for _, op := range []Op{AllGather, ReduceScatter, Broadcast, Reduce} {
			prevBw := -1.0
			var best [numAlgos]Protocol
			for _, b := range sizes {
				c := mustSelect(t, call(op, b, topo))
				bw := cell(c, c.Algorithm, c.Protocol).BusBwGBs
				// Allow float32 rounding at an exact tie between lines.
				if bw < prevBw*(1-1e-6) {
					t.Fatalf("%s: chosen bandwidth fell %g -> %g at %d B (%s/%s)", op, prevBw, bw, b, c.Algorithm, c.Protocol)
				}
				prevBw = bw
				for a := Algorithm(0); a < numAlgos; a++ {
					bp, bt := ProtoNone, math.Inf(1)
					for p := Protocol(0); p < numProtos; p++ {
						if k := cell(c, a, p); k.Enabled && k.NCCLEstimatedTimeUs < bt {
							bp, bt = p, k.NCCLEstimatedTimeUs
						}
					}
					if bp == ProtoNone {
						continue
					}
					if bp < best[a] {
						t.Fatalf("%s %s: protocol regressed %s -> %s at %d B", op, a, best[a], bp, b)
					}
					best[a] = bp
				}
			}
		}
	}
}

// Law: when Ring is the only algorithm (Broadcast/Reduce always; AllGather
// and ReduceScatter without PAT or NVLS), the selected protocol itself never
// regresses as bytes grow.
func TestSelect_GlobalProtocolMonotoneWhenRingOnly(t *testing.T) {
	sizes := sweep()
	for _, topo := range randomTopologies(400, 4) {
		ringOnlyAGRS := !topo.NVLSSupport && (topo.NNodes != nranks(topo) || topo.NetDeviceOffload)
		for _, op := range tunedOps {
			if op == AllReduce || ((op == AllGather || op == ReduceScatter) && !ringOnlyAGRS) {
				continue
			}
			prev := ProtoNone
			for _, b := range sizes {
				c := mustSelect(t, call(op, b, topo))
				if c.Algorithm != AlgoRing {
					t.Fatalf("%s chose %s, want Ring only", op, c.Algorithm)
				}
				if c.Protocol < prev {
					t.Fatalf("%s: protocol regressed %s -> %s at %d B", op, prev, c.Protocol, b)
				}
				prev = c.Protocol
			}
		}
	}
}

// Law: beyond the crossover implied by a cell pair's own latency and
// bandwidth, the lower-bandwidth protocol of an algorithm is never chosen
// (LL vs Simple and LL128 vs Simple, uncorrected cells).
func TestSelect_NoLLBeyondCrossover(t *testing.T) {
	sizes := sweep()
	for _, topo := range randomTopologies(300, 5) {
		for _, op := range tunedOps {
			for _, b := range sizes {
				c := mustSelect(t, call(op, b, topo))
				if c.Protocol == ProtoSimple || sizeCorrected(op, c.Algorithm, c.Protocol, topo) ||
					sizeCorrected(op, c.Algorithm, ProtoSimple, topo) {
					continue
				}
				lo, s := cell(c, c.Algorithm, c.Protocol), cell(c, c.Algorithm, ProtoSimple)
				if !s.Enabled || lo.BusBwGBs >= s.BusBwGBs {
					continue
				}
				// t_lo(n) - t_s(n) = dLat + n/1000*(1/bwLo - 1/bwS); zero at n*.
				nStar := 1000 * (s.LatencyUs - lo.LatencyUs) / (1/lo.BusBwGBs - 1/s.BusBwGBs)
				nBytes := float64(b)
				if op == AllGather || op == ReduceScatter {
					nBytes *= float64(nranks(topo))
				}
				if nBytes > nStar*1.001+64 {
					t.Fatalf("%s: chose %s/%s at %g B, past its crossover with Simple at %g B",
						op, c.Algorithm, c.Protocol, nBytes, nStar)
				}
			}
		}
	}
}

// NCCL's own model breaks the naive "protocol never regresses" law in three
// places; these pin them as NCCL behaviour the port must reproduce.
func TestSelect_KnownProtocolRegressionsInNCCLModel(t *testing.T) {
	seq := func(op Op, topo Topology) []Choice {
		var out []Choice
		for _, b := range sweep() {
			out = append(out, mustSelect(t, call(op, b, topo)))
		}
		return out
	}
	regressed := func(cs []Choice, from func(Choice) bool, to func(Choice) bool) bool {
		seen := false
		for _, c := range cs {
			if from(c) {
				seen = true
			} else if seen && to(c) {
				return true
			}
		}
		return false
	}
	t.Run("PAT/Simple then Ring/LL (1 GPU per node)", func(t *testing.T) {
		cs := seq(AllGather, onePerNode(8))
		if !regressed(cs, func(c Choice) bool { return c.Algorithm == AlgoPAT },
			func(c Choice) bool { return c.Algorithm == AlgoRing && c.Protocol != ProtoSimple }) {
			t.Fatal("expected PAT/Simple (tuning.cc:337,429-434) to win small sizes before Ring/LL or LL128")
		}
	})
	t.Run("Ring plateau: Ring/Simple latency x1.4, then Simple -> LL within Ring", func(t *testing.T) {
		topo := multiNode(16, 90)
		// Below 64*nChannels*nRanks bytes Ring/Simple keeps its latency; from
		// there it is multiplied by 1.4 (tuning.cc:647-650).
		thr := int64(64 * topo.CommChannels * nranks(topo))
		lo := cell(mustSelect(t, call(AllReduce, thr-2, topo)), AlgoRing, ProtoSimple)
		hi := cell(mustSelect(t, call(AllReduce, thr, topo)), AlgoRing, ProtoSimple)
		if !(hi.NCCLEstimatedTimeUs > lo.NCCLEstimatedTimeUs+0.3*lo.LatencyUs) {
			t.Fatalf("expected the ring plateau at %d B: %g -> %g", thr, lo.NCCLEstimatedTimeUs, hi.NCCLEstimatedTimeUs)
		}
		found := false
		for _, topo := range randomTopologies(1500, 8) {
			if topo.NNodes == 1 {
				continue
			}
			cs := seq(AllReduce, topo)
			best := func(c Choice) Protocol {
				bp, bt := ProtoNone, math.Inf(1)
				for p := Protocol(0); p < numProtos; p++ {
					if k := cell(c, AlgoRing, p); k.Enabled && k.NCCLEstimatedTimeUs < bt {
						bp, bt = p, k.NCCLEstimatedTimeUs
					}
				}
				return bp
			}
			if regressed(cs, func(c Choice) bool { return best(c) == ProtoSimple },
				func(c Choice) bool { b := best(c); return b == ProtoLL || b == ProtoLL128 }) {
				found = true
				break
			}
		}
		if !found {
			t.Fatal("expected the ring plateau to reorder Ring protocols on some multi-node AllReduce")
		}
	})
	t.Run("Tree correction: Tree/Simple then Tree/LL128 within Tree AllReduce", func(t *testing.T) {
		found := false
		for _, topo := range randomTopologies(600, 6) {
			cs := seq(AllReduce, topo)
			best := func(c Choice) Protocol {
				bp, bt := ProtoNone, math.Inf(1)
				for p := Protocol(0); p < numProtos; p++ {
					if k := cell(c, AlgoTree, p); k.Enabled && k.NCCLEstimatedTimeUs < bt {
						bp, bt = p, k.NCCLEstimatedTimeUs
					}
				}
				return bp
			}
			if regressed(cs, func(c Choice) bool { return best(c) == ProtoSimple },
				func(c Choice) bool { b := best(c); return b == ProtoLL || b == ProtoLL128 }) {
				found = true
				break
			}
		}
		if !found {
			t.Fatal("expected the per-protocol tree correction factors (tuning.cc:623-627) to reorder Tree protocols somewhere")
		}
	})
}

// Rules that disable cells; a disabled cell is never chosen.
func TestSelect_DisabledCellsNeverChosen(t *testing.T) {
	sizes := []int64{4, 1 << 12, 1 << 18, 1 << 24, 1 << 30}
	type rule struct {
		name    string
		in      func(b int64) Input
		off     func(a Algorithm, p Protocol) bool
		mustRun bool // at least one other cell is enabled
	}
	hopperPXB := multiNode(2, 80)
	hopperPXB.Ring.TypeInter, hopperPXB.Tree.TypeInter = PathPXN, PathPXN // sm80: LL128 only up to PXB
	sm90PHB := multiNode(2, 90)
	sm90PHB.Ring.TypeInter, sm90PHB.Tree.TypeInter = PathPHB, PathPHB // sm90: LL128 only up to PXN
	sm90PXN := multiNode(2, 90)
	sm90PXN.Ring.TypeInter, sm90PXN.Tree.TypeInter = PathPXN, PathPXN
	volta60 := pcieNode()
	volta60.CompCap = 60
	volta60.Ring.TypeIntra, volta60.Tree.TypeIntra = PathNVL, PathNVL
	noNVLS := nvswitchNode(90)
	noNVLS.NVLSSupport, noNVLS.NVLS, noNVLS.NVLSChannels = false, Graph{}, 0
	oneNVLSch := nvswitchNode(90)
	oneNVLSch.NVLS.NChannels = 1
	wide := nvswitchNode(90)
	wide.RanksPerNode = 33
	offload := onePerNode(8)
	offload.NetDeviceOffload = true

	rules := []rule{
		{"LL128 off over PCIe host bridge (typeIntra > NVB, tuning.cc:531)",
			func(b int64) Input { return call(AllReduce, b, pcieNode()) },
			func(a Algorithm, p Protocol) bool { return p == ProtoLL128 }, true},
		{"LL128 off on sm80 past PXB (tuning.cc:523-525)",
			func(b int64) Input { return call(AllReduce, b, hopperPXB) },
			func(a Algorithm, p Protocol) bool { return p == ProtoLL128 }, true},
		{"LL128 off on sm90 past PXN (tuning.cc:520-522)",
			func(b int64) Input { return call(AllGather, b, sm90PHB) },
			func(a Algorithm, p Protocol) bool { return p == ProtoLL128 }, true},
		{"LL128 off below sm70 (tuning.cc:534)",
			func(b int64) Input { return call(AllReduce, b, volta60) },
			func(a Algorithm, p Protocol) bool { return p == ProtoLL128 }, true},
		{"NVLS off without NVLS support (enqueue.cc:2004-2007)",
			func(b int64) Input { return call(AllReduce, b, noNVLS) },
			func(a Algorithm, p Protocol) bool { return a == AlgoNVLS || a == AlgoNVLSTree }, true},
		{"NVLS needs >= 2 graph channels (tuning.cc:309)",
			func(b int64) Input { return call(AllReduce, b, oneNVLSch) },
			func(a Algorithm, p Protocol) bool { return a == AlgoNVLS }, true},
		{"NVLS off for unsupported reduction (device.h:587-602)",
			func(b int64) Input {
				in := call(AllReduce, b, nvswitchNode(90))
				in.RedOp = Prod
				return in
			},
			func(a Algorithm, p Protocol) bool { return a == AlgoNVLS }, true},
		{"NVLS off for int8 (device.h:587-602)",
			func(b int64) Input {
				in := call(AllReduce, b, nvswitchNode(90))
				in.DataType = Int8
				return in
			},
			func(a Algorithm, p Protocol) bool { return a == AlgoNVLS }, true},
		{"NVLS AllGather allowed whatever the type (enqueue.cc:426), off above 32 local ranks (enqueue.cc:2005)",
			func(b int64) Input { return call(AllGather, b, wide) },
			func(a Algorithm, p Protocol) bool { return a == AlgoNVLS }, true},
		{"NVLS off multi-node without CollNet (enqueue.cc:2008, tuning.cc:505)",
			func(b int64) Input { return call(AllReduce, b, multiNode(4, 90)) },
			func(a Algorithm, p Protocol) bool { return a == AlgoNVLS }, true},
		{"NVLSTree off on one node (tuning.cc:502)",
			func(b int64) Input { return call(AllReduce, b, nvswitchNode(100)) },
			func(a Algorithm, p Protocol) bool { return a == AlgoNVLSTree }, true},
		{"NVLS/NVLSTree are Simple only (tuning.cc:301)",
			func(b int64) Input { return call(AllReduce, b, multiNode(2, 90)) },
			func(a Algorithm, p Protocol) bool { return (a == AlgoNVLS || a == AlgoNVLSTree) && p != ProtoSimple }, true},
		{"CollNet never (collnetEnable 0, tuning.cc:504-506)",
			func(b int64) Input { return call(AllReduce, b, multiNode(4, 90)) },
			func(a Algorithm, p Protocol) bool { return a == AlgoCollNetDirect || a == AlgoCollNetChain }, true},
		{"PAT off with more than 1 GPU per node (tuning.cc:220)",
			func(b int64) Input { return call(AllGather, b, multiNode(4, 90)) },
			func(a Algorithm, p Protocol) bool { return a == AlgoPAT }, true},
		{"PAT off with net device offload (tuning.cc:221)",
			func(b int64) Input { return call(ReduceScatter, b, offload) },
			func(a Algorithm, p Protocol) bool { return a == AlgoPAT }, true},
		{"PAT off for ReduceScatter Avg on floats (enqueue.cc:2010-2012)",
			func(b int64) Input {
				in := call(ReduceScatter, b, onePerNode(8))
				in.RedOp = Avg
				return in
			},
			func(a Algorithm, p Protocol) bool { return a == AlgoPAT }, true},
		{"PAT never for AllReduce (tuning.cc:298)",
			func(b int64) Input { return call(AllReduce, b, onePerNode(8)) },
			func(a Algorithm, p Protocol) bool { return a == AlgoPAT }, true},
		{"Broadcast/Reduce are Ring only (tuning.cc:294)",
			func(b int64) Input { return call(Broadcast, b, multiNode(2, 90)) },
			func(a Algorithm, p Protocol) bool { return a != AlgoRing }, true},
		{"Tree only for AllReduce (tuning.cc:295-297)",
			func(b int64) Input { return call(ReduceScatter, b, multiNode(2, 90)) },
			func(a Algorithm, p Protocol) bool { return a == AlgoTree }, true},
	}
	for _, r := range rules {
		t.Run(r.name, func(t *testing.T) {
			for _, b := range sizes {
				c := mustSelect(t, r.in(b))
				if r.off(c.Algorithm, c.Protocol) {
					t.Fatalf("%d B: chose disabled %s/%s", b, c.Algorithm, c.Protocol)
				}
				for _, k := range c.Candidates {
					if r.off(k.Algorithm, k.Protocol) && k.Enabled {
						t.Fatalf("%d B: %s/%s enabled", b, k.Algorithm, k.Protocol)
					}
				}
			}
		})
	}
	// The same rules, when lifted, do enable the cell (guards against a
	// rule that disables everything).
	t.Run("lifted rules enable", func(t *testing.T) {
		on := func(in Input, a Algorithm, p Protocol) {
			t.Helper()
			if !cell(mustSelect(t, in), a, p).Enabled {
				t.Fatalf("%s/%s should be enabled", a, p)
			}
		}
		on(call(AllReduce, 1<<20, nvswitchNode(90)), AlgoRing, ProtoLL128)
		on(call(AllGather, 1<<20, sm90PXN), AlgoRing, ProtoLL128)
		on(call(AllReduce, 1<<20, nvswitchNode(90)), AlgoNVLS, ProtoSimple)
		on(call(AllReduce, 1<<20, multiNode(2, 90)), AlgoNVLSTree, ProtoSimple)
		on(call(AllGather, 1<<20, onePerNode(8)), AlgoPAT, ProtoSimple)
		in := call(AllGather, 1<<20, nvswitchNode(90))
		in.DataType = Int8
		on(in, AlgoNVLS, ProtoSimple)
	})
}

// nranks == 1: NCCL never runs selection (enqueue.cc:3039-3041), whatever
// the topology graphs say; count == 0 is discarded first (enqueue.cc:3024).
func TestSelect_SingleRankAndEmpty(t *testing.T) {
	one := Topology{Version: Version2307, NNodes: 1, RanksPerNode: 1, CompCap: 90}
	for _, op := range tunedOps {
		c := mustSelect(t, Input{Op: op, Bytes: 1 << 20, DataType: Float32, RedOp: redOpFor(op), NRanks: 1, Topology: one})
		if !c.OneRank || c.NoOp || c.Algorithm != AlgoNone || c.Protocol != ProtoNone || c.NCCLEstimatedTimeUs != 0 || len(c.Candidates) != 0 {
			t.Fatalf("%s nranks=1: %+v", op, c)
		}
		for _, n := range []int{1, 8} {
			topo := nvswitchNode(90)
			if n == 1 {
				topo = one
			}
			c = mustSelect(t, Input{Op: op, Bytes: 0, DataType: Float32, RedOp: redOpFor(op), NRanks: n, Topology: topo})
			if !c.NoOp || c.OneRank || c.Algorithm != AlgoNone {
				t.Fatalf("%s count=0 nranks=%d: %+v", op, n, c)
			}
		}
	}
	// nRanks > 1 with the same empty graphs is an error, not a default.
	two := one
	two.RanksPerNode = 2
	if _, err := Select(Input{Op: AllReduce, Bytes: 4, DataType: Float32, RedOp: Sum, NRanks: 2, Topology: two}); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("nranks=2 with empty graphs: err %v", err)
	}
}

func TestSelect_InvalidInputsAreErrors(t *testing.T) {
	good := func() Input { return call(AllReduce, 1<<20, nvswitchNode(90)) }
	cases := []struct {
		name string
		mut  func(*Input)
		want error
	}{
		{"unset op", func(in *Input) { in.Op = OpUnset }, ErrInvalidInput},
		{"unknown op", func(in *Input) { in.Op = 99 }, ErrInvalidInput},
		{"alltoall", func(in *Input) { in.Op = AllToAll }, ErrNoTunerModel},
		{"unset dtype", func(in *Input) { in.DataType = DataTypeUnset }, ErrInvalidInput},
		{"missing redop", func(in *Input) { in.RedOp = RedOpNone }, ErrInvalidInput},
		{"redop on allgather", func(in *Input) { in.Op = AllGather }, ErrInvalidInput},
		{"negative bytes", func(in *Input) { in.Bytes = -2 }, ErrInvalidInput},
		{"bytes not element multiple", func(in *Input) { in.Bytes = 3 }, ErrInvalidInput},
		{"wrong version", func(in *Input) { in.Topology.Version = "2.28.3" }, ErrInvalidInput},
		{"neighbour release 2.31.1 (not ported)", func(in *Input) { in.Topology.Version = "2.31.1" }, ErrInvalidInput},
		{"tag spelling 2.31.2-1", func(in *Input) { in.Topology.Version = "2.31.2-1" }, ErrInvalidInput},
		{"negative minNetBw", func(in *Input) { in.Topology.MinNetBwGBs = -1 }, ErrInvalidInput},
		{"empty version", func(in *Input) { in.Topology.Version = "" }, ErrInvalidInput},
		{"nranks mismatch", func(in *Input) { in.NRanks = 7 }, ErrInvalidInput},
		{"zero nranks", func(in *Input) { in.NRanks = 0 }, ErrInvalidInput},
		{"zero nodes", func(in *Input) { in.Topology.NNodes = 0 }, ErrInvalidInput},
		{"compcap too low", func(in *Input) { in.Topology.CompCap = 50 }, ErrInvalidInput},
		{"fp8 reduction below sm90", func(in *Input) { in.Topology = pcieNode(); in.NRanks = 4; in.DataType = Float8E4M3 }, ErrInvalidInput},
		{"unset cpu arch", func(in *Input) { in.Topology.CPUArch = CPUArchUnset }, ErrInvalidInput},
		{"unset cpu vendor", func(in *Input) { in.Topology.CPUVendor = CPUVendorUnset }, ErrInvalidInput},
		{"unset tree pattern", func(in *Input) { in.Topology.TreePattern = TreePatternUnset }, ErrInvalidInput},
		{"zero comm channels", func(in *Input) { in.Topology.CommChannels = 0 }, ErrInvalidInput},
		{"too many comm channels", func(in *Input) { in.Topology.CommChannels = 65 }, ErrInvalidInput},
		{"ring/tree channel mismatch", func(in *Input) { in.Topology.Tree.NChannels = 8 }, ErrInvalidInput},
		{"NaN bandwidth", func(in *Input) { in.Topology.Ring.BwIntra = math.NaN() }, ErrInvalidInput},
		{"zero bandwidth", func(in *Input) { in.Topology.Tree.BwInter = 0 }, ErrInvalidInput},
		{"inf bandwidth", func(in *Input) { in.Topology.Ring.BwInter = math.Inf(1) }, ErrInvalidInput},
		{"path type DIS", func(in *Input) { in.Topology.Ring.TypeIntra = PathDIS }, ErrInvalidInput},
		{"negative net latency", func(in *Input) { in.Topology.Ring.LatencyInterUs = -1 }, ErrInvalidInput},
		{"NVLS below sm90", func(in *Input) { in.Topology.CompCap = 80 }, ErrInvalidInput},
		{"NVLS with zero channels", func(in *Input) { in.Topology.NVLSChannels = 0 }, ErrInvalidInput},
		{"NVLS graph without support", func(in *Input) { in.Topology.NVLSSupport = false }, ErrInvalidInput},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			in := good()
			tc.mut(&in)
			c, err := Select(in)
			if !errors.Is(err, tc.want) {
				t.Fatalf("err = %v, want %v (choice %+v)", err, tc.want, c)
			}
		})
	}
	if _, err := Select(good()); err != nil {
		t.Fatalf("baseline input rejected: %v", err)
	}
}

// Law (topoGetAlgoInfo, enqueue.cc:2092-2105): for a fixed (algorithm,
// protocol), nChannels and nWarps never decrease as bytes grow, stay within
// [1, comm nChannels] and [3, 20] warps; NVLS uses nvlsChannels.
func TestChannelsAndWarps_MonotoneAndBounded(t *testing.T) {
	sizes := sweep()
	for _, topo := range randomTopologies(200, 7) {
		m := tuneModel(topo)
		for a := Algorithm(0); a < numAlgos; a++ {
			if a == AlgoCollNetDirect || a == AlgoCollNetChain {
				continue
			}
			for p := Protocol(0); p < numProtos; p++ {
				pc, pw := 0, 0
				for _, b := range sizes {
					nc, nw := m.channelsAndWarps(a, p, b)
					if a == AlgoNVLS || a == AlgoNVLSTree {
						if nc != topo.NVLSChannels {
							t.Fatalf("%s: nc %d != nvlsChannels %d", a, nc, topo.NVLSChannels)
						}
					} else if nc < 1 || nc > topo.CommChannels {
						t.Fatalf("%s/%s: nc %d outside [1,%d]", a, p, nc, topo.CommChannels)
					}
					if nw < 3 || nw > maxNThreads/warpSize {
						t.Fatalf("%s/%s: nWarps %d", a, p, nw)
					}
					if nc < pc || nw < pw {
						t.Fatalf("%s/%s at %d B: (nc,nw) fell (%d,%d) -> (%d,%d)", a, p, b, pc, pw, nc, nw)
					}
					pc, pw = nc, nw
				}
				// Large messages reach the full channel count for Ring/Tree.
				if a == AlgoRing || a == AlgoTree {
					if nc, _ := m.channelsAndWarps(a, p, 1<<40); nc != topo.CommChannels {
						t.Fatalf("%s/%s: 1 TiB uses %d of %d channels", a, p, nc, topo.CommChannels)
					}
				}
			}
		}
	}
}

func TestSelect_CitationsArePinned(t *testing.T) {
	for _, f := range fixtures() {
		for _, op := range tunedOps {
			c := mustSelect(t, call(op, 1<<20, f.t))
			if len(c.Citations) == 0 {
				t.Fatalf("%s %s: no citations", f.name, op)
			}
			for _, s := range c.Citations {
				if !strings.HasPrefix(s, "src/") || !strings.HasSuffix(s, tag) {
					t.Fatalf("citation %q not of form src/...:line%s", s, tag)
				}
			}
		}
	}
}

// Law (enqueue.cc:2015-2020): fp8 reductions over more than 8 ranks treat
// Ring as least preferred; Ring is chosen only if nothing else is enabled.
func TestSelect_FP8DeepRingIsLastResort(t *testing.T) {
	for _, topo := range append(randomTopologies(300, 9), multiNode(4, 90), multiNode(16, 100)) {
		if topo.CompCap < 90 || nranks(topo) <= 8 {
			continue
		}
		for _, b := range []int64{1 << 10, 1 << 20, 1 << 30} {
			in := call(AllReduce, b, topo)
			in.DataType = Float8E4M3
			c := mustSelect(t, in)
			if c.Algorithm != AlgoRing {
				continue
			}
			for _, k := range c.Candidates {
				if k.Enabled && k.Algorithm != AlgoRing {
					t.Fatalf("fp8 %d ranks %d B: Ring chosen over enabled %s/%s", nranks(topo), b, k.Algorithm, k.Protocol)
				}
			}
		}
	}
}

// Law (enqueue.cc:2032-2044): the argmin skips ignored and negative cells
// and breaks ties towards the lower (algorithm, protocol) index.
func TestArgmin_TieBreakAndSkips(t *testing.T) {
	var tab [numAlgos][numProtos]float32
	for a := range tab {
		for p := range tab[a] {
			tab[a][p] = algoProtoIgnore
		}
	}
	if a, p, _ := argmin(&tab); a != AlgoNone || p != ProtoNone {
		t.Fatalf("all ignored: got %s/%s", a, p)
	}
	tab[AlgoPAT][ProtoSimple] = 5
	tab[AlgoRing][ProtoLL128] = 5
	tab[AlgoNVLS][ProtoSimple] = 5
	tab[AlgoTree][ProtoSimple] = -1024 // fp8-penalised -1: skipped (enqueue.cc:2038)
	if a, p, v := argmin(&tab); a != AlgoRing || p != ProtoLL128 || v != 5 {
		t.Fatalf("tie: got %s/%s %g, want Ring/LL128 (lowest index)", a, p, v)
	}
	tab[AlgoTree][ProtoLL] = 5
	if a, p, _ := argmin(&tab); a != AlgoTree || p != ProtoLL {
		t.Fatalf("tie: got %s/%s, want Tree/LL", a, p)
	}
	tab[AlgoPAT][ProtoSimple] = 4.999
	if a, _, _ := argmin(&tab); a != AlgoPAT {
		t.Fatalf("strict minimum: got %s, want PAT", a)
	}
}

// Law (ring model, tuning.cc:289-291,377-382,412): a ring AllReduce is a
// ReduceScatter then an AllGather: twice the steps, so on one node its
// algorithm bandwidth is half the AllGather's and its per-step latency
// sum is twice the AllGather's, for every protocol.
func TestSelect_RingAllReduceIsReduceScatterPlusAllGather(t *testing.T) {
	topos := []Topology{nvswitchNode(90), nvswitchNode(100), pcieNode()}
	for _, topo := range randomTopologies(300, 10) {
		if topo.NNodes == 1 {
			topos = append(topos, topo)
		}
	}
	for _, topo := range topos {
		ar := mustSelect(t, call(AllReduce, 1<<20, topo))
		ag := mustSelect(t, call(AllGather, 1<<20, topo))
		for p := Protocol(0); p < numProtos; p++ {
			r, g := cell(ar, AlgoRing, p), cell(ag, AlgoRing, p)
			if !r.Enabled {
				continue
			}
			if math.Abs(g.BusBwGBs-2*r.BusBwGBs) > 1e-5*g.BusBwGBs {
				t.Fatalf("%s: ring AllGather bw %g != 2 x AllReduce bw %g", p, g.BusBwGBs, r.BusBwGBs)
			}
			base := baseLatencies[AlgoRing][p]
			if math.Abs((r.LatencyUs-base)-2*(g.LatencyUs-base)) > 1e-4*r.LatencyUs {
				t.Fatalf("%s: ring AllReduce step latency %g != 2 x AllGather %g", p, r.LatencyUs-base, g.LatencyUs-base)
			}
		}
	}
}

// Law (tuning.cc:311-318,379): NVLS AllReduce pipelines two operations, so
// with the inter-node cap not binding its bus bandwidth relates to the
// NVLS AllGather's by 2*n/(2(n-1)) / ((n-1)/n) = n^2/(n-1)^2 on one node.
func TestSelect_NVLSAllReducePipelinesTwoOps(t *testing.T) {
	for _, cc := range []int{90, 100} {
		for _, n := range []int{2, 4, 8} {
			topo := nvswitchNode(cc)
			topo.RanksPerNode = n
			topo.NVLS.BwInter = 1e5 // cap not binding
			ar := cell(mustSelect(t, call(AllReduce, 1<<20, topo)), AlgoNVLS, ProtoSimple)
			ag := cell(mustSelect(t, call(AllGather, 1<<20, topo)), AlgoNVLS, ProtoSimple)
			want := float64(n*n) / float64((n-1)*(n-1))
			if got := ar.BusBwGBs / ag.BusBwGBs; math.Abs(got-want) > 1e-4*want {
				t.Fatalf("sm%d n=%d: NVLS AR/AG bw ratio %g, want %g", cc, n, got, want)
			}
		}
	}
}

// Law (loop postconditions, enqueue.cc:2092-2105): channels and threads are
// the largest that the size supports: nc is comm->nChannels or the next
// channel would be underfed; nt is maxThreads, or doubling it would be
// underfed, or it is no longer a multiple of 128.
func TestChannelsThreads_AreMaximal(t *testing.T) {
	for _, topo := range randomTopologies(200, 11) {
		m := tuneModel(topo)
		for _, a := range []Algorithm{AlgoRing, AlgoTree} {
			for p := Protocol(0); p < numProtos; p++ {
				nt0 := int64(m.maxThreads[a][p])
				thr := m.threadThresholds[a][p]
				for _, b := range sweep() {
					nc, nt := m.channelsThreads(a, p, b)
					if !(nc == 1 || b >= nc*nt0*thr) {
						t.Fatalf("%s/%s %d B: nc %d underfed", a, p, b, nc)
					}
					if !(nc == int64(topo.CommChannels) || b < (nc+1)*nt0*thr) {
						t.Fatalf("%s/%s %d B: nc %d not maximal", a, p, b, nc)
					}
					if !(nt == nt0 || b < nc*(2*nt)*thr) {
						t.Fatalf("%s/%s %d B: nt %d not maximal (max %d)", a, p, b, nt, nt0)
					}
					if !(b >= nc*nt*thr || nt%128 != 0) {
						t.Fatalf("%s/%s %d B: nt %d underfed", a, p, b, nt)
					}
				}
			}
		}
	}
}
