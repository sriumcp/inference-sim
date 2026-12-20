package ncclsel_test

import (
	"encoding/json"
	"os"
	"testing"

	"github.com/inference-sim/inference-sim/substrate/kernel/layered/dispatch"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/dispatch/ncclsel"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/dispatch/rules"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/facts"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/coll"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/motifs"
)

// GIVEN round 3's NCCL decision (breadth/nccl_tune.py choose at 2.28.9, frozen in
// testdata/round3_nccl.json: all-reduce and all-gather, 2/4/8 ranks, 16 B to 1.5 GiB, eager and
// captured, 828 cases spanning Ring LL/LL128/Simple and NVLS)
// WHEN ncclsel chooses (libsel/nccl's tuner on the node's searched graphs, then the cell split and
// chunking)
// THEN algorithm, protocol, channels and chunk loops are round 3's in every case.
func TestChooseIsRound3sNCCLDecision(t *testing.T) {
	b, err := os.ReadFile("testdata/round3_nccl.json")
	if err != nil {
		t.Fatal(err)
	}
	var f struct{ Cases [][8]int64 }
	if err := json.Unmarshal(b, &f); err != nil {
		t.Fatal(err)
	}
	algos := map[uint8]bool{}
	for _, c := range f.Cases {
		got, err := ncclsel.Choose(ncclsel.Op(c[0]), int(c[1]), c[2], c[3] == 1)
		if err != nil {
			t.Fatal(err)
		}
		want := coll.NCCL{Algo: uint8(c[4]), Proto: uint8(c[5]), Channels: c[6], Loops: c[7]}
		if got != want {
			t.Errorf("op %d n %d S %d capture %d: %+v, round 3 %+v", c[0], c[1], c[2], c[3], got, want)
		}
		algos[got.Algo<<2|got.Proto] = true
	}
	if len(f.Cases) < 800 || len(algos) < 4 {
		t.Fatalf("%d cases, %d algorithm/protocol pairs: the table does not span the choices", len(f.Cases), len(algos))
	}
}

// GIVEN an all-reduce NCCL runs as NVLS (8 ranks, 4 MiB)
// WHEN the call is captured in a CUDA graph
// THEN the user-buffer registration caps its channels at DIVUP(32, nHeads) = 4, below the eager
// call's 16, and the same algorithm and protocol run.
func TestCaptureRegistersNVLSBuffersWithFewerChannels(t *testing.T) {
	eager, err := ncclsel.Choose(ncclsel.AllReduce, 8, 4<<20, false)
	if err != nil {
		t.Fatal(err)
	}
	capt, err := ncclsel.Choose(ncclsel.AllReduce, 8, 4<<20, true)
	if err != nil {
		t.Fatal(err)
	}
	if eager.Algo != coll.NCCLNVLS || capt.Algo != eager.Algo || capt.Proto != eager.Proto {
		t.Fatalf("eager %+v, captured %+v: want NVLS both", eager, capt)
	}
	if capt.Channels != 4 || eager.Channels != 16 {
		t.Errorf("channels eager %d captured %d, want 16 and 4", eager.Channels, capt.Channels)
	}
}

// GIVEN collective problems on NCCL's row
// WHEN the rule is asked for a group across nodes, another architecture, or a non-collective
// THEN it refuses, naming Layer 4; a one-node sm_90a all-gather gets an NCCL kernel instance.
func TestRuleRefusesWhatItDoesNotModel(t *testing.T) {
	row := facts.Row{Library: "nccl", Variant: "ncclDevKernel", Arch: "sm_90a"}
	q := func(arch string, kind dispatch.ProblemKind, crosses bool) *dispatch.Query {
		r := row
		r.Arch = arch
		return &dispatch.Query{Row: r, Desc: dispatch.ProblemDesc{Kind: kind, Shape: motif.Shape{
			Flags: coll.FlagAllGather | motifs.FlagGraph, Coll: motif.Collective{Group: 8, Bytes: 8 << 20, CrossesNodes: crosses}}}}
	}
	for name, bad := range map[string]*dispatch.Query{
		"crosses nodes": q("sm_90a", dispatch.ProblemCollective, true),
		"sm_100a":       q("sm_100a", dispatch.ProblemCollective, false),
		"gemm":          q("sm_90a", dispatch.ProblemGEMM, false),
	} {
		if _, err := ncclsel.Rule(bad, nil); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
	ch, err := ncclsel.Set().ByRow[rules.RowKey{Library: "nccl", Variant: "ncclDevKernel"}](q("sm_90a", dispatch.ProblemCollective, false), nil)
	if err != nil {
		t.Fatal(err)
	}
	if ch.Instance().Kernel != coll.KernelNCCL || coll.NCCLOf(ch.Instance()).Channels < 1 {
		t.Errorf("instance %+v: want an NCCL kernel with channels", ch.Instance())
	}
}
