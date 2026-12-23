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
// block-16 launch is unchanged; off, both price as round 3 (16 rows per tile). On is the default (amendment N).
func TestA9Block8TensorWork(t *testing.T) {
	if !moe.MarlinBlock8Rows {
		t.Fatal("A9 is off by default")
	}
	moe.MarlinBlock8Rows = false
	defer func() { moe.MarlinBlock8Rows = true }()
	s := motif.Shape{M: 1, N: 2 * 768, K: 3072, Batch: 4, Groups: 128, In: plan.DtypeMXFP4}
	i8 := facts.Instance{Kernel: moe.KernelMarlin, Tile: [3]uint16{8, 128, 128}, Warps: 8, Stages: 4, Algo: 2}
	i16 := i8
	i16.Tile[0] = 16
	off8, off16 := marlin(t, s, i8), marlin(t, s, i16)
	moe.MarlinBlock8Rows = true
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
	defer func(v bool) { moe.MarlinStripes = v }(moe.MarlinStripes)
	moe.MarlinStripes = false // round 3's schedule, which this test states
	s := motif.Shape{M: 1, N: 2 * 768, K: 3072, Batch: 4, Groups: 128, In: plan.DtypeMXFP4}
	inst := facts.Instance{Kernel: moe.KernelMarlin, Tile: [3]uint16{8, 128, 128}, Warps: 8, Stages: 4, Algo: 2}
	w := marlin(t, s, inst)
	work := float64(4 * (2 * 768 / 128)) // k tiles of one row block x column tiles
	kp := math.Min(3072/128, math.Ceil(132*2/work))
	if w.Units != work*kp || w.Grid != math.Min(work*kp, 264) || w.Dep != 4 {
		t.Errorf("units %v grid %v dep %v, want %v %v 4", w.Units, w.Grid, w.Dep, work*kp, math.Min(work*kp, 264))
	}
	s.M = 8192
	inst.Tile = [3]uint16{64, 256, 64}
	w = marlin(t, s, inst)
	if w.Dep != 2 || w.Grid != 264 {
		t.Errorf("a large step: dep %v grid %v, want 2 and the full grid", w.Dep, w.Grid)
	}
}

// GIVEN Marlin GEMMs of gpt-oss shapes whose (row block x column tile) work is below, just above
// and far above the persistent grid (SMs x blocks per SM)
// WHEN attribution A9b (MarlinStripes: the kernel's data-parallel + stream-K schedule,
// marlin_template.h:344-365@3b3ffc97) prices them
// THEN every k-tile of the work runs (units x per-unit tensor work covers the GEMM), the busiest
// CTA runs within one k-tile of an even share (stream-K: no launch waves, no whole-tile rounding),
// no unit is idle (the units are the CTAs that get k-tiles), the dequantisation follows the tensor
// work, the grid never passes SMs x blocks per SM, and a tile whose k-tiles are split across CTAs
// pays the reduction's round trips. On is the default; off, the round-3 schedule is unchanged.
func TestA9bMarlinStripesBalanceTheKTiles(t *testing.T) {
	if !moe.MarlinStripes {
		t.Fatal("A9b is off by default")
	}
	defer func() { moe.MarlinStripes = true }()
	moe.MarlinStripes = false
	const sms, bps = 132, 2
	grid := float64(sms * bps)
	cases := []struct {
		name string
		s    motif.Shape
		tile [3]uint16
	}{
		{"TP4 one token (work < grid)", motif.Shape{M: 1, N: 2 * 768, K: 3072, Batch: 4, Groups: 128, In: plan.DtypeMXFP4}, [3]uint16{8, 128, 64}},
		{"TP1 four tokens (work just above grid)", motif.Shape{M: 4, N: 2 * 2944, K: 3072, Batch: 4, Groups: 128, In: plan.DtypeMXFP4}, [3]uint16{8, 128, 64}},
		{"TP1 64 tokens down (work >> grid)", motif.Shape{M: 64, N: 3072, K: 2944, Batch: 4, Groups: 128, In: plan.DtypeMXFP4, Flags: moe.FlagDown}, [3]uint16{8, 128, 64}},
		{"prefill (block 64)", motif.Shape{M: 8192, N: 2 * 2944, K: 3072, Batch: 4, Groups: 128, In: plan.DtypeMXFP4}, [3]uint16{64, 256, 64}},
	}
	for _, c := range cases {
		inst := facts.Instance{Kernel: moe.KernelMarlin, Tile: c.tile, Warps: 4, Stages: 4, Algo: bps}
		if c.tile[1] == 256 {
			inst.Warps = 8 // the 256-column thread tile ships with 256 threads only
		}
		off := marlin(t, c.s, inst)
		moe.MarlinStripes = true
		on := marlin(t, c.s, inst)
		moe.MarlinStripes = false
		r := moe.Routing{T: c.s.M, E: c.s.Groups, K: c.s.Batch}
		work := r.Tiles(int64(c.tile[0])) * math.Ceil(float64(c.s.N)/float64(c.tile[1]))
		kt := math.Ceil(float64(c.s.K) / float64(c.tile[2]))
		total := off.TCBF16 * off.Units // the GEMM's tensor work (round 3's units cover it exactly)
		perK := total / (work * kt)
		busy := on.TCBF16 / perK // the busiest CTA's k-tiles
		if on.Units*on.TCBF16 < total*(1-1e-12) {
			t.Errorf("%s: units %v x %v under the GEMM's %v: k-tiles left unrun", c.name, on.Units, on.TCBF16, total)
		}
		if busy >= work*kt/grid+1 || math.Abs(busy-math.Round(busy)) > 1e-9 {
			t.Errorf("%s: busiest CTA runs %v k-tiles, even share %v (kt %v): not balanced to a k-tile", c.name, busy, work*kt/grid, kt)
		}
		if (on.Units-1)*busy >= work*kt {
			t.Errorf("%s: %v units of %v k-tiles for %v k-tiles: an idle unit", c.name, on.Units, busy, work*kt)
		}
		if on.Grid != on.Units || on.Grid > grid {
			t.Errorf("%s: grid %v units %v, cap %v", c.name, on.Grid, on.Units, grid)
		}
		if rel(on.CC/on.TCBF16, off.CC/off.TCBF16) > 1e-12 {
			t.Errorf("%s: dequantisation per tensor work %v, round 3 %v", c.name, on.CC/on.TCBF16, off.CC/off.TCBF16)
		}
		split := math.Mod(busy, kt) != 0
		if want := map[bool]float64{true: 4, false: 2}[split]; on.Dep != want {
			t.Errorf("%s: dep %v, want %v (busiest CTA %v of %v k-tiles a tile)", c.name, on.Dep, want, busy, kt)
		}
		on.Units, on.Grid, on.TCBF16, on.CC, on.Dep = off.Units, off.Grid, off.TCBF16, off.CC, off.Dep
		// the stripes' lockstep serial path (amendment M) is the schedule's too; its laws are in lockstep_test.go
		on.SerialChain, on.SerialTrips, on.SerialSmem = 0, 0, 0
		if on != off {
			t.Errorf("%s: A9b changed more than the schedule:\n on  %+v\n off %+v", c.name, on, off)
		}
	}
}

// GIVEN gpt-oss's MXFP4 gate-up GEMM on Marlin at one block size
// WHEN amendment Q (MarlinIssue) prices its non-tensor work from the compiled k-loop
// THEN blocks of 8 and 16 rows, whose k-loops issue nearly the same instructions, cost nearly the same per
// tile although their tensor work differs by two; int4, whose decode is shorter, costs less than MXFP4; and
// a thread configuration that no release compiles is refused.
func TestMarlinIssueReadsTheCompiledKLoop(t *testing.T) {
	s := motif.Shape{M: 1, N: 2 * 768, K: 3072, Batch: 4, Groups: 128, In: plan.DtypeMXFP4}
	i8 := facts.Instance{Kernel: moe.KernelMarlin, Tile: [3]uint16{8, 128, 128}, Warps: 8, Stages: 4, Algo: 2}
	i16 := i8
	i16.Tile[0] = 16
	w8, w16 := marlin(t, s, i8), marlin(t, s, i16)
	if rel(w8.CC, w16.CC) > 0.05 || rel(2*w8.TCBF16, w16.TCBF16) > 1e-15 {
		t.Errorf("block 8 cc %v tensor %v, block 16 cc %v tensor %v", w8.CC, w8.TCBF16, w16.CC, w16.TCBF16)
	}
	q := s
	q.In, q.Flags = plan.DtypeINT4, moe.FlagScaleG32
	if w := marlin(t, q, i8); w.CC >= 0.9*w8.CC {
		t.Errorf("int4 issues %v, MXFP4 %v: want clearly less", w.CC, w8.CC)
	}
	bad := i8
	bad.Tile = [3]uint16{64, 128, 128}
	if _, err := moe.Marlin(bad, s, motif.Load{}, facts.KernelFacts{}, &motif.Env{SMs: 132}, nil); err == nil {
		t.Error("an uncompiled configuration was priced")
	}
}

// GIVEN triton_kernels' matmul_ogs on MXFP4 weights
// WHEN BLOCK_M is 16 or 128
// THEN both issue wgmma (the dot is transposed, so BLOCK_N decides), with tensor and decode overlapped.
func TestMatmulOGSMXFP4IssuesWGMMAAtEveryBlockM(t *testing.T) {
	s := motif.Shape{M: 512, N: 2 * 2944, K: 3072, Batch: 4, Groups: 128, In: plan.DtypeMXFP4}
	for _, bm := range []uint16{16, 128} {
		ws, err := moe.MatmulOGS(facts.Instance{Kernel: moe.KernelMatmulOGS, Tile: [3]uint16{bm, 256, 128}, Warps: 8, Stages: 3},
			s, motif.Load{}, facts.KernelFacts{Regs: 128}, &motif.Env{SMs: 132}, nil)
		if err != nil || len(ws) != 1 {
			t.Fatal(err, len(ws))
		}
		if ws[0].MMAV2 != 0 || ws[0].ILP != 2 {
			t.Errorf("BLOCK_M %d: MMAV2 %v ILP %v, want 0 and 2", bm, ws[0].MMAV2, ws[0].ILP)
		}
	}
}
