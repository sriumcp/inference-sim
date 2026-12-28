package coll_test

import (
	"compress/gzip"
	"encoding/json"
	"io"
	"math"
	"os"
	"testing"

	"github.com/inference-sim/inference-sim/substrate/kernel/layered/facts"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/coll"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/motifs"
)

var opFlag = [3]uint32{0, coll.FlagAllGather, coll.FlagReduceScatter}

// same is equality up to the last bits of float evaluation order (round 3 computes (n-1)/n*S*f,
// the motif (n-1)f_num*S/(n f_den)).
func same(a, b float64) bool {
	return a == b || math.Abs(a-b) <= 1e-12*math.Max(math.Abs(a), math.Abs(b))
}

func readGz(t *testing.T, path string) []byte {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	z, err := gzip.NewReader(f)
	if err != nil {
		t.Fatal(err)
	}
	b, err := io.ReadAll(z)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// GIVEN round 3's NCCL launch pricing (breadth/lower_comm_misc.py nccl_launch at 2.28.9, frozen in
// testdata/round3_nccl_launch.json.gz by w4/fixtures_nccl_launch.py: all-reduce, all-gather and
// reduce-scatter on 2/4/8 ranks, Ring LL/LL128/Simple and NVLS, 1-24 channels, 1-70 loops, eager
// and captured)
// WHEN the NCCL motif costs the same launch
// THEN grid, DRAM bytes, link and switch bytes, dependent traversals and the sync chain are round
// 3's in every case but one: the one-node NVLS all-reduce, whose stages round 3 did not count (coll.go nvlsStages).
func TestNCCLKernelIsRound3sLaunch(t *testing.T) {
	b := readGz(t, "testdata/round3_nccl_launch.json.gz")
	var f struct{ Cases [][16]float64 }
	if err := json.Unmarshal(b, &f); err != nil {
		t.Fatal(err)
	}
	ops := map[float64]int{}
	for _, c := range f.Cases {
		if c[0] == 0 && uint8(c[4]) == coll.NCCLNVLS {
			continue
		}
		ops[c[0]]++
		inst, err := coll.NCCL{Algo: uint8(c[4]), Proto: uint8(c[5]), Channels: int64(c[6]), Loops: int64(c[7])}.Instance()
		if err != nil {
			t.Fatal(err)
		}
		flags := opFlag[int(c[0])]
		if c[3] == 1 {
			flags |= motifs.FlagGraph
		}
		ws := cost(t, inst, motif.Shape{Flags: flags, Coll: motif.Collective{Group: int32(c[1]), Bytes: int64(c[2])}})
		if len(ws) != 1 {
			t.Fatalf("case %v: %d launches", c[:8], len(ws))
		}
		w := ws[0]
		got := [8]float64{w.Grid, w.HBM, w.LinkBytes, w.NVLSBytes, w.LinkSteps, w.UGdep, w.UChain, w.CommSMs}
		for i, g := range got {
			if !same(g, c[8+i]) {
				t.Errorf("case %v field %d: %g, round 3 %g", c[:8], 8+i, g, c[8+i])
			}
		}
		if w.Graph != c[3] || w.L2 != w.HBM {
			t.Errorf("case %v: graph %g L2 %g HBM %g", c[:8], w.Graph, w.L2, w.HBM)
		}
	}
	if ops[0] < 400 || ops[1] < 800 || ops[2] < 800 {
		t.Fatalf("cases by op %v: the table does not span the collectives", ops)
	}
}

// GIVEN a reduce-scatter and an all-gather of the same S over n ranks, on each algorithm and
// protocol and loop count
// WHEN the motif costs both
// THEN they move the same bytes over links, the switch and DRAM with the same grid and sync, and
// differ only on NVLS, where each reduce-scatter loop's first chunk is one traversal longer
// (multimem.ld_reduce, a load, against all-gather's multimem.st); and both flags at once are refused.
func TestReduceScatterCostsAsAllGatherSaveTheNVLSLoad(t *testing.T) {
	for _, n := range []int32{2, 4, 8} {
		for _, ch := range [][2]uint8{{coll.NCCLRing, coll.NCCLLL}, {coll.NCCLRing, coll.NCCLLL128}, {coll.NCCLRing, coll.NCCLSimple}, {coll.NCCLNVLS, coll.NCCLSimple}} {
			for _, loops := range []int64{1, 5} {
				inst, err := coll.NCCL{Algo: ch[0], Proto: ch[1], Channels: 16, Loops: loops}.Instance()
				if err != nil {
					t.Fatal(err)
				}
				s := motif.Shape{Coll: motif.Collective{Group: n, Bytes: 1 << 24}}
				s.Flags = coll.FlagReduceScatter
				rs := cost(t, inst, s)[0]
				s.Flags = coll.FlagAllGather
				ag := cost(t, inst, s)[0]
				d := 0.0
				if ch[0] == coll.NCCLNVLS {
					d = 1
				}
				if rs.LinkSteps != ag.LinkSteps+d {
					t.Errorf("n %d %v loops %d: link steps RS %g AG %g, want +%g", n, ch, loops, rs.LinkSteps, ag.LinkSteps, d)
				}
				rs.LinkSteps = ag.LinkSteps
				if rs != ag {
					t.Errorf("n %d %v loops %d: RS %+v, AG %+v", n, ch, loops, rs, ag)
				}
			}
		}
	}
	inst, _ := coll.NCCL{Algo: coll.NCCLRing, Proto: coll.NCCLSimple, Channels: 1, Loops: 1}.Instance()
	if _, err := (motifs.Coster{}).CostAll(inst, motif.Shape{Flags: coll.FlagAllGather | coll.FlagReduceScatter,
		Coll: motif.Collective{Group: 4, Bytes: 1 << 20}}, motif.Load{}, facts.KernelFacts{}, env, nil); err == nil {
		t.Error("both flags accepted")
	}
}
