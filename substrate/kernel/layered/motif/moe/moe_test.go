package moe_test

import (
	"math"
	"testing"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/facts"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/moe"
)

func rel(a, b float64) float64 {
	if a == b {
		return 0
	}
	return math.Abs(a-b) / math.Max(math.Abs(a), math.Abs(b))
}

// GIVEN uniform routing of T tokens to k of E experts
// WHEN its expected active experts and tiles are read
// THEN they obey the laws of the counts: one token reaches exactly k experts in k one-row tiles;
// 1-row tiles count every pair (Σ c_e = T·k); tiles at least as tall as T count the active
// experts; active experts grow with T and never pass E; taller tiles never fill more tiles.
func TestRoutingExpectationsHoldTheCountLaws(t *testing.T) {
	for _, g := range []struct{ e, k int64 }{{128, 4}, {32, 4}, {256, 8}, {8, 2}} {
		one := moe.Routing{T: 1, E: g.e, K: g.k}
		if rel(one.Active(), float64(g.k)) > 1e-12 || rel(one.Tiles(16), float64(g.k)) > 1e-12 {
			t.Errorf("E%d k%d T1: active %v tiles %v, want %d", g.e, g.k, one.Active(), one.Tiles(16), g.k)
		}
		prev := 0.0
		for _, T := range []int64{1, 2, 7, 64, 333, 1024, 8192} {
			r := moe.Routing{T: T, E: g.e, K: g.k}
			if e := rel(r.Tiles(1), float64(r.Pairs())); e > 1e-9 {
				t.Errorf("E%d k%d T%d: Tiles(1) %v, pairs %d", g.e, g.k, T, r.Tiles(1), r.Pairs())
			}
			if e := rel(r.Tiles(T), r.Active()); e > 1e-9 {
				t.Errorf("E%d k%d T%d: Tiles(T) %v, active %v", g.e, g.k, T, r.Tiles(T), r.Active())
			}
			if a := r.Active(); a < prev || a > float64(g.e)*(1+1e-12) {
				t.Errorf("E%d k%d T%d: active %v after %v", g.e, g.k, T, a, prev)
			} else {
				prev = a
			}
			last := math.Inf(1)
			for _, b := range []int64{8, 16, 32, 48, 64, 128} {
				if v := r.Tiles(b); v > last*(1+1e-12) {
					t.Errorf("E%d k%d T%d: Tiles(%d) %v above a shorter tile's %v", g.e, g.k, T, b, v, last)
				} else {
					last = v
				}
			}
		}
	}
}

func marlin(t *testing.T, s motif.Shape, inst facts.Instance) motif.Work {
	t.Helper()
	ws, err := moe.Marlin(inst, s, motif.Load{}, facts.KernelFacts{}, &motif.Env{SMs: 132}, nil)
	if err != nil || len(ws) != 1 {
		t.Fatalf("marlin: %v %d", err, len(ws))
	}
	return ws[0]
}

// GIVEN Marlin gate-up GEMMs of gpt-oss at TP 4 at block_size_m 8 (one decoding token) and 16
// WHEN attribution A9 (MarlinBlock8Rows: block 8 runs mma_trans, 8 token rows per tile) is on
// THEN the block-8 launch's tensor work per unit halves and nothing else of it changes, and the
// block-16 launch is unchanged; off (the default), both price as round 3 (16 rows per tile).
func TestA9Block8TensorWork(t *testing.T) {
	if moe.MarlinBlock8Rows {
		t.Fatal("A9 is on by default")
	}
	s := motif.Shape{M: 1, N: 2 * 768, K: 3072, Batch: 4, Groups: 128, In: plan.DtypeMXFP4}
	i8 := facts.Instance{Kernel: moe.KernelMarlin, Tile: [3]uint16{8, 128, 128}, Warps: 8, Stages: 4, Algo: 2}
	i16 := i8
	i16.Tile[0] = 16
	off8, off16 := marlin(t, s, i8), marlin(t, s, i16)
	moe.MarlinBlock8Rows = true
	defer func() { moe.MarlinBlock8Rows = false }()
	on8, on16 := marlin(t, s, i8), marlin(t, s, i16)
	if rel(on8.TCBF16*2, off8.TCBF16) > 1e-15 {
		t.Errorf("block 8: tensor work on %v, off %v: want half", on8.TCBF16, off8.TCBF16)
	}
	on8.TCBF16 = off8.TCBF16
	if on8 != off8 {
		t.Errorf("block 8: A9 changed more than the tensor work:\n on  %+v\n off %+v", on8, off8)
	}
	if on16 != off16 {
		t.Errorf("block 16 changed under A9:\n on  %+v\n off %+v", on16, off16)
	}
}

// GIVEN a Marlin GEMM whose work is fewer tiles than the persistent grid's CTAs
// WHEN the motif splits K over CTAs
// THEN the units are the work times the K parts, the grid is capped at SMs x blocks per SM, the
// per-unit tensor work falls by the K parts, and the split adds two dependent round trips.
func TestMarlinSplitsKOverThePersistentGrid(t *testing.T) {
	s := motif.Shape{M: 1, N: 2 * 768, K: 3072, Batch: 4, Groups: 128, In: plan.DtypeMXFP4}
	inst := facts.Instance{Kernel: moe.KernelMarlin, Tile: [3]uint16{8, 128, 128}, Warps: 8, Stages: 4, Algo: 2}
	w := marlin(t, s, inst)
	work := float64(4 * (2 * 768 / 128)) // k tiles of one row block x column tiles
	kp := math.Min(3072/128, math.Ceil(132*2/work))
	if w.Units != work*kp || w.Grid != math.Min(work*kp, 264) || w.Dep != 4 {
		t.Errorf("units %v grid %v dep %v, want %v %v 4", w.Units, w.Grid, w.Dep, work*kp, math.Min(work*kp, 264))
	}
	s.M = 8192
	inst.Tile[0] = 64
	w = marlin(t, s, inst)
	if w.Dep != 2 || w.Grid != 264 {
		t.Errorf("a large step: dep %v grid %v, want 2 and the full grid", w.Dep, w.Grid)
	}
}
