package moe_test

import (
	"math"
	"testing"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/facts"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/moe"
)

func hummingRun(t *testing.T, in facts.Instance, s motif.Shape) motif.Work {
	t.Helper()
	w, err := moe.Humming(in, s, motif.Load{}, facts.KernelFacts{}, &motif.Env{SMs: 132}, nil)
	if err != nil || len(w) != 1 {
		t.Fatalf("%+v over %+v: %v", in, s, err)
	}
	return w[0]
}

// GIVEN the Humming motif over a down GEMM (K 256) and a gate_up GEMM (K 7168), each tiled
// 16x256x64 with 4 stages and launched with whole tiles (no split)
// WHEN it runs without warp specialization, with mma.sync, and warp-specialized
// THEN without warp specialization the share of the CTA's traffic on its own latency path is the
// k-blocks every tile drains and refills serially, min(k-blocks, stages-1) of the tile's k-blocks
// (3/4 at K 256, 3/112 at K 7168), with either MMA; a warp-specialized CTA's producer prefetches
// across tiles, so none of its traffic is serial.
func TestHummingSerialisesTheDrainedStagesWithoutWarpSpecialization(t *testing.T) {
	for _, k := range []int64{256, 7168} {
		s := motif.Shape{M: 64, N: 7168, K: k, Batch: 1, Groups: 384, In: plan.DtypeINT4, Flags: moe.FlagScaleG32}
		kb := float64(k / 64)
		want := math.Min(kb, 3) / kb
		plain := facts.Instance{Kernel: moe.KernelHumming, Tile: [3]uint16{16, 256, 64}, Stages: 4, Warps: 4, Algo: 1}
		ms := plain
		ms.Config = moe.HummingMMASync
		ws := plain
		ws.Config, ws.Warps = moe.HummingWarpSpec, 8
		if a, b := hummingRun(t, plain, s).MemSerial, hummingRun(t, ms, s).MemSerial; math.Abs(a-want) > 1e-12 || a != b {
			t.Errorf("K %d: serial share %v (mma.sync %v), want %v", k, a, b, want)
		}
		if c := hummingRun(t, ws, s).MemSerial; c != 0 {
			t.Errorf("K %d: warp-specialized serial share %v, want 0", k, c)
		}
	}
}

// GIVEN the Humming motif over one shape (128 rows, N 512, K 7168, 384 experts, top-8) and one
// warp-specialized 64x256x128 configuration of 3 warpgroups
// WHEN the weight is int4 with bf16 group scales, MXFP4 with bf16 activations, and MXFP4 with
// block-FP8 activations (FlagActFP8)
// THEN the tensor work is the same count of operations, on the bf16 pipe for 16-bit activations
// and on the fp8 pipe for 8-bit ones; the dequant count per weight element is 15/8 for int4,
// 19/8 for e2m1 to bf16, and 10/8 for the fused e2m1 to e4m3 plus one promotion FFMA per
// accumulator per 128-wide input-scale group; 8-bit activations read less than 16-bit ones; the
// fragment chain of 8-bit activations is one wait per 16 of each math warp's N per k-block instead
// of one per 16 of K; and block-FP8 activations over an int4 weight are refused.
func TestHummingPricesMXFP4AndBlockFP8Activations(t *testing.T) {
	const K, bm, bn, bk = 7168, 64, 256, 128
	shape := func(in plan.Dtype, flags uint32) motif.Shape {
		return motif.Shape{M: 128, N: 512, K: K, Batch: 8, Groups: 384, In: in, Flags: flags}
	}
	in := facts.Instance{Kernel: moe.KernelHumming, Tile: [3]uint16{bm, bn, bk}, Stages: 4, Warps: 12, Algo: 1,
		Config: moe.HummingWarpSpec}
	i4 := hummingRun(t, in, shape(plan.DtypeINT4, moe.FlagScaleG32))
	f4 := hummingRun(t, in, shape(plan.DtypeMXFP4, 0))
	a8 := hummingRun(t, in, shape(plan.DtypeMXFP4, moe.FlagActFP8))
	if i4.TCBF16 == 0 || f4.TCBF16 != i4.TCBF16 || a8.TCFP8 != i4.TCBF16 || a8.TCBF16 != 0 || f4.TCFP8 != 0 {
		t.Errorf("tensor work: int4 %v/%v mxfp4 %v/%v a8 %v/%v (bf16/fp8)", i4.TCBF16, i4.TCFP8, f4.TCBF16, f4.TCFP8, a8.TCBF16, a8.TCFP8)
	}
	if r := f4.CC / i4.CC; math.Abs(r-19.0/15) > 1e-12 {
		t.Errorf("mxfp4/int4 dequant %v, want 19/15", r)
	}
	if r, want := a8.CC/i4.CC, (float64(K)*10/8+bm*float64((K+127)/128))/(float64(K)*15/8); math.Abs(r-want) > 1e-12 {
		t.Errorf("a8/int4 dequant %v, want %v", r, want)
	}
	if !(a8.HBM < f4.HBM && a8.L2 < f4.L2) {
		t.Errorf("8-bit activations read %v/%v, 16-bit %v/%v", a8.HBM, a8.L2, f4.HBM, f4.L2)
	}
	// Per k-block: 16-bit activations wait bk/16 = 8 times, 8-bit ones bn/(8 math warps)/16 = 2.
	if f4.UChain != i4.UChain {
		t.Errorf("chain: mxfp4 %v int4 %v, want the same 16-bit fragment chain", f4.UChain, i4.UChain)
	}
	// The busiest CTA's k-blocks, from its tensor work shared by its two consumer warpgroups.
	busy := math.Round(a8.TCFP8 * 2 / float64(2*bm*bn*bk))
	if d, want := f4.UChain-a8.UChain, busy*float64(bk/16-bn/8/16); busy < 1 || d != want {
		t.Errorf("chain: 16-bit minus 8-bit %v, want %v (%v k-blocks of 8 - 2 waits)", d, want, busy)
	}
	if _, err := moe.Humming(in, shape(plan.DtypeINT4, moe.FlagScaleG32|moe.FlagActFP8), motif.Load{}, facts.KernelFacts{}, &motif.Env{SMs: 132}, nil); err == nil {
		t.Error("block-FP8 activations over int4 accepted")
	}
}

// GIVEN a grouped GEMM of block-FP8 activations over MXFP4 weights, its experts split evenly over 1, 2 or 8 ranks
// WHEN a group's tokens are routed
// THEN the ranks together read and write what one rank with every expert would: splitting the experts moves no more bytes.
func TestHummingRanksShareTheBytes(t *testing.T) {
	in := facts.Instance{Kernel: moe.KernelHumming, Tile: [3]uint16{32, 128, 128}, Stages: 4, Warps: 12, Algo: 1, Config: moe.HummingWarpSpec | moe.HummingGrouped}
	for _, down := range []uint32{0, moe.FlagDown} {
		bytes := func(ranks int64) float64 {
			s := motif.Shape{M: 512, N: 7168, K: 3072, Batch: 6, Groups: 384, In: plan.DtypeMXFP4, Flags: moe.FlagActFP8 | moe.EPFlags(ranks) | down}
			return float64(ranks) * hummingRun(t, in, s).HBM
		}
		one := bytes(1)
		for _, ranks := range []int64{2, 8} {
			if got := bytes(ranks); math.Abs(got/one-1) > 1e-9 {
				t.Errorf("%d ranks move %v bytes, one %v", ranks, got, one)
			}
		}
	}
}
