package fimoe

import (
	"testing"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/dispatch"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/dispatch/fiblockscale"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif"
	mm "github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/moe"
)

func choose(t *testing.T, m, n, k, ep int64, sms int32) (uint16, uint16, bool) {
	t.Helper()
	q := dispatch.Query{Desc: dispatch.ProblemDesc{Kind: dispatch.ProblemGroupedGEMM, Shape: motif.Shape{M: m, N: n, K: k, Batch: 8,
		Groups: 256, In: plan.DtypeFP8, Flags: mm.BlockFlags(128) | mm.EPFlags(ep)}}, Ctx: dispatch.Ctx{SMs: sms}}
	c, err := rule(&q, nil)
	if err != nil {
		t.Fatal(err)
	}
	in := c.Instance()
	if in.Kernel != mm.KernelFIGroupedGEMM || in.Tile[2] != 128 {
		t.Fatalf("instance %+v", in)
	}
	return in.Tile[0], in.Tile[1], in.Algo == mm.AlgoSwapAB
}

// GIVEN grouped_gemm_dispatch (FIK:1470-1512@0.7.6.post1): expected_m is the call's tokens; below 32 (64 on a 78-SM
// H20) the swap-AB kernel tiles the weight's N by block_m
// WHEN 31 and 32 tokens run on 132 SMs, and 32 and 64 on 78 SMs
// THEN 31 swaps and 32 does not; on 78 SMs 32 swaps and 64 does not; a swapped block_m is 128 for N > 64.
func TestSwapThreshold(t *testing.T) {
	for _, c := range []struct {
		m    int64
		sms  int32
		swap bool
	}{{31, 132, true}, {32, 132, false}, {32, 78, true}, {64, 78, false}} {
		bm, _, swap := choose(t, c.m, 3072, 3072, 8, c.sms)
		if swap != c.swap {
			t.Errorf("M %d on %d SMs: swap %v, want %v", c.m, c.sms, swap, c.swap)
		}
		if swap && bm != 128 {
			t.Errorf("M %d: swapped block_m %d, want 128", c.m, bm)
		}
	}
}

// GIVEN get_best_gemm_config's wave count over every group's blocks (FIJ:153-162)
// WHEN the grouped choice is made for one group and for 32
// THEN one group reproduces the dense Best exactly (metamorphic), and 32 groups pick by 32x the blocks: here
// a block_n that differs from the one-group choice, with no TMA multicast (FIJ:216-226 needs one group).
func TestGroupedWavesCountTheGroups(t *testing.T) {
	one, err := fiblockscale.BestGrouped(512, 3072, 3072, 1, 132, false)
	if err != nil {
		t.Fatal(err)
	}
	dense, _ := fiblockscale.Best(512, 3072, 3072, 132, false)
	if one != dense {
		t.Errorf("one group %+v, dense %+v", one, dense)
	}
	g, err := fiblockscale.BestGrouped(512, 3072, 3072, 32, 132, false)
	if err != nil {
		t.Fatal(err)
	}
	// 2048 tokens: one group multicasts (FIJ:216-219), 32 groups never do
	m1, _ := fiblockscale.BestGrouped(2048, 3072, 3072, 1, 132, false)
	m32, _ := fiblockscale.BestGrouped(2048, 3072, 3072, 32, 132, false)
	if m1.Multicast != 2 || m32.Multicast != 1 {
		t.Errorf("2048 tokens: multicast %d (one group), %d (32 groups); want 2, 1", m1.Multicast, m32.Multicast)
	}
	if g.BlockN == one.BlockN {
		t.Errorf("32 groups chose block_n %d, as one group did: groups not counted", g.BlockN)
	}
	if bm, bn, _ := choose(t, 512, 3072, 3072, 8, 132); int64(bm) != g.BlockM || int64(bn) != g.BlockN {
		t.Errorf("rule chose %dx%d, grouped config %dx%d", bm, bn, g.BlockM, g.BlockN)
	}
}
