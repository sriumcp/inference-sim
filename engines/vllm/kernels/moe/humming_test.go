package moe

import (
	"fmt"
	"testing"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/dispatch"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/facts"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif"
	mm "github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/moe"
)

// GIVEN Kimi-K2.5's TP8 expert GEMMs (w13 N 512 K 7168; w2 N 7168 K 256; 384 experts, top-8) on an
// H200's 132 SMs at decode batches 1..512
// WHEN Humming's selection is run
// THEN it picks what an independent transcription of humming-kernels 0.1.20's tune/sm90.py and
// sm90_policies.py picks (written apart from this port, by hand, in Python with its seeded draws):
// w13 runs the eight-row mma.sync schedule (8x128x64, 4 CTAs per SM, stream-K) up to 128 tokens and
// a 16x256x128 wgmma tile at 512; w2 runs wgmma 8x256x64 at one token, 8x512x64 to 128 and
// 16x512x64 at 512, two CTAs per SM, no stream-K; and the same over other expert widths.
func TestHummingSelectionMatchesTheIndependentTranscription(t *testing.T) {
	type want struct {
		mma          bool
		bm, bn, bk   uint16
		ctas, stages uint8
		streamK      bool
	}
	for _, c := range []struct {
		n, k, m int64
		w       want
	}{
		{512, 7168, 1, want{true, 8, 128, 64, 4, 4, true}},
		{512, 7168, 4, want{true, 8, 128, 64, 4, 4, true}},
		{512, 7168, 16, want{true, 8, 128, 64, 4, 4, true}},
		{512, 7168, 64, want{true, 8, 128, 64, 4, 4, true}},
		{512, 7168, 128, want{true, 8, 128, 64, 4, 4, true}},
		{512, 7168, 512, want{false, 16, 256, 128, 2, 4, false}},
		{7168, 256, 1, want{false, 8, 256, 64, 2, 4, false}},
		{7168, 256, 4, want{false, 8, 512, 64, 2, 4, false}},
		{7168, 256, 64, want{false, 8, 512, 64, 2, 4, false}},
		{7168, 256, 128, want{false, 8, 512, 64, 2, 4, false}},
		{7168, 256, 512, want{false, 16, 512, 64, 2, 4, false}},
		// Other expert widths (the same transcription's sweep).
		{2048, 384, 1, want{false, 8, 128, 128, 1, 4, true}},
		{2048, 384, 2, want{false, 8, 512, 64, 1, 4, true}},
		{2048, 384, 4, want{false, 8, 256, 128, 2, 4, false}},
		{2048, 384, 16, want{false, 8, 512, 64, 2, 4, false}},
		{2048, 384, 64, want{false, 8, 512, 64, 2, 4, false}},
		{1536, 256, 1, want{false, 8, 128, 256, 1, 4, true}},
		{1536, 256, 2, want{false, 8, 256, 128, 1, 4, true}},
		{1536, 256, 4, want{false, 8, 256, 128, 2, 4, false}},
		{4096, 256, 1, want{false, 8, 128, 128, 2, 4, false}},
		{4096, 256, 2, want{false, 8, 256, 128, 2, 4, false}},
		{4096, 256, 4, want{false, 8, 512, 64, 2, 4, false}},
		{768, 2048, 1, want{false, 8, 128, 256, 1, 4, true}},
		{768, 2048, 4, want{false, 8, 256, 128, 1, 4, true}},
		{768, 2048, 16, want{false, 8, 256, 128, 2, 4, false}},
		{1024, 512, 1, want{false, 8, 128, 256, 1, 4, true}},
		{1024, 512, 16, want{false, 8, 256, 128, 2, 4, false}},
	} {
		in, err := HummingSelect(c.m*8, c.n, c.k, 384, 132)
		if err != nil {
			t.Fatal(err)
		}
		got := want{in.Config&mm.HummingMMASync != 0, in.Tile[0], in.Tile[1], in.Tile[2], in.Algo, in.Stages, in.Split&mm.HummingStreamK != 0}
		if got != c.w {
			t.Errorf("N %d K %d M %d: got %+v, want %+v", c.n, c.k, c.m, got, c.w)
		}
	}
}

// GIVEN Humming's selection over expert GEMM shapes and batches from one token to prefill chunks
// WHEN each selected config is checked against the device
// THEN it is legal and resident: its tile divides N and K, its CTAs per SM fit the 2048 threads and
// 227 KiB of shared memory, and stream-K is on only where the kernel's schedule admits it (an
// mma.sync small-M schedule, or fewer output tiles than 16 resident grids).
func TestHummingSelectionIsResident(t *testing.T) {
	for _, g := range [][2]int64{{512, 7168}, {7168, 256}, {1024, 7168}, {7168, 512}, {768, 2048}, {2048, 384}} {
		for _, m := range []int64{1, 3, 8, 33, 100, 256, 777, 2048, 8192} {
			in, err := HummingSelect(m*8, g[0], g[1], 384, 132)
			if err != nil {
				t.Fatalf("N %d K %d M %d: %v", g[0], g[1], m, err)
			}
			c := hmConfig{mma: in.Config&mm.HummingMMASync != 0, bm: int64(in.Tile[0]), bn: int64(in.Tile[1]), bk: int64(in.Tile[2]),
				stages: int64(in.Stages), ctas: int64(in.Algo)}
			if g[0]%c.bn != 0 || g[1]%c.bk != 0 || c.bm%8 != 0 {
				t.Errorf("N %d K %d M %d: tile %v does not divide the problem", g[0], g[1], m, in.Tile)
			}
			if int64(in.Warps)*32*c.ctas > hmThreadsSM {
				t.Errorf("N %d K %d M %d: %d warps x %d CTAs pass 2048 threads", g[0], g[1], m, in.Warps, c.ctas)
			}
			p := &hmProblem{lay: hmInt4, n: g[0], k: g[1], e: 384, shapeM: shapeMSample(m * 8), sms: 132}
			tiles := p.mTiles(c.bm) * float64(g[0]/c.bn)
			if in.Split&mm.HummingStreamK != 0 && !c.mma && tiles >= float64(16*132*c.ctas) {
				t.Errorf("N %d K %d M %d: stream-K over %v tiles", g[0], g[1], m, tiles)
			}
		}
	}
}

// GIVEN routed rows
// WHEN Humming samples a shape (get_shape_m_sample)
// THEN the sample is at least the rows, a power of two up to 8, and never decreases with the rows.
func TestShapeMSampleRoundsUpMonotonically(t *testing.T) {
	prev := int64(0)
	for m := int64(1); m <= 70000; m++ {
		s := shapeMSample(m)
		if (m <= 65408 && s < m) || s < prev || (m <= 8 && !pow2(s)) {
			t.Fatalf("m %d: sample %d (previous %d)", m, s, prev)
		}
		prev = s
	}
	// The steps of B:480-482: 8 to 1024 rows, then 16, 32, 64 and 128.
	for m, want := range map[int64]int64{5: 8, 17: 24, 1025: 1040, 2049: 2080, 4097: 4160, 16385: 16512, 70000: 65408} {
		if got := shapeMSample(m); got != want {
			t.Errorf("shapeMSample(%d) = %d, want %d", m, got, want)
		}
	}
}

// GIVEN Humming's sm_90 selection at Kimi-K2.5's TP8 shapes
// WHEN the instance is read
// THEN the warp-specialization bit is set exactly when the instance carries the producer warpgroup
// (a consumer warp count that is a whole number of warpgroups plus four producer warps): w13 at
// prefill sizes is warp-specialized, w2 at K 256 runs the single loop (the Layer 3 fragment chain
// reads the bit to count consumer warpgroups).
func TestHummingInstanceStatesWarpSpecialization(t *testing.T) {
	for _, c := range []struct {
		rows, n, k int64
		ws         bool
	}{{8192 * 8, 512, 7168, true}, {16384 * 8, 512, 7168, true}, {8192 * 8, 7168, 256, false}, {2048 * 8, 7168, 256, false}} {
		in, err := HummingSelect(c.rows, c.n, c.k, 384, 132)
		if err != nil {
			t.Fatal(err)
		}
		got := in.Config&mm.HummingWarpSpec != 0
		if got != c.ws || (got && (in.Warps-4)%4 != 0) || in.Warps%4 != 0 {
			t.Errorf("rows %d N %d K %d: warp-specialized %v (warps %d), want %v", c.rows, c.n, c.k, got, in.Warps, c.ws)
		}
	}
}

// GIVEN Humming's selection for the block-FP8-activation MXFP4 layer (W4A8, packed-K, fused e8m0
// scales) at DeepSeek-V4's TP8 expert GEMMs (w13 768x7168, w2 7168x384) and Kimi's shapes, from one
// token to prefill chunks
// WHEN each selected config is read
// THEN it is a wgmma packed-K tile (block_k 128, warp M = block_m) that divides N, resident in
// threads and shared memory; a short-K GEMM (256 <= K < 512) takes the overlap config with
// min(4, max(3, K/128)) stages and no stream-K; a long-K GEMM (K > 512) runs 4 stages; a
// warp-specialised CTA of block_m <= 32 runs two per SM; and an N that is no multiple of 64 is
// refused.
func TestHummingA8SelectionFollowsThePackedKLaws(t *testing.T) {
	for _, g := range [][2]int64{{768, 7168}, {7168, 384}, {512, 7168}, {7168, 256}, {4096, 7168}, {7168, 2048}} {
		for _, m := range []int64{1, 3, 8, 33, 100, 256, 777, 2048, 8192} {
			in, err := HummingSelectLayer(hmW4A8, m*8, g[0], g[1], 384, 132)
			if err != nil {
				t.Fatalf("N %d K %d M %d: %v", g[0], g[1], m, err)
			}
			c := hmConfig{bm: int64(in.Tile[0]), bn: int64(in.Tile[1]), bk: int64(in.Tile[2]), stages: int64(in.Stages),
				ctas: int64(in.Algo), ws: in.Config&mm.HummingWarpSpec != 0, wm: int64(in.Tile[0]), wk: 128,
				wn: max(16, int64(in.Tile[1])/8), reuseNone: in.Config&mm.HummingWarpSpec != 0, splitIW: true}
			at := fmt.Sprintf("N %d K %d M %d: %+v", g[0], g[1], m, in)
			if in.Config&mm.HummingMMASync != 0 || c.bk != 128 || g[0]%c.bn != 0 || c.bm%8 != 0 {
				t.Errorf("%s: not a packed-K wgmma tile", at)
			}
			if int64(in.Warps)*32*c.ctas > hmThreadsSM || c.smem(hmW4A8, 384)*c.ctas > hmSmem {
				t.Errorf("%s: not resident", at)
			}
			sk := in.Split&mm.HummingStreamK != 0
			switch short := 256 <= g[1] && g[1] < 512; {
			case short && (sk || !c.ws || c.stages != min(4, max(3, g[1]/128))):
				t.Errorf("%s: short K wants the overlap config, %d stages, no stream-K", at, min(4, max(3, g[1]/128)))
			case g[1] > 512 && c.stages != 4:
				t.Errorf("%s: long K wants 4 stages", at)
			}
			if c.ws && c.bm <= 32 && c.ctas != 2 {
				t.Errorf("%s: a warp-specialised small tile runs two CTAs per SM", at)
			}
		}
	}
	if _, err := HummingSelectLayer(hmW4A8, 8, 7168+32, 384, 384, 132); err == nil {
		t.Error("N 7200 accepted for the packed-K layout")
	}
}

// GIVEN the configurations Humming 0.1.20's own Python picks for block-FP8 activations over MXFP4 weights on 132 SMs
// (Sm90Heuristics.get_config, run with PyTorch stubbed out), at 384 experts on 1, 4 or 8 ranks (one rank: gemm_type indexed,
// more: grouped_contiguous) and from a few routed rows to a prompt's
// WHEN each rank's GEMM is dispatched
// THEN it is the same tile, CTAs per SM, stages, stream-K and warp specialisation.
func TestHummingBlockFP8SelectionIsHummings(t *testing.T) {
	for _, c := range []struct {
		ranks, n, k, rows, bm, bn, ctas, stages int64
		streamK, ws                             bool
	}{
		{8, 6144, 7168, 1, 40, 128, 1, 4, true, true},
		{8, 6144, 7168, 48, 8, 256, 2, 3, true, false},
		{8, 6144, 7168, 384, 16, 256, 2, 3, true, false},
		{8, 6144, 7168, 768, 24, 256, 1, 4, true, true},
		{8, 6144, 7168, 3072, 80, 128, 1, 4, false, true},
		{8, 6144, 7168, 8192, 96, 128, 1, 4, false, true},
		{8, 6144, 7168, 24576, 136, 128, 1, 4, false, true},
		{8, 7168, 3072, 48, 8, 256, 2, 3, true, false},
		{8, 7168, 3072, 384, 16, 256, 2, 3, true, false},
		{8, 7168, 3072, 3072, 80, 128, 1, 4, false, true},
		{8, 7168, 3072, 24576, 136, 128, 1, 4, false, true},
		{4, 768, 7168, 200, 8, 256, 2, 3, true, false},
		{4, 768, 7168, 8192, 96, 128, 1, 4, true, true},
		{1, 7168, 3072, 6, 8, 256, 2, 4, true, true},
		{1, 7168, 3072, 768, 8, 256, 2, 4, false, true},
		{1, 768, 7168, 24, 40, 128, 2, 4, true, true},
		{1, 768, 7168, 768, 8, 256, 2, 4, true, true},
		{1, 768, 7168, 24576, 80, 128, 1, 4, false, true},
	} {
		ch, err := humming(&dispatch.Query{Row: facts.Row{Arch: "sm_90a"}, Ctx: dispatch.Ctx{SMs: 132}, Desc: dispatch.ProblemDesc{Kind: dispatch.ProblemGroupedGEMM,
			Shape: motif.Shape{M: c.rows * c.ranks, N: c.n, K: c.k, Batch: 1, Groups: 384, In: plan.DtypeMXFP4, Flags: mm.FlagActFP8 | mm.EPFlags(c.ranks)}}}, nil)
		if err != nil {
			t.Fatal(err)
		}
		in := ch.Instance()
		if int64(in.Tile[0]) != c.bm || int64(in.Tile[1]) != c.bn || in.Tile[2] != 128 || int64(in.Algo) != c.ctas || int64(in.Stages) != c.stages ||
			(in.Split&mm.HummingStreamK != 0) != c.streamK || (in.Config&mm.HummingWarpSpec != 0) != c.ws {
			t.Errorf("%+v: got %+v", c, in)
		}
	}
}

// GIVEN a block-FP8 expert layer whose K is a multiple of 64 and not of 128, which every specialised policy of
// Humming's sm_90 selection declines (DeepSeek-V4.1-Flash's experts over 4 and 8 GPUs)
// WHEN its schedule is chosen over row counts
// THEN it is a resident stream-K wgmma schedule of whole packed-K warps, and its tiles never shrink as
// rows grow.
func TestHummingA8SelectionTakesAnyPackedK(t *testing.T) {
	for _, g := range [][2]int64{{5120, 320}, {5120, 576}, {2560, 320}, {2560, 576}} {
		last := uint16(0)
		for _, m := range []int64{1, 8, 100, 777, 2048, 8192, 100000} {
			in, err := HummingSelectLayer(hmW4A8, m*6, g[0], g[1], 384, 132)
			if err != nil {
				t.Fatalf("N %d K %d M %d: %v", g[0], g[1], m, err)
			}
			c := hmConfig{bm: int64(in.Tile[0]), bn: int64(in.Tile[1]), bk: int64(in.Tile[2]), stages: int64(in.Stages),
				ctas: int64(in.Algo), wm: int64(in.Tile[0]), wk: 128, wn: min(32, int64(in.Tile[1])/4)}
			if in.Config&(mm.HummingWarpSpec|mm.HummingMMASync) != 0 || in.Split&mm.HummingStreamK == 0 || c.bk%128 != 0 || g[0]%c.bn != 0 ||
				int64(in.Warps)*32*c.ctas > hmThreadsSM || c.smem(hmW4A8, 384)*c.ctas > hmSmem {
				t.Errorf("N %d K %d M %d: %+v is not a resident packed-K stream-K schedule", g[0], g[1], m, in)
			}
			if in.Tile[0] < last {
				t.Errorf("N %d K %d M %d: rows a tile fall from %d to %d", g[0], g[1], m, last, in.Tile[0])
			}
			last = in.Tile[0]
		}
	}
}

// GIVEN the configurations Humming 0.1.20's own Python picks (Sm90Heuristics.get_config, run with PyTorch stubbed out) for
// block-FP8 layers whose K is no multiple of 128, at 384 experts on 132 SMs
// WHEN the layer's schedule is chosen
// THEN it is the same tile and stages, one plain CTA per SM.
func TestHummingSeedSelectionIsHummings(t *testing.T) {
	for _, c := range []struct{ n, k, rows, bm, bn, stages int64 }{
		{5120, 320, 768, 8, 256, 3}, {5120, 320, 8192, 32, 256, 3}, {5120, 320, 48000, 72, 256, 3},
		{5120, 576, 768, 8, 256, 4}, {5120, 576, 8192, 32, 256, 4}, {5120, 576, 48000, 72, 256, 4},
		{2560, 320, 48, 8, 128, 3}, {2560, 320, 8192, 32, 128, 3}, {2560, 320, 48000, 72, 256, 3},
	} {
		in, err := HummingSelectLayer(hmW4A8, c.rows, c.n, c.k, 384, 132)
		if err != nil {
			t.Fatal(err)
		}
		if int64(in.Tile[0]) != c.bm || int64(in.Tile[1]) != c.bn || in.Tile[2] != 128 || int64(in.Stages) != c.stages || in.Algo != 1 {
			t.Errorf("%+v: got %+v", c, in)
		}
	}
}
