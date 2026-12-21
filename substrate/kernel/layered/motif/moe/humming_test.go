package moe_test

import (
	"testing"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/facts"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/moe"
)

// GIVEN Humming's Scheduler partition of mn tiles of ks k-blocks over a persistent grid
// WHEN the busiest CTA's k-blocks are read
// THEN every k-block has a CTA (active·busy ≥ mn·ks) and no CTA runs less than the average; without
// stream-K a CTA runs whole tiles; with stream-K the striped part is a multiple of the pipeline
// stages unless it is the whole stream-K work, a stream-K remainder of at most a tenth of the grid is
// merged with the previous wave (its tiles split).
func TestHummingSchedulePartitionsEveryKBlock(t *testing.T) {
	for _, grid := range []int64{132, 264, 528} {
		for _, ks := range []int64{4, 56, 112} {
			for _, st := range []int64{3, 4} {
				for mn := int64(1); mn <= 3*grid; mn += 7 {
					for _, sk := range []bool{false, true} {
						busy, active, split := moe.HummingSchedule(mn, ks, grid, st, sk)
						if active*busy < mn*ks || busy*grid < mn*ks || active > grid {
							t.Fatalf("grid %d ks %d mn %d sk %v: busy %d active %d cover %d < %d", grid, ks, mn, sk, busy, active, active*busy, mn*ks)
						}
						if !sk && (busy%ks != 0 || split) {
							t.Fatalf("whole tiles: grid %d ks %d mn %d: busy %d split %v", grid, ks, mn, busy, split)
						}
						if !sk {
							continue
						}
						rem := mn
						if mn > grid {
							rem = mn % grid
						}
						if mn > grid && rem > 0 && rem*10 <= grid && !split && ks%st != 0 {
							t.Fatalf("grid %d ks %d mn %d: a small remainder (%d) must merge with the previous wave and split", grid, ks, mn, rem)
						}
						if mn < grid && busy%st != 0 && busy != mn*ks { // no whole tiles: busy is the striped part
							t.Fatalf("grid %d ks %d st %d mn %d: striped part %d not a multiple of the stages", grid, ks, st, mn, busy)
						}
					}
				}
			}
		}
	}
	// One tile of 112 k-blocks over 132 CTAs: at least ⌈111/9⌉ = 13 k-blocks to a CTA (kMaxSlices
	// 10), 16 after the four-stage alignment.
	if busy, _, _ := moe.HummingSchedule(1, 112, 132, 4, true); busy != 16 {
		t.Errorf("one tile, 112 k-blocks: busiest %d, want 16 (min slice 13, aligned to 4 stages)", busy)
	}
	// Six k-blocks, four stages: 140 tiles leave 8 ≤ 13.2, merged with the previous wave and striped,
	// ⌈140·6/132⌉ = 7 aligned to 8; 152 tiles leave 20, striped alone after one whole tile each, 6 + 4.
	if busy, _, _ := moe.HummingSchedule(140, 6, 132, 4, true); busy != 8 {
		t.Errorf("140 tiles of 6: busiest %d, want 8 (merged)", busy)
	}
	if busy, _, _ := moe.HummingSchedule(152, 6, 132, 4, true); busy != 10 {
		t.Errorf("152 tiles of 6: busiest %d, want 10 (not merged)", busy)
	}
	// 140 tiles over 132 CTAs: the 8-tile remainder is ≤ 132/10, so 140 tiles are striped.
	if busy, _, split := moe.HummingSchedule(140, 112, 132, 4, true); busy != 120 || !split {
		t.Errorf("140 tiles: busiest %d split %v, want 120 (⌈140·112/132⌉ = 119 aligned to 4), split", busy, split)
	}
}

// GIVEN the Humming motif over Kimi-K2.5's TP8 w13 at decode
// WHEN the instance's stream-K bit and the MMA kind are flipped
// THEN the partition and the MMA flag follow the instance: stream-K over fewer tiles than CTAs
// spreads the k-blocks (fewer per CTA, more CTAs busy) and mma.sync sets MMAV2.
func TestHummingMotifFollowsTheInstance(t *testing.T) {
	s := motif.Shape{M: 4, N: 512, K: 7168, Batch: 8, Groups: 384, In: plan.DtypeINT4, Flags: moe.FlagScaleG32}
	env := &motif.Env{SMs: 132}
	run := func(in facts.Instance) motif.Work {
		w, err := moe.Humming(in, s, motif.Load{}, facts.KernelFacts{}, env, nil)
		if err != nil || len(w) != 1 {
			t.Fatalf("%+v: %v", in, err)
		}
		return w[0]
	}
	base := facts.Instance{Kernel: moe.KernelHumming, Tile: [3]uint16{8, 128, 64}, Stages: 4, Warps: 4, Algo: 4,
		Config: moe.HummingMMASync}
	whole := run(base)
	sk := base
	sk.Split = moe.HummingStreamK
	str := run(sk)
	if !(str.TCBF16 < whole.TCBF16 && str.Grid > whole.Grid) || str.Occ != 4 || str.MMAV2 != 1 {
		t.Errorf("stream-K: per-CTA tensor %v vs %v, grid %v vs %v, occ %v mmav2 %v", str.TCBF16, whole.TCBF16, str.Grid, whole.Grid, str.Occ, str.MMAV2)
	}
	wg := sk
	wg.Config = 0
	if run(wg).MMAV2 != 0 {
		t.Error("wgmma priced as mma.sync")
	}
}

// GIVEN the Humming motif over Kimi-K2.5's TP8 w13 at a prefill of 8192 tokens (96x256x64, 4 stages)
// WHEN the same configuration runs as one warp-specialized CTA of two consumer warpgroups, as one
// without warp specialization, and with mma.sync
// THEN the unit priced is a consumer warpgroup: the CTA's tensor and dequant work is conserved across
// its warpgroups (units x per-unit work does not change with their count); each warpgroup's chain is
// one dependency per 16-wide fragment of every k-block plus the epilogue's barrier rounds per tile;
// without warp specialization each tile adds its loop-start barrier and two dependent global trips;
// mma.sync carries no fragment chain.
func TestHummingPricesEachWarpgroupsFragmentChain(t *testing.T) {
	// The per-unit counts, before the lockstep form moves a non-warp-specialized tile's restart to the
	// serial path (TestHummingLockstepOnlyWithoutWarpSpecialization holds that move).
	defer func(v bool) { moe.MarlinLockstep = v }(moe.MarlinLockstep)
	moe.MarlinLockstep = false
	s := motif.Shape{M: 8192, N: 512, K: 7168, Batch: 8, Groups: 384, In: plan.DtypeINT4, Flags: moe.FlagScaleG32}
	env := &motif.Env{SMs: 132}
	run := func(in facts.Instance) motif.Work {
		w, err := moe.Humming(in, s, motif.Load{}, facts.KernelFacts{}, env, nil)
		if err != nil || len(w) != 1 {
			t.Fatalf("%+v: %v", in, err)
		}
		return w[0]
	}
	ws := facts.Instance{Kernel: moe.KernelHumming, Tile: [3]uint16{96, 256, 64}, Stages: 4, Warps: 12, Algo: 1,
		Config: moe.HummingWarpSpec}
	one := ws
	one.Config, one.Warps = 0, 4
	two := ws
	two.Config, two.Warps = 0, 8
	a, b, c := run(ws), run(one), run(two)
	if a.Units != 2*b.Units || c.Units != a.Units || a.Occ != 2 || b.Occ != 1 {
		t.Fatalf("units %v/%v/%v occ %v/%v: a warp-specialized CTA of 12 warps is 2 consumer warpgroups", a.Units, b.Units, c.Units, a.Occ, b.Occ)
	}
	for _, p := range [][2]motif.Work{{a, b}, {c, b}} {
		if p[0].Units*p[0].TCBF16 != p[1].Units*p[1].TCBF16 || p[0].Units*p[0].CC != p[1].Units*p[1].CC {
			t.Errorf("tensor or dequant work not conserved across warpgroups: %v vs %v", p[0].Units*p[0].TCBF16, p[1].Units*p[1].TCBF16)
		}
	}
	// The busiest CTA's k-blocks, from the schedule the motif reports through its tensor work.
	kb := int64(7168 / 64)
	perKBlock := float64(2 * 96 * 256 * 64)
	busy := int64(b.TCBF16/perKBlock + 0.5)
	tiles := (busy + kb - 1) / kb
	if want := float64(busy*4 + tiles*4); a.UChain != want || a.UGdep != 0 {
		t.Errorf("warp-specialized chain %v gdep %v, want %v fragments+epilogue rounds and no exposed trips", a.UChain, a.UGdep, want)
	}
	if want := float64(busy*4 + tiles*5); b.UChain != want || b.UGdep != float64(2*tiles) {
		t.Errorf("single-loop chain %v gdep %v, want %v and %d", b.UChain, b.UGdep, want, 2*tiles)
	}
	ms := one
	ms.Config = moe.HummingMMASync
	if m := run(ms); m.UChain != float64(tiles*5) || m.Units != b.Units {
		t.Errorf("mma.sync: chain %v units %v, want the tile rounds only (%d) on one unit per CTA", m.UChain, m.Units, tiles*5)
	}
}
