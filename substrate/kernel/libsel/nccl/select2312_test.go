package nccl

import (
	"errors"
	"math"
	"strings"
	"testing"
)

// Tests of the NCCL 2.31.2 port (Topology.Version = Version2312) against
// the 2.30.7 port. BASIS.md lists every behavioural difference (D1..D11);
// each test names the one it pins.

func v2312(t Topology) Topology { t.Version = Version2312; return t }

func pair(t *testing.T, in Input) (Choice, Choice) {
	t.Helper()
	old := mustSelect(t, in)
	in.Topology = v2312(in.Topology)
	return old, mustSelect(t, in)
}

// ulps32 is the distance in float32 units in the last place.
func ulps32(a, b float64) int64 {
	ia := int64(math.Float32bits(float32(a)))
	ib := int64(math.Float32bits(float32(b)))
	if ia > ib {
		return ia - ib
	}
	return ib - ia
}

// rescaled reports whether 2.31.2 computes this cell's algorithm bandwidth as
// busBw*nRanks/nSteps in float (D11: ring.cc:46, nvls.cc:104@v2.31.2-1)
// where 2.30.7 multiplies by a float ratio (tuning.cc:377-382@v2.30.7-1).
func rescaled(op Op, a Algorithm) bool {
	return a == AlgoRing || ((a == AlgoNVLS || a == AlgoNVLSTree) && op == AllReduce)
}

func gridBytes() []int64 {
	var s []int64
	for k := 10; k <= 30; k++ { // 1 KiB .. 1 GiB
		s = append(s, int64(1)<<k, int64(3)<<(k-1))
	}
	return s
}

// Differential, D11 only: on the sm_90 NVSwitch node (1x8) and two such
// nodes, none of D1-D10 applies (no Blackwell, x86, no PAT, NVLS graph <= 32
// channels, bf16), so 2.31.2 must make the same choice as 2.30.7 at every
// grid point, with every cell's enablement and latency bit-identical, Tree
// bandwidth bit-identical, and only the rescaled cells (Ring; NVLS/NVLSTree
// AllReduce) allowed to move, by at most 2 float32 ulps.
func TestSelect2312_DifferentialSm90Grid(t *testing.T) {
	topos := []namedTopo{{"1x8-sm90", nvswitchNode(90)}, {"2x8-sm90", multiNode(2, 90)}}
	for _, f := range topos {
		for _, op := range []Op{AllReduce, AllGather, ReduceScatter} {
			for _, b := range gridBytes() {
				c7, c12 := pair(t, call(op, b, f.t))
				if c7.Algorithm != c12.Algorithm || c7.Protocol != c12.Protocol ||
					c7.NChannels != c12.NChannels || c7.NWarps != c12.NWarps {
					t.Fatalf("%s %s %d B: 2.30.7 %s/%s ch%d w%d, 2.31.2 %s/%s ch%d w%d", f.name, op, b,
						c7.Algorithm, c7.Protocol, c7.NChannels, c7.NWarps, c12.Algorithm, c12.Protocol, c12.NChannels, c12.NWarps)
				}
				for i, k7 := range c7.Candidates {
					k12 := c12.Candidates[i]
					if k7.Enabled != k12.Enabled || k7.LatencyUs != k12.LatencyUs {
						t.Fatalf("%s %s %d B %s/%s: enabled %v/%v latency %g/%g", f.name, op, b, k7.Algorithm, k7.Protocol,
							k7.Enabled, k12.Enabled, k7.LatencyUs, k12.LatencyUs)
					}
					if !k7.Enabled {
						continue
					}
					maxUlp := int64(0)
					if rescaled(op, k7.Algorithm) {
						maxUlp = 2
					}
					if d := ulps32(k7.BusBwGBs, k12.BusBwGBs); d > maxUlp {
						t.Fatalf("%s %s %d B %s/%s: bus bw %g vs %g (%d ulp, allowed %d)", f.name, op, b,
							k7.Algorithm, k7.Protocol, k7.BusBwGBs, k12.BusBwGBs, d, maxUlp)
					}
					if maxUlp == 0 && k7.NCCLEstimatedTimeUs != k12.NCCLEstimatedTimeUs {
						t.Fatalf("%s %s %d B %s/%s: estimate %g vs %g", f.name, op, b, k7.Algorithm, k7.Protocol,
							k7.NCCLEstimatedTimeUs, k12.NCCLEstimatedTimeUs)
					}
					if rel := math.Abs(k7.NCCLEstimatedTimeUs-k12.NCCLEstimatedTimeUs) / k7.NCCLEstimatedTimeUs; rel > 1e-6 {
						t.Fatalf("%s %s %d B %s/%s: estimate %g vs %g", f.name, op, b, k7.Algorithm, k7.Protocol,
							k7.NCCLEstimatedTimeUs, k12.NCCLEstimatedTimeUs)
					}
				}
			}
		}
	}
}

// sameExcept asserts that every cell other than those in skip has the same
// enablement and latency and, up to D11 rounding, the same estimate.
func sameExcept(t *testing.T, name string, op Op, c7, c12 Choice, skip ...[2]int) {
	t.Helper()
	for i, k7 := range c7.Candidates {
		k12 := c12.Candidates[i]
		skipped := false
		for _, s := range skip {
			if Algorithm(s[0]) == k7.Algorithm && (s[1] < 0 || Protocol(s[1]) == k7.Protocol) {
				skipped = true
			}
		}
		if skipped {
			continue
		}
		if k7.Enabled != k12.Enabled || k7.LatencyUs != k12.LatencyUs {
			t.Fatalf("%s: unchanged cell %s/%s moved: enabled %v/%v latency %g/%g", name, k7.Algorithm, k7.Protocol,
				k7.Enabled, k12.Enabled, k7.LatencyUs, k12.LatencyUs)
		}
		if k7.Enabled && math.Abs(k7.NCCLEstimatedTimeUs-k12.NCCLEstimatedTimeUs) > 1e-6*k7.NCCLEstimatedTimeUs {
			t.Fatalf("%s: unchanged cell %s/%s estimate %g -> %g", name, k7.Algorithm, k7.Protocol,
				k7.NCCLEstimatedTimeUs, k12.NCCLEstimatedTimeUs)
		}
	}
}

func near(a, b, rel float64) bool { return math.Abs(a-b) <= rel*math.Max(math.Abs(a), math.Abs(b)) }

const all = -1 // every protocol of an algorithm, for sameExcept

// Each behavioural difference changes exactly the cells the source says,
// by the amount the source says; every other cell stays (sameExcept).
func TestSelect2312_ChangedCells(t *testing.T) {
	t.Run("D3 Ring uses bwInter at 2 nodes on Blackwell (ring.cc:35-36)", func(t *testing.T) {
		topo := multiNode(2, 100) // bwIntra 40, bwInter 24, 16 channels
		for _, op := range []Op{AllReduce, AllGather, ReduceScatter} {
			c7, c12 := pair(t, call(op, 64<<20, topo))
			for _, p := range []Protocol{ProtoLL128, ProtoSimple} { // LL is capped by llMaxBw (39) in both
				r := cell(c12, AlgoRing, p).BusBwGBs / cell(c7, AlgoRing, p).BusBwGBs
				if !near(r, 24.0/40.0, 1e-6) {
					t.Fatalf("%s Ring/%s bw ratio %g, want 24/40", op, p, r)
				}
			}
			if cell(c12, AlgoRing, ProtoLL).BusBwGBs != cell(c7, AlgoRing, ProtoLL).BusBwGBs &&
				ulps32(cell(c12, AlgoRing, ProtoLL).BusBwGBs, cell(c7, AlgoRing, ProtoLL).BusBwGBs) > 2 {
				t.Fatalf("%s Ring/LL moved although capped", op)
			}
			sameExcept(t, op.String(), op, c7, c12, [2]int{int(AlgoRing), all}, [2]int{int(AlgoTree), all})
		}
		// Pre-Blackwell 2 nodes keep bwIntra (the d0304f11 fix).
		c7, c12 := pair(t, call(AllReduce, 64<<20, multiNode(2, 90)))
		sameExcept(t, "sm90", AllReduce, c7, c12)
	})

	t.Run("D4 Tree uses min(bwInter, bwIntra) on Blackwell (tree.cc:28-30)", func(t *testing.T) {
		c7, c12 := pair(t, call(AllReduce, 64<<20, multiNode(2, 100)))
		// 2.30.7: min(40*16*.92, 16*42.8)*.5; 2.31.2: min(24*16*.92, 16*42.8)*.5.
		if r := cell(c12, AlgoTree, ProtoSimple).BusBwGBs / cell(c7, AlgoTree, ProtoSimple).BusBwGBs; !near(r, 0.6, 1e-6) {
			t.Fatalf("Tree/Simple bw ratio %g, want 0.6", r)
		}
		// 4 nodes: 2.30.7 already uses bwInter (24) = min(24, 40): unchanged.
		c7, c12 = pair(t, call(AllReduce, 64<<20, multiNode(4, 100)))
		sameExcept(t, "4x8-sm100", AllReduce, c7, c12)
	})

	t.Run("D5 Ring/Simple plateau on single-node Blackwell AllGather/ReduceScatter (ring.cc:107-115)", func(t *testing.T) {
		topo := nvswitchNode(100) // 32 comm channels x 8 ranks: plateau from nBytes >= 64*256
		for _, op := range []Op{AllGather, ReduceScatter} {
			for _, b := range []int64{1 << 10, 2 << 10, 1 << 20, 256 << 20} {
				c7, c12 := pair(t, call(op, b, topo))
				k7, k12 := cell(c7, AlgoRing, ProtoSimple), cell(c12, AlgoRing, ProtoSimple)
				nBytes := b * 8
				extra := k12.NCCLEstimatedTimeUs - k7.NCCLEstimatedTimeUs
				if nBytes/(32*8) >= 64 {
					want := float64(float32(float64(float32(k7.LatencyUs))*1.4)) - k7.LatencyUs
					if !near(extra, want, 1e-4) {
						t.Fatalf("%s %d B: Ring/Simple +%g us, want +%g (x1.4 latency)", op, b, extra, want)
					}
				} else if extra != 0 {
					t.Fatalf("%s %d B below the plateau: estimate moved by %g", op, b, extra)
				}
				sameExcept(t, op.String(), op, c7, c12, [2]int{int(AlgoRing), int(ProtoSimple)})
			}
		}
		// AllReduce on one node: no plateau in either release.
		c7, c12 := pair(t, call(AllReduce, 64<<20, topo))
		sameExcept(t, "AllReduce", AllReduce, c7, c12)
	})

	t.Run("D6 POWER no longer de-penalises PCI Tree/Simple latency (tuning.cc:278-280@v2.30.7-1)", func(t *testing.T) {
		topo := pcieNode() // 1 node x 4 GPUs over PHB: intraHw = PCI
		topo.CPUArch = CPUArchPower
		c7, c12 := pair(t, call(AllReduce, 1<<20, topo))
		// Tree latency = 6.8 + 2*(4-1)*hwLat[PCI][Tree][Simple]: 5.7 (2.30.7, ring's) vs 4.0.
		d := cell(c7, AlgoTree, ProtoSimple).LatencyUs - cell(c12, AlgoTree, ProtoSimple).LatencyUs
		if !near(d, 2*3*(5.7-4.0), 1e-5) {
			t.Fatalf("Tree/Simple latency drop %g, want %g", d, 2*3*(5.7-4.0))
		}
		sameExcept(t, "power", AllReduce, c7, c12, [2]int{int(AlgoTree), int(ProtoSimple)})
		x86 := pcieNode()
		c7, c12 = pair(t, call(AllReduce, 1<<20, x86))
		sameExcept(t, "x86", AllReduce, c7, c12)
	})

	t.Run("D7 PAT: min bandwidth, net latency once, Avg ReduceScatter allowed (pat.cc:46,69-75; enqueue.cc:2010-2012@v2.30.7-1)", func(t *testing.T) {
		topo := onePerNode(2)
		for _, g := range []*Graph{&topo.Ring, &topo.Tree} {
			g.BwIntra, g.BwInter, g.LatencyInterUs = 30, 24, 2
		}
		c7, c12 := pair(t, call(AllGather, 1<<20, topo))
		k7, k12 := cell(c7, AlgoPAT, ProtoSimple), cell(c12, AlgoPAT, ProtoSimple)
		if !near(k7.BusBwGBs, 30*2*.75, 1e-6) || !near(k12.BusBwGBs, 24*2*.75, 1e-6) {
			t.Fatalf("PAT bw %g -> %g, want 45 -> 36", k7.BusBwGBs, k12.BusBwGBs)
		}
		// latency = 8 + log2(2)*(14 + L [+ L in 2.30.7])/3.5 + 2*2.8
		if d := k7.LatencyUs - k12.LatencyUs; !near(d, 2/3.5, 1e-5) {
			t.Fatalf("PAT latency drop %g, want %g", d, 2/3.5)
		}
		sameExcept(t, "AG", AllGather, c7, c12, [2]int{int(AlgoPAT), all})

		in := call(ReduceScatter, 1<<20, onePerNode(8))
		in.RedOp = Avg
		c7, c12 = pair(t, in)
		if cell(c7, AlgoPAT, ProtoSimple).Enabled || !cell(c12, AlgoPAT, ProtoSimple).Enabled {
			t.Fatalf("RS Avg PAT/Simple enabled: 2.30.7 %v, 2.31.2 %v; want false, true",
				cell(c7, AlgoPAT, ProtoSimple).Enabled, cell(c12, AlgoPAT, ProtoSimple).Enabled)
		}
		sameExcept(t, "RS avg", ReduceScatter, c7, c12, [2]int{int(AlgoPAT), all})
	})

	t.Run("D8 NVLS AllGather/ReduceScatter need <= 32 NVLS graph channels (nvls.cc:142-146)", func(t *testing.T) {
		topo := nvswitchNode(90)
		topo.NVLS.NChannels = 40
		for _, op := range []Op{AllGather, ReduceScatter} {
			c7, c12 := pair(t, call(op, 1<<20, topo))
			if !cell(c7, AlgoNVLS, ProtoSimple).Enabled || cell(c12, AlgoNVLS, ProtoSimple).Enabled {
				t.Fatalf("%s NVLS/Simple: 2.30.7 %v, 2.31.2 %v; want true, false", op,
					cell(c7, AlgoNVLS, ProtoSimple).Enabled, cell(c12, AlgoNVLS, ProtoSimple).Enabled)
			}
			sameExcept(t, op.String(), op, c7, c12, [2]int{int(AlgoNVLS), all})
		}
		c7, c12 := pair(t, call(AllReduce, 1<<20, topo))
		sameExcept(t, "AllReduce", AllReduce, c7, c12)
	})

	t.Run("D9 NVLSTree size correction on ARM with fast NICs and 4 GPUs/node (nvls.cc:159-165)", func(t *testing.T) {
		topo := multiNode(4, 100)
		topo.RanksPerNode, topo.CPUArch, topo.CPUVendor, topo.MinNetBwGBs = 4, CPUArchARM, CPUVendorOther, 100
		b := int64(1 << 20) // log2(1 MiB >> 6) = 14: Simple factor .5
		c7, c12 := pair(t, call(AllReduce, b, topo))
		k7, k12 := cell(c7, AlgoNVLSTree, ProtoSimple), cell(c12, AlgoNVLSTree, ProtoSimple)
		bw := float32(k7.BusBwGBs)
		want7 := float64(float32(k7.LatencyUs) + float32(b)/(1000*bw))
		want12 := float64(float32(k7.LatencyUs) + float32(b)/(1000*(bw*0.5)))
		if k7.NCCLEstimatedTimeUs != want7 || k12.NCCLEstimatedTimeUs != want12 {
			t.Fatalf("NVLSTree estimate %g / %g, want %g / %g", k7.NCCLEstimatedTimeUs, k12.NCCLEstimatedTimeUs, want7, want12)
		}
		sameExcept(t, "arm", AllReduce, c7, c12, [2]int{int(AlgoNVLSTree), all})
		for name, mut := range map[string]func(*Topology){
			"slow NIC":    func(t *Topology) { t.MinNetBwGBs = 50 },
			"8 GPUs/node": func(t *Topology) { t.RanksPerNode = 8 },
		} {
			tp := topo
			mut(&tp)
			c7, c12 := pair(t, call(AllReduce, b, tp))
			sameExcept(t, name, AllReduce, c7, c12)
		}
		// 2 nodes: the logSize-23 bucket (512 MiB) is excluded, 1 MiB is not.
		// (Ring and Tree move at 2 Blackwell nodes for D3/D4, so skip them.)
		tp := topo
		tp.NNodes = 2
		c7, c12 = pair(t, call(AllReduce, 512<<20, tp))
		sameExcept(t, "2 nodes, logSize 23", AllReduce, c7, c12, [2]int{int(AlgoRing), all}, [2]int{int(AlgoTree), all})
		c7, c12 = pair(t, call(AllReduce, b, tp))
		if cell(c12, AlgoNVLSTree, ProtoSimple).NCCLEstimatedTimeUs <= cell(c7, AlgoNVLSTree, ProtoSimple).NCCLEstimatedTimeUs {
			t.Fatal("2 nodes, 1 MiB: NVLSTree correction should apply")
		}
	})

	t.Run("D10 fp8 AllGather is not relegated in either release: the tuner sees ncclInt8 (enqueue.cc:2733-2737@v2.30.7-1, 2745-2749@v2.31.2-1)", func(t *testing.T) {
		topo := multiNode(2, 90) // 16 ranks > 8
		in := call(AllGather, 1<<20, topo)
		in.DataType = Float8E4M3
		f7, f12 := pair(t, in)
		in.DataType = Int8
		i7, i12 := pair(t, in)
		for p := Protocol(0); p < numProtos; p++ {
			for _, c := range [][2]Choice{{f7, i7}, {f12, i12}} {
				kf, ki := cell(c[0], AlgoRing, p), cell(c[1], AlgoRing, p)
				if kf.Enabled && kf.NCCLEstimatedTimeUs != ki.NCCLEstimatedTimeUs {
					t.Fatalf("Ring/%s: fp8 AllGather %g, int8 %g: want no relegation", p, kf.NCCLEstimatedTimeUs, ki.NCCLEstimatedTimeUs)
				}
			}
		}
		sameExcept(t, "fp8 AG", AllGather, f7, f12, [2]int{int(AlgoRing), all})
		in.Op, in.RedOp, in.DataType = ReduceScatter, Sum, Float8E4M3 // a reduction keeps the penalty
		c7, c12 := pair(t, in)
		sameExcept(t, "fp8 RS", ReduceScatter, c7, c12)
		in.DataType = BFloat16
		b7, _ := pair(t, in)
		in.DataType = Float8E4M3
		for p := Protocol(0); p < numProtos; p++ {
			kf := cell(c7, AlgoRing, p)
			if kf.Enabled && !(kf.NCCLEstimatedTimeUs > 100*cell(b7, AlgoRing, p).NCCLEstimatedTimeUs) {
				t.Fatalf("Ring/%s: fp8 ReduceScatter %g not relegated", p, kf.NCCLEstimatedTimeUs)
			}
		}
	})

	t.Run("D2 Ring/Simple keeps 512 threads on slow rings (tuning_general.cc:87-89)", func(t *testing.T) {
		topo := pcieNode()
		for _, g := range []*Graph{&topo.Ring, &topo.Tree} {
			g.BwIntra, g.BwInter = 6, 6 // 6 GB/s x 2 channels <= PCI_BW (12)
		}
		in := call(Broadcast, 1<<30, topo) // Ring only; Simple at 1 GiB
		c7, c12 := pair(t, in)
		if c7.Protocol != ProtoSimple || c12.Protocol != ProtoSimple || c7.NWarps != (256+32)/32 || c12.NWarps != (512+32)/32 {
			t.Fatalf("Ring/%s %d warps -> Ring/%s %d warps, want Simple 9 -> 17", c7.Protocol, c7.NWarps, c12.Protocol, c12.NWarps)
		}
		sameExcept(t, "bcast", Broadcast, c7, c12)
	})
}

// D11 (ring.cc:46@v2.31.2-1 vs tuning.cc:377-382@v2.30.7-1): the ring's
// algorithm bandwidth is busBw*nRanks/nSteps in float, not busBw times a
// float ratio. On 1 node x 4 GPUs, 16 channels x 40 GB/s, AllReduce
// (nSteps 6) the two round differently: 426.66666 vs 426.6667.
func TestSelect2312_RingBandwidthRounding(t *testing.T) {
	topo := nvswitchNode(90)
	topo.RanksPerNode = 4
	c7, c12 := pair(t, call(AllReduce, 64<<20, topo))
	busBw := float32(40) * float32(16)
	want12 := float64(float32(busBw*4) / 6)
	want7 := float64(busBw * float32(4.0/6.0))
	if got := cell(c12, AlgoRing, ProtoSimple).BusBwGBs; got != want12 {
		t.Fatalf("2.31.2 Ring/Simple bw %v, want %v", got, want12)
	}
	if got := cell(c7, AlgoRing, ProtoSimple).BusBwGBs; got != want7 || want7 == want12 {
		t.Fatalf("2.30.7 Ring/Simple bw %v, want %v (!= %v)", got, want7, want12)
	}
}

// D1 (tuning.cc:32-39,130-167@v2.31.2-1): results are pushed to the front of
// a list in ascending id order and scanned with '<', so ties go to the
// HIGHER (algorithm, protocol) index; only times > 0 count.
func TestArgmin2312_TieBreakAndSkips(t *testing.T) {
	var tab [numAlgos][numProtos]float32
	for a := range tab {
		for p := range tab[a] {
			tab[a][p] = algoProtoIgnore
		}
	}
	if a, p, _ := argmin2312(&tab); a != AlgoNone || p != ProtoNone {
		t.Fatalf("all ignored: got %s/%s", a, p)
	}
	tab[AlgoTree][ProtoLL] = 5
	tab[AlgoRing][ProtoLL128] = 5
	tab[AlgoNVLS][ProtoSimple] = 5
	if a, p, _ := argmin2312(&tab); a != AlgoNVLS || p != ProtoSimple {
		t.Fatalf("tie: got %s/%s, want NVLS/Simple (highest index)", a, p)
	}
	if a, p, _ := argmin(&tab); a != AlgoTree || p != ProtoLL {
		t.Fatalf("2.30.7 tie: got %s/%s, want Tree/LL (lowest index)", a, p)
	}
	tab[AlgoPAT][ProtoSimple] = 0 // valid in 2.30.7 (>= 0, enqueue.cc:2038), not in 2.31.2 (cost_model.cc:476)
	if a, p, _ := argmin2312(&tab); a != AlgoNVLS || p != ProtoSimple {
		t.Fatalf("zero time: got %s/%s, want it skipped", a, p)
	}
	if a, _, _ := argmin(&tab); a != AlgoPAT {
		t.Fatalf("2.30.7 zero time: got %s, want PAT", a)
	}
	tab[AlgoTree][ProtoLL] = 4.999
	if a, p, _ := argmin2312(&tab); a != AlgoTree || p != ProtoLL {
		t.Fatalf("strict minimum: got %s/%s, want Tree/LL", a, p)
	}
}

// Laws the INTERFACE states, for 2.31.2: argmin over enabled cells (ties to
// the higher index); estimates non-decreasing in bytes except Tree and
// NVLSTree AllReduce (size correction); chosen bandwidth non-decreasing for
// non-AllReduce ops except the new single-node Blackwell AG/RS ring plateau.
func TestSelect2312_Laws(t *testing.T) {
	var topos []Topology
	for _, tp := range randomTopologies(300, 11) {
		tp = v2312(tp)
		if tp.CPUArch == CPUArchARM && tp.RanksPerNode == 4 {
			tp.MinNetBwGBs = 100
		}
		topos = append(topos, tp)
	}
	for _, f := range fixtures() {
		topos = append(topos, v2312(f.t))
	}
	sizes := sweep()
	for _, topo := range topos {
		plateau := topo.NNodes == 1 && topo.CompCap >= 100 && topo.Ring.TypeIntra == PathNVL
		for _, op := range tunedOps {
			var prev []Candidate
			prevBw := -1.0
			for _, b := range sizes {
				in := call(op, b, topo)
				c := mustSelect(t, in)
				checkChoice2312(t, in, c)
				for i, k := range c.Candidates {
					if prev != nil && k.Enabled != prev[i].Enabled {
						t.Fatalf("%s/%s enablement depends on size", k.Algorithm, k.Protocol)
					}
					if prev != nil && k.Enabled && !(op == AllReduce && (k.Algorithm == AlgoTree || k.Algorithm == AlgoNVLSTree)) &&
						k.NCCLEstimatedTimeUs < prev[i].NCCLEstimatedTimeUs {
						t.Fatalf("%s %s/%s: estimate fell %g -> %g at %d B", op, k.Algorithm, k.Protocol,
							prev[i].NCCLEstimatedTimeUs, k.NCCLEstimatedTimeUs, b)
					}
				}
				prev = c.Candidates
				if op != AllReduce && !(plateau && (op == AllGather || op == ReduceScatter)) {
					bw := cell(c, c.Algorithm, c.Protocol).BusBwGBs
					if bw < prevBw*(1-1e-6) {
						t.Fatalf("%s: chosen bandwidth fell %g -> %g at %d B", op, prevBw, bw, b)
					}
					prevBw = bw
				}
			}
		}
	}
}

// The plateau exception above is real, if exotic: on one Blackwell node with
// a slow single-channel NVLink ring (1.2 GB/s) and 64 comm channels, AllGather
// leaves Ring/Simple for Ring/LL at 4 KiB, where nBytes/(64*4) reaches 64
// and the x1.4 latency starts. 2.30.7 has no plateau there and never falls.
func TestSelect2312_PlateauCanLowerChosenBandwidth(t *testing.T) {
	g := Graph{NChannels: 1, BwIntra: 1.2, BwInter: 1.2, TypeIntra: PathNVL, TypeInter: PathPIX}
	tp := Topology{Version: Version2307, NNodes: 1, RanksPerNode: 4, CompCap: 100, CPUArch: CPUArchX86,
		CPUVendor: CPUVendorIntel, CommChannels: 64, Ring: g, Tree: g, TreePattern: TreePatternBalanced}
	falls := func(tp Topology) (bool, int64) {
		prevBw := -1.0
		for _, b := range sweep() {
			c := mustSelect(t, call(AllGather, b, tp))
			bw := cell(c, c.Algorithm, c.Protocol).BusBwGBs
			if bw < prevBw*(1-1e-6) {
				return true, b
			}
			prevBw = bw
		}
		return false, 0
	}
	if f, b := falls(tp); f {
		t.Fatalf("2.30.7: chosen bandwidth fell at %d B", b)
	}
	if f, b := falls(v2312(tp)); !f || b != 4096 {
		t.Fatalf("2.31.2: fall %v at %d B, want true at 4096 B", f, b)
	}
}

func checkChoice2312(t *testing.T, in Input, c Choice) {
	t.Helper()
	chosen := cell(c, c.Algorithm, c.Protocol)
	if !chosen.Enabled || chosen.NCCLEstimatedTimeUs != c.NCCLEstimatedTimeUs || !(c.NCCLEstimatedTimeUs > 0) {
		t.Fatalf("chosen cell %+v vs choice %s/%s %g", chosen, c.Algorithm, c.Protocol, c.NCCLEstimatedTimeUs)
	}
	cidx := int(c.Algorithm)*numProtos + int(c.Protocol)
	for _, k := range c.Candidates {
		if !k.Enabled {
			continue
		}
		idx := int(k.Algorithm)*numProtos + int(k.Protocol)
		if k.NCCLEstimatedTimeUs < c.NCCLEstimatedTimeUs || (k.NCCLEstimatedTimeUs == c.NCCLEstimatedTimeUs && idx > cidx) {
			t.Fatalf("%s %d B: %s/%s (%g) beats chosen %s/%s", in.Op, in.Bytes, k.Algorithm, k.Protocol,
				k.NCCLEstimatedTimeUs, c.Algorithm, c.Protocol)
		}
		topo := in.Topology
		switch a, p := k.Algorithm, k.Protocol; {
		case a == AlgoCollNetDirect || a == AlgoCollNetChain:
			t.Fatal("CollNet enabled")
		case (a == AlgoNVLS || a == AlgoNVLSTree) && (!topo.NVLSSupport || p != ProtoSimple):
			t.Fatalf("%s/%s without NVLS support or off Simple", a, p)
		case a == AlgoNVLS && (topo.NNodes > 1 || (in.Op != AllReduce && topo.NVLS.NChannels > maxNVLSArity)):
			t.Fatal("NVLS against nvls.cc:38-41,142-146")
		case a == AlgoPAT && (topo.RanksPerNode != 1 || topo.NetDeviceOffload || in.Op == AllReduce || p != ProtoSimple):
			t.Fatal("PAT against pat.cc:15-38")
		case (in.Op == Broadcast || in.Op == Reduce) && a != AlgoRing:
			t.Fatal("non-ring Broadcast/Reduce")
		case a == AlgoTree && in.Op != AllReduce:
			t.Fatal("Tree for a non-AllReduce")
		}
	}
	if c.NWarps < 3 || c.NWarps > maxNThreads/warpSize || c.NChannels < 1 || c.NChannels > maxChannels {
		t.Fatalf("nChannels %d / nWarps %d out of range", c.NChannels, c.NWarps)
	}
	for _, s := range c.Citations {
		if !strings.HasPrefix(s, "src/") || !strings.HasSuffix(s, tag2312) {
			t.Fatalf("citation %q not pinned to %s", s, tag2312)
		}
	}
}

// Only the two ported releases are accepted.
func TestSelect_VersionCoverage(t *testing.T) {
	for v, ok := range map[string]bool{Version2307: true, Version2312: true, "2.31.1": false, "2.31.3": false,
		"2.30.6": false, "v2.31.2-1": false, "2.31": false, "": false} {
		in := call(AllReduce, 1<<20, nvswitchNode(90))
		in.Topology.Version = v
		_, err := Select(in)
		if ok != (err == nil) || (!ok && !errors.Is(err, ErrInvalidInput)) {
			t.Fatalf("version %q: err %v, want accepted=%v", v, err, ok)
		}
	}
}

// Report table (t.Log): 1 node x 8 sm_90 GPUs with NVLS, bf16.
func TestSelect2312_H200Table(t *testing.T) {
	rows := []struct {
		op Op
		b  int64
	}{{AllReduce, 16 << 10}, {AllReduce, 256 << 10}, {AllReduce, 1 << 20}, {AllReduce, 8 << 20},
		{AllReduce, 64 << 20}, {AllGather, 1 << 20}, {AllGather, 16 << 20}}
	for _, r := range rows {
		c7, c12 := pair(t, call(r.op, r.b, nvswitchNode(90)))
		t.Logf("%-9s %9d B | 2.30.7 %s/%s ch%d | 2.31.2 %s/%s ch%d", r.op, r.b, c7.Algorithm, c7.Protocol, c7.NChannels,
			c12.Algorithm, c12.Protocol, c12.NChannels)
		if c7.Algorithm != c12.Algorithm || c7.Protocol != c12.Protocol || c7.NChannels != c12.NChannels {
			t.Fatalf("H200 node: choices differ at %s %d B", r.op, r.b)
		}
	}
}
