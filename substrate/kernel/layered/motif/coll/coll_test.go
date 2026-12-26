package coll_test

import (
	"testing"

	"github.com/inference-sim/inference-sim/substrate/kernel/layered/facts"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/coll"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/motifs"
)

var env = &motif.Env{SMs: 132}

func cost(t *testing.T, inst facts.Instance, s motif.Shape) []motif.Work {
	t.Helper()
	ws, err := motifs.Coster{}.CostAll(inst, s, motif.Load{}, facts.KernelFacts{}, env, nil)
	if err != nil {
		t.Fatal(err)
	}
	return ws
}

func shape(n int32, tokens, hidden int64, flags uint32) motif.Shape {
	return motif.Shape{M: tokens, N: hidden, Flags: flags, Coll: motif.Collective{Group: n, Bytes: tokens * hidden * 2}}
}

// GIVEN an all-reduce on each backend, captured and eager, with and without the following norm
// WHEN its launches are costed
// THEN an eager custom AR adds the copy into the IPC buffer (and a captured one does not), symmetric
// memory always copies in and out, a push reads its input in place, FlagNorm appends exactly one launch (the add+RMSNorm, whose
// DRAM traffic is 8 bytes per element), and an eager fused kernel adds the Lamport norm pass.
func TestLaunchStructureFollowsTheBackend(t *testing.T) {
	nccl, err := coll.NCCL{Algo: coll.NCCLRing, Proto: coll.NCCLSimple, Channels: 24, Loops: 1}.Instance()
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name         string
		inst         facts.Instance
		graph, eager int
	}{
		{"custom 1-stage", facts.Instance{Kernel: coll.KernelCustomAR, Algo: coll.AlgoOneStage}, 1, 2},
		{"custom 2-stage", facts.Instance{Kernel: coll.KernelCustomAR, Algo: coll.AlgoTwoStage}, 1, 2},
		{"push one-shot", facts.Instance{Kernel: coll.KernelCustomAR, Algo: coll.AlgoPushOneShot}, 1, 1},
		{"push two-shot", facts.Instance{Kernel: coll.KernelCustomAR, Algo: coll.AlgoPushTwoShot}, 1, 1},
		{"pull two-shot", facts.Instance{Kernel: coll.KernelCustomAR, Algo: coll.AlgoPullTwoShot}, 1, 2},
		{"symm multimem", facts.Instance{Kernel: coll.KernelSymmAR, Algo: coll.AlgoMultimem, Split: 4}, 3, 3},
		{"symm two-shot", facts.Instance{Kernel: coll.KernelSymmAR, Algo: coll.AlgoTwoShot, Split: 132}, 3, 3},
		{"nccl", nccl, 1, 1},
		{"fused", facts.Instance{Kernel: coll.KernelFusedARNorm}, 1, 2},
		{"fused two-shot", facts.Instance{Kernel: coll.KernelFusedARNorm, Algo: coll.AlgoTwoShot}, 1, 2},
	}
	for _, c := range cases {
		for _, g := range []uint32{motifs.FlagGraph, 0} {
			want := c.eager
			if g != 0 {
				want = c.graph
			}
			plain := cost(t, c.inst, shape(4, 64, 2880, g))
			if len(plain) != want {
				t.Errorf("%s graph %d: %d launches, want %d", c.name, g, len(plain), want)
			}
			if c.inst.Kernel == coll.KernelFusedARNorm {
				continue // the norm is inside the fused kernel
			}
			normed := cost(t, c.inst, shape(4, 64, 2880, g|coll.FlagNorm))
			if len(normed) != len(plain)+1 || normed[len(normed)-1].HBM != float64(8*64*2880) {
				t.Errorf("%s graph %d: FlagNorm gives %d launches (last HBM %g), want %d and %d", c.name, g,
					len(normed), normed[len(normed)-1].HBM, len(plain)+1, 8*64*2880)
			}
		}
	}
}

// GIVEN a ring all-reduce of one size on 2, 4 and 8 ranks
// WHEN costed under each protocol
// THEN the busiest link carries 2(n-1)/n S on the wire (LL doubles it with flags, LL128 adds
// 8/120), and a Simple loop's dependent traversals are 3 per send (data, ack, tail) against LL's 1.
func TestRingBytesAndTraversalsFollowTheProtocol(t *testing.T) {
	const S = 1 << 20
	for _, n := range []int32{2, 4, 8} {
		s := motif.Shape{Coll: motif.Collective{Group: n, Bytes: S}, Flags: motifs.FlagGraph}
		w := map[uint8]motif.Work{}
		for _, p := range []uint8{coll.NCCLLL, coll.NCCLLL128, coll.NCCLSimple} {
			inst, err := coll.NCCL{Algo: coll.NCCLRing, Proto: p, Channels: 8, Loops: 1}.Instance()
			if err != nil {
				t.Fatal(err)
			}
			w[p] = cost(t, inst, s)[0]
		}
		base := float64(2*(n-1)) / float64(n) * S
		if w[coll.NCCLSimple].LinkBytes != base || w[coll.NCCLLL].LinkBytes != 2*base ||
			w[coll.NCCLLL128].LinkBytes != base*128/120 {
			t.Errorf("n %d: link bytes LL %g LL128 %g Simple %g, base %g", n, w[coll.NCCLLL].LinkBytes,
				w[coll.NCCLLL128].LinkBytes, w[coll.NCCLSimple].LinkBytes, base)
		}
		if w[coll.NCCLSimple].LinkSteps != 3*2*w[coll.NCCLLL].LinkSteps {
			t.Errorf("n %d: Simple %g traversals, LL %g: want 2 slices x 3 per LL hop", n, w[coll.NCCLSimple].LinkSteps, w[coll.NCCLLL].LinkSteps)
		}
	}
}

// GIVEN an NCCL launch
// WHEN it is encoded as an instance and read back
// THEN it is unchanged, and out-of-range channels are refused.
func TestNCCLInstanceRoundTrips(t *testing.T) {
	c := coll.NCCL{Algo: coll.NCCLNVLS, Proto: coll.NCCLSimple, Channels: 16, Loops: 70000}
	inst, err := c.Instance()
	if err != nil {
		t.Fatal(err)
	}
	if got := coll.NCCLOf(inst); got != c {
		t.Errorf("round trip %+v, want %+v", got, c)
	}
	if _, err := (coll.NCCL{Channels: 0, Loops: 1}).Instance(); err == nil {
		t.Error("0 channels accepted")
	}
}

// GIVEN FlashInfer's fused all-reduce+norm in its one-shot and two-shot forms (AlgoTwoShot)
// WHEN one message is costed on 2, 4 and 8 ranks
// THEN the two-shot moves 2(n-1)/n S over the busiest link against the one-shot's (n-1)S (equal at
// two ranks, fewer above), its DRAM traffic does not grow with the group, it takes more dependent
// traversals, and an algorithm the kernel has no form for is refused.
func TestFusedTwoShotMovesTheReduceScatterAllGatherBytes(t *testing.T) {
	const tok, h = 1024, 7168
	S := float64(tok * h * 2)
	var hbm float64
	for _, n := range []int32{2, 4, 8} {
		one := cost(t, facts.Instance{Kernel: coll.KernelFusedARNorm}, shape(n, tok, h, motifs.FlagGraph))[0]
		two := cost(t, facts.Instance{Kernel: coll.KernelFusedARNorm, Algo: coll.AlgoTwoShot}, shape(n, tok, h, motifs.FlagGraph))[0]
		if want := 2 * float64(n-1) / float64(n) * S; two.LinkBytes != want {
			t.Errorf("%d ranks: two-shot link bytes %g, want %g", n, two.LinkBytes, want)
		}
		if one.LinkBytes != float64(n-1)*S {
			t.Errorf("%d ranks: one-shot link bytes %g, want %g", n, one.LinkBytes, float64(n-1)*S)
		}
		if n > 2 && two.LinkBytes >= one.LinkBytes {
			t.Errorf("%d ranks: two-shot %g link bytes not under the one-shot's %g", n, two.LinkBytes, one.LinkBytes)
		}
		if two.LinkSteps <= one.LinkSteps {
			t.Errorf("%d ranks: two-shot traversals %g not over the one-shot's %g", n, two.LinkSteps, one.LinkSteps)
		}
		if hbm != 0 && two.HBM != hbm {
			t.Errorf("%d ranks: two-shot DRAM %g changed with the group (was %g)", n, two.HBM, hbm)
		}
		hbm = two.HBM
	}
	if _, err := (motifs.Coster{}).CostAll(facts.Instance{Kernel: coll.KernelFusedARNorm, Algo: coll.AlgoMultimem},
		shape(8, tok, h, motifs.FlagGraph), motif.Load{}, facts.KernelFacts{}, env, nil); err == nil {
		t.Error("the fused kernel took the multimem algorithm")
	}
}

// GIVEN SGLang's pushed and pulled all-reduces on 2, 4 and 8 ranks
// WHEN their messages are costed
// THEN the one-shot push sends all of a message to every peer and the two-shot forms 2(n-1)/n of it, bytes scale with the
// message, and a push waits for fewer link traversals than a pull.
func TestPushedAndPulledAllReduceBytes(t *testing.T) {
	for _, n := range []int32{2, 4, 8} {
		at := func(algo uint8, tokens int64) motif.Work {
			return cost(t, facts.Instance{Kernel: coll.KernelCustomAR, Algo: algo}, shape(n, tokens, 4096, motifs.FlagGraph))[0]
		}
		S := float64(64 * 4096 * 2)
		one, two, pull := at(coll.AlgoPushOneShot, 64), at(coll.AlgoPushTwoShot, 64), at(coll.AlgoPullTwoShot, 64)
		if one.LinkBytes != float64(n-1)*S || two.LinkBytes != 2*float64(n-1)*S/float64(n) || pull.LinkBytes != two.LinkBytes {
			t.Errorf("%d ranks: link bytes %v, %v, %v of a message of %v", n, one.LinkBytes, two.LinkBytes, pull.LinkBytes, S)
		}
		if one.LinkSteps >= two.LinkSteps || two.LinkSteps >= pull.LinkSteps {
			t.Errorf("%d ranks: %v, %v, %v link traversals", n, one.LinkSteps, two.LinkSteps, pull.LinkSteps)
		}
		for _, a := range []uint8{coll.AlgoPushOneShot, coll.AlgoPushTwoShot, coll.AlgoPullTwoShot} {
			if x, y := at(a, 64), at(a, 128); y.LinkBytes != 2*x.LinkBytes || y.HBM != 2*x.HBM {
				t.Errorf("%d ranks, algorithm %d: twice the message moves %v and %v bytes, not twice %v and %v", n, a, y.LinkBytes, y.HBM, x.LinkBytes, x.HBM)
			}
		}
	}
}
