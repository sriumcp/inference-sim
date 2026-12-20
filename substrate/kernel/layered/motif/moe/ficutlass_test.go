package moe_test

import (
	"math"
	"testing"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/facts"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/moe"
)

var fiEnv = &motif.Env{SMs: 132}

func fiShape(t, n, k, ep int64, flags uint32) motif.Shape {
	return motif.Shape{M: t, N: n, K: k, Batch: 8, Groups: 256, In: plan.DtypeFP8, Out: plan.DtypeBF16,
		Flags: flags | moe.BlockFlags(128) | moe.EPFlags(ep)}
}

// GIVEN uniform routing of T tokens (top 8 of 256 experts) and a rank holding L = 256/ep of them
// WHEN the rank's statistics are taken
// THEN its rows are T·8·L/256 and its expected active experts and bm-tiles are 1/ep of one rank's that holds all
// 256: every expert's count is Binomial(T, 8/256) whatever the placement (metamorphic in ep).
func TestRoutingLocalExpertsScaleWithTheRank(t *testing.T) {
	for _, T := range []int64{1, 7, 64, 1000} {
		all := moe.Routing{T: T, E: 256, K: 8}
		for _, ep := range []int64{2, 8, 32} {
			r := moe.Routing{T: T, E: 256, K: 8, L: 256 / ep}
			if got, want := r.LocalPairs(), float64(T*8)/float64(ep); math.Abs(got-want) > 1e-9*want {
				t.Errorf("T %d ep %d: rows %g, want %g", T, ep, got, want)
			}
			for _, pair := range [][2]float64{{r.Active(), all.Active()}, {r.Tiles(16), all.Tiles(16)}, {r.Tiles(128), all.Tiles(128)}} {
				if math.Abs(pair[0]*float64(ep)-pair[1]) > 1e-9*pair[1] {
					t.Errorf("T %d ep %d: %g x %d != %g", T, ep, pair[0], ep, pair[1])
				}
			}
		}
	}
}

// GIVEN FlashInfer runMoe's prologue choice (cutlass_fused_moe_kernels.cuh:560-650@0.7.6.post1): one fused sort
// for at most 256 tokens with top-k in {1,2,4,6,8}, else the three prefix-sum kernels; and the empty-rank pad
// kernel only under expert parallelism without all-to-all (:4496-4504)
// WHEN the prologue runs at 256 and 257 tokens, at ep 1 and 8
// THEN 256 tokens launch 1 sort kernel, 257 launch 3, and ep 8 adds exactly one launch.
func TestFIPrologueLaunches(t *testing.T) {
	for _, c := range []struct{ t, ep, want int64 }{{256, 1, 1}, {257, 1, 3}, {256, 8, 2}, {257, 8, 4}} {
		ws, err := moe.FIPrologue(facts.Instance{}, fiShape(c.t, 0, 0, c.ep, 0), motif.Load{}, facts.KernelFacts{}, fiEnv, nil)
		if err != nil {
			t.Fatal(err)
		}
		if int64(len(ws)) != c.want {
			t.Errorf("T %d ep %d: %d launches, want %d", c.t, c.ep, len(ws), c.want)
		}
	}
}

// GIVEN the block-scale grouped GEMM over a rank's experts (persistent DeepGEMM-JIT, one CTA per SM; tokens tiled
// by block_m, or by block_n under swap-AB)
// WHEN it runs at growing token counts, at expert parallelism 1 and 8, both GEMMs of the MiniMax-M2.5 shape
// THEN the first launch is the 1x128 quantization and the second the GEMM; the GEMM's grid never exceeds the SMs;
// its tensor work covers at least the rank's real rows (2·rows·N·K) and the padded tiles (never less); its weight
// bytes grow with the tokens (more active experts) and never exceed the rank's experts' weights; at ep 8 the rank
// moves at most 1/8 of the ep-1 weight bytes plus nothing more.
func TestFIGroupedGEMMLaws(t *testing.T) {
	const n, k = 3072, 3072
	for _, inst := range []facts.Instance{
		{Kernel: moe.KernelFIGroupedGEMM, Tile: [3]uint16{128, 16, 128}, Algo: moe.AlgoSwapAB},
		{Kernel: moe.KernelFIGroupedGEMM, Tile: [3]uint16{64, 96, 128}},
		{Kernel: moe.KernelFIGroupedGEMM, Tile: [3]uint16{128, 128, 128}},
	} {
		prev := map[int64]float64{}
		for _, T := range []int64{1, 8, 64, 512, 4096} {
			for _, ep := range []int64{1, 8} {
				ws, err := moe.FIGroupedGEMM(inst, fiShape(T, n, k, ep, 0), motif.Load{}, facts.KernelFacts{}, fiEnv, nil)
				if err != nil {
					t.Fatal(err)
				}
				if len(ws) != 2 || ws[0].TCFP8 != 0 || ws[1].TCFP8 == 0 {
					t.Fatalf("launches %+v", ws)
				}
				g := ws[1]
				if g.Grid > 132 || g.Grid > g.Units {
					t.Errorf("%v T %d ep %d: grid %g of %g units", inst.Tile, T, ep, g.Grid, g.Units)
				}
				rows := float64(T*8) / float64(ep)
				if tc := g.TCFP8 * g.Units; tc < 2*rows*n*k*(1-1e-12) {
					t.Errorf("%v T %d ep %d: tensor work %g below the real rows' %g", inst.Tile, T, ep, tc, 2*rows*n*k)
				}
				wmax := float64(256/ep) * n * k * (1 + 4.0/(128*128))
				if g.HBM-rows*k-rows*n*2 > wmax*(1+1e-12) {
					t.Errorf("%v T %d ep %d: weight bytes %g above the rank's %g", inst.Tile, T, ep, g.HBM, wmax)
				}
				if p, ok := prev[ep]; ok && g.HBM < p {
					t.Errorf("%v T %d ep %d: bytes fell %g -> %g", inst.Tile, T, ep, p, g.HBM)
				}
				prev[ep] = g.HBM
			}
		}
	}
}

// GIVEN expandInputRows of the block-scale path (the unquantized bf16 activation: FlashInferExperts passes no
// a1q_scale, flashinfer_cutlass_moe.py:387-396@3b3ffc97)
// WHEN 64 tokens expand to a rank's rows at ep 1 and ep 8
// THEN the bytes are the tokens' bf16 rows read plus the rank's bf16 rows written (2 bytes per element, not
// round 3's 1).
func TestFIExpandMovesBF16Rows(t *testing.T) {
	for _, ep := range []int64{1, 8} {
		ws, err := moe.FIExpand(facts.Instance{}, fiShape(64, 0, 3072, ep, 0), motif.Load{}, facts.KernelFacts{}, fiEnv, nil)
		if err != nil {
			t.Fatal(err)
		}
		rows := float64(64*8) / float64(ep)
		if want := 64*3072*2 + rows*3072*2; ws[0].HBM != want {
			t.Errorf("ep %d: %g bytes, want %g", ep, ws[0].HBM, want)
		}
	}
}

// GIVEN experts that do not divide over the ranks
// WHEN any FlashInfer CUTLASS motif is costed
// THEN it is refused, never priced.
func TestFIRefusesUnevenPlacement(t *testing.T) {
	s := fiShape(8, 3072, 3072, 512, 0)
	s.Groups = 256
	if _, err := moe.FIPrologue(facts.Instance{}, s, motif.Load{}, facts.KernelFacts{}, fiEnv, nil); err == nil {
		t.Error("256 experts over 512 ranks priced")
	}
	s = fiShape(8, 3072, 3072, 8, 0)
	s.Groups = 260
	if _, err := moe.FIPrologue(facts.Instance{}, s, motif.Load{}, facts.KernelFacts{}, fiEnv, nil); err == nil {
		t.Error("260 experts over 8 ranks priced")
	}
}

// GIVEN every power-of-two expert-parallel width up to 2^14
// WHEN it is stated in a shape's flags
// THEN it reads back exactly, leaves bits 24-31 (the engine's kernel tag, motif/csa TagShift) and the block-edge
// and MoE flag bits clear; widths that are not powers of two are not stateable.
func TestEPFlagsRoundTripOutsideTheKernelTag(t *testing.T) {
	for ep := int64(1); ep < 1<<15; ep *= 2 {
		f := moe.EPFlags(ep)
		if got := moe.EPOf(f); got != ep || !moe.EPWidthOK(ep) {
			t.Errorf("ep %d: read back %d (ok %v)", ep, got, moe.EPWidthOK(ep))
		}
		if f&0xff000000 != 0 || f&(moe.BlockFlags(128)|moe.FlagDown|moe.FlagBias) != 0 {
			t.Errorf("ep %d: flags %#x overlap the kernel tag, block edge or MoE flags", ep, f)
		}
	}
	for _, ep := range []int64{0, 3, 6, 12, 1 << 15} {
		if moe.EPWidthOK(ep) {
			t.Errorf("ep %d stateable", ep)
		}
	}
}
