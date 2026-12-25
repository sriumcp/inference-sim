package csa

import (
	"testing"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/facts"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif"
)

func costLoop(t *testing.T, l TileLoop, sms int) motif.Work {
	t.Helper()
	w, err := CostTileLoop(facts.Instance{}, l.Shape(), motif.Load{}, facts.KernelFacts{}, &motif.Env{SMs: sms}, nil)
	if err != nil || len(w) != 1 {
		t.Fatalf("%+v: %d launches, %v", l, len(w), err)
	}
	return w[0]
}

// GIVEN a kernel whose CTAs walk loops of tile products
// WHEN it does more of them, its launcher may split its CTAs, one CTA walks a longer loop than the rest, or its data is 8-bit
// THEN the launch's tensor work follows the products alone, whoever does them; a split gives no more CTAs than it is allowed, and none
// where the CTAs already fill the SMs; a long loop shows as skew, which splitting relieves; and the bytes moved are those stated.
func TestATileLoopsWorkIsItsProductsWhoeverWalksThem(t *testing.T) {
	base := TileLoop{Units: 20, Steps: 20 * 64, Longest: 64, Rows: 128, Cols: 64, Depth: 128, Products: 1, Threads: 256, Stages: 3,
		StepBytes: 64 * 128 * 2, Bytes: 1 << 24, Dtype: plan.DtypeBF16}
	tensor := func(w motif.Work) float64 { return (w.TCBF16 + w.TCFP8) * w.Units }
	near := func(a, b float64) bool { return a > b*0.999999 && a < b*1.000001 }
	was := costLoop(t, base, 132)
	with := func(edit func(*TileLoop)) motif.Work {
		l := base
		edit(&l)
		return costLoop(t, l, 132)
	}
	split := with(func(l *TileLoop) { l.Levels, l.Waves = 1|1<<4|1<<8, 4 })
	if !near(tensor(split), tensor(was)) || split.HBM != was.HBM || split.Units <= was.Units || split.Units > 256*was.Units {
		t.Errorf("split: %+v, whole %+v", split, was)
	}
	if w := with(func(l *TileLoop) { l.Levels, l.Waves, l.Units, l.Steps = 1|1<<4|1<<8, 4, 20000, 20000*64 }); w.Units != 20000 {
		t.Errorf("20,000 CTAs, which fill the SMs, are split into %.0f", w.Units)
	}
	if w := with(func(l *TileLoop) { l.Steps *= 2; l.Longest *= 2 }); !near(tensor(w), 2*tensor(was)) || w.Units != was.Units {
		t.Errorf("twice the steps: %+v, once %+v", w, was)
	}
	long := with(func(l *TileLoop) { l.Longest *= 4 })
	eased := with(func(l *TileLoop) { l.Longest *= 4; l.Levels, l.Waves = 1<<9-1, 8 })
	if !near(tensor(long), tensor(was)) || long.Skew <= was.Skew || eased.Skew >= long.Skew {
		t.Errorf("a loop four times the others': skew %.2f, %.2f split, %.2f for even ones", long.Skew, eased.Skew, was.Skew)
	}
	if w := with(func(l *TileLoop) { l.Dtype = plan.DtypeFP8 }); w.TCBF16 != 0 || !near(w.TCFP8, was.TCBF16) {
		t.Errorf("8-bit: %+v, bf16 %+v", w, was)
	}
	persistent := with(func(l *TileLoop) { l.Units, l.Longest, l.Trips = 0, 2, 3 })
	if !near(tensor(persistent), tensor(was)) || persistent.Units != 132 || persistent.UGdep <= was.UGdep || persistent.Skew > 1.1 {
		t.Errorf("one CTA an SM: %+v, a launch for the tiles %+v", persistent, was)
	}
	if _, err := CostTileLoop(facts.Instance{}, (&TileLoop{}).Shape(), motif.Load{}, facts.KernelFacts{}, &motif.Env{SMs: 132}, nil); err == nil {
		t.Error("a loop of nothing was priced")
	}
}
