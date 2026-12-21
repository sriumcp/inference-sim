package moe_test

import (
	"math"
	"testing"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/facts"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/moe"
)

// GIVEN global tiles of kt k-tiles over a persistent grid
// WHEN SGLang's classic stripes (MarlinClassicStripes) partition them
// THEN every CTA runs iters = ⌈kt·global/grid⌉ k-tiles, the active CTAs cover all the k-tiles with
// none idle, and the busiest CTA never runs fewer k-tiles than under vLLM's DP + two-tile SK (the even
// share is a floor of both); and the busiest CTA's slices cover its k-tiles (each slice at most one
// tile's kt), opening at most two more than whole tiles, and grow with the tiles per CTA.
func TestMarlinClassicStripesAndSlicesHoldTheCountLaws(t *testing.T) {
	for _, grid := range []float64{132, 264} {
		for _, kt := range []float64{1, 4, 28, 56, 112} {
			prev := 0.0
			for global := 1.0; global <= 6*grid; global += 7 {
				busy, active, split := moe.MarlinClassicStripesOf(global, kt, grid)
				if busy != math.Ceil(kt*global/grid) || active*busy < global*kt || (active-1)*busy >= global*kt {
					t.Fatalf("classic g %v kt %v grid %v: busy %v active %v", global, kt, grid, busy, active)
				}
				if split != (math.Mod(busy, kt) != 0) {
					t.Fatalf("classic split %v for busy %v kt %v", split, busy, kt)
				}
				vb, _, _ := moe.MarlinStripesOf(global, kt, grid)
				if busy < kt*global/grid || vb < kt*global/grid {
					t.Fatalf("a partition under the even share: classic %v vllm %v share %v", busy, vb, kt*global/grid)
				}
				for _, classic := range []bool{true, false} {
					s, b := moe.MarlinSlicesOf(global, kt, grid, 8, classic)
					if b > s || b < 1 || s < 1 {
						t.Fatalf("g %v kt %v classic %v: slices %v blocks %v", global, kt, classic, s, b)
					}
					if classic && (s*kt < busy || s > math.Ceil(busy/kt)+1) {
						t.Fatalf("g %v kt %v: %v slices for %v k-tiles", global, kt, s, busy)
					}
					if !classic && global > grid && b < math.Floor(global/grid)-1 {
						t.Fatalf("g %v: vLLM's DP part loads a block per tile, %v blocks", global, b)
					}
				}
				s, _ := moe.MarlinSlicesOf(global, kt, grid, 8, true)
				if s+1 < prev {
					t.Fatalf("g %v kt %v: slices fell %v -> %v as tiles grew", global, kt, prev, s)
				}
				prev = max(prev, s)
			}
		}
	}
}

// GIVEN a Kimi-K2 int4 prefill Marlin GEMM (block 64) and the lockstep form (amendment M)
// WHEN the tokens per CTA grow (more row blocks over the same grid)
// THEN the launch's lockstep serial path grows with the slices each CTA runs (the restart and drain
// recur per tile), at one and at two resident CTAs per SM (the pricer's law that a co-resident CTA
// does not hide it is TestLockstepSerialPathIsNotHiddenByCoResidentCTAs), under either partition;
// with the form off the launch states none (today's price, bit for bit).
func TestMarlinLockstepPathScalesWithSlicesPerCTA(t *testing.T) {
	defer func(v bool) { moe.MarlinLockstep = v }(moe.MarlinLockstep)
	shape := func(m int64) motif.Shape {
		return motif.Shape{M: m, N: 2 * 256, K: 7168, Batch: 8, Groups: 384, In: plan.DtypeINT4, Flags: moe.FlagScaleG32}
	}
	inst := func(bps uint8, cfg facts.ConfigID) facts.Instance {
		return facts.Instance{Kernel: moe.KernelMarlin, Tile: [3]uint16{64, 256, 64}, Warps: 8, Stages: 4, Algo: bps, Config: cfg}
	}
	moe.MarlinLockstep = false
	if w := marlin(t, shape(8192), inst(1, 0)); w.SerialChain != 0 || w.SerialTrips != 0 || w.SerialSmem != 0 {
		t.Fatalf("form off states a serial path: %+v", w)
	}
	moe.MarlinLockstep = true
	// The bit reaches the motif: both partitions give the busiest CTA the same k-tiles
	// (part1·kt + ⌈kt·part2/grid⌉ = ⌈kt·global/grid⌉), so they differ in its slices and blocks alone.
	differ := false
	for m := int64(1024); m <= 32768; m += 1024 {
		v, c := marlin(t, shape(m), inst(1, 0)), marlin(t, shape(m), inst(1, moe.MarlinClassicStripes))
		if v.TCBF16 != c.TCBF16 {
			t.Errorf("M %d: the partitions gave the busiest CTA different k-tiles", m)
		}
		differ = differ || v.SerialChain != c.SerialChain
	}
	if !differ {
		t.Error("MarlinClassicStripes changed no launch's slices")
	}
	for _, cfg := range []facts.ConfigID{0, moe.MarlinClassicStripes} {
		for _, bps := range []uint8{1, 2} {
			small, big := marlin(t, shape(4096), inst(bps, cfg)), marlin(t, shape(32768), inst(bps, cfg))
			if small.SerialChain <= 0 || small.SerialTrips <= 0 || small.SerialSmem <= 0 {
				t.Fatalf("cfg %v bps %v: no serial path %+v", cfg, bps, small)
			}
			// per slice, the restart and drain cost the same at every token count: one first-stage
			// trip, the same barriers and bytes; per block, 2 trips and 3 barriers (amendment M.3)
			var perChain, perSmem []float64
			for _, m := range []int64{4096, 32768} {
				w := marlin(t, shape(m), inst(bps, cfg))
				global := moe.Routing{T: m, E: 384, K: 8}.Tiles(64) * 2
				sl, bl := moe.MarlinSlicesOf(global, 7168/64, float64(132*int(bps)), 2, cfg != 0)
				if rel(w.SerialTrips, sl+2*bl) > 1e-12 {
					t.Errorf("cfg %v M %d: trips %v, want %v slices + 2 x %v blocks", cfg, m, w.SerialTrips, sl, bl)
				}
				perChain = append(perChain, (w.SerialChain-3*bl)/sl)
				perSmem = append(perSmem, w.SerialSmem/sl)
			}
			if rel(perChain[0], perChain[1]) > 1e-12 || rel(perSmem[0], perSmem[1]) > 1e-12 {
				t.Errorf("cfg %v bps %v: per-slice barriers %v, bytes %v differ with the tokens", cfg, bps, perChain, perSmem)
			}
			r := big.SerialSmem / small.SerialSmem // smem traffic is per slice only
			if r < 4 || r > 12 {
				t.Errorf("cfg %v bps %v: 8x the tokens gave %vx the slices' serial traffic", cfg, bps, r)
			}
			// the barriers and trips recur per slice too (plus per block, which grows no faster)
			if big.SerialChain < 0.5*r*small.SerialChain || big.SerialTrips < 0.5*r*small.SerialTrips {
				t.Errorf("cfg %v bps %v: barriers %v -> %v, trips %v -> %v for %vx the slices", cfg, bps,
					small.SerialChain, big.SerialChain, small.SerialTrips, big.SerialTrips, r)
			}
		}
	}
}

// GIVEN the Humming motif over Kimi-K2.5's TP8 w13 at an 8192-token prefill (persistent, equal-work)
// WHEN the lockstep form (amendment M) is on
// THEN without warp specialization the tile restart's barriers and trips move from the per-unit chain
// to the lockstep serial path, conserved (chain + serial is the same count), and nothing else changes;
// a warp-specialized config (its producer prefetches the next tile) is unchanged, bit for bit.
func TestHummingLockstepOnlyWithoutWarpSpecialization(t *testing.T) {
	defer func(v bool) { moe.MarlinLockstep = v }(moe.MarlinLockstep)
	s := motif.Shape{M: 8192, N: 512, K: 7168, Batch: 8, Groups: 384, In: plan.DtypeINT4, Flags: moe.FlagScaleG32}
	run := func(in facts.Instance, on bool) motif.Work {
		moe.MarlinLockstep = on
		w, err := moe.Humming(in, s, motif.Load{}, facts.KernelFacts{}, &motif.Env{SMs: 132}, nil)
		if err != nil || len(w) != 1 {
			t.Fatalf("%+v: %v", in, err)
		}
		return w[0]
	}
	ws := facts.Instance{Kernel: moe.KernelHumming, Tile: [3]uint16{96, 256, 64}, Stages: 4, Warps: 12, Algo: 1, Config: moe.HummingWarpSpec}
	if run(ws, true) != run(ws, false) {
		t.Error("the lockstep form changed a warp-specialized Humming launch")
	}
	for _, in := range []facts.Instance{
		{Kernel: moe.KernelHumming, Tile: [3]uint16{96, 256, 64}, Stages: 4, Warps: 4, Algo: 1},
		{Kernel: moe.KernelHumming, Tile: [3]uint16{96, 256, 64}, Stages: 4, Warps: 4, Algo: 1, Config: moe.HummingMMASync},
	} {
		off, on := run(in, false), run(in, true)
		if on.SerialChain <= 0 || on.SerialTrips <= 0 || on.UGdep != 0 {
			t.Errorf("%+v: no lockstep path: %+v", in, on)
		}
		if on.UChain+on.SerialChain != off.UChain || on.SerialTrips != off.UGdep {
			t.Errorf("%+v: chain %v+%v, trips %v; off %v, %v", in, on.UChain, on.SerialChain, on.SerialTrips, off.UChain, off.UGdep)
		}
		on.UChain, on.UGdep, on.SerialChain, on.SerialTrips = off.UChain, off.UGdep, 0, 0
		if on != off {
			t.Errorf("%+v: the form changed more than the restart's path", in)
		}
	}
}
