package moe_test

import (
	"math"
	"testing"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/facts"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/moe"
)

// GIVEN fused_moe_kernel's grid (fused_moe.py:950-964@3b3ffc97): cdiv(EM, BLOCK_SIZE_M) x cdiv(N, BLOCK_SIZE_N)
// with EM the aligned buffer (tokens·k + E·(BM−1)), capped at tokens·k·BM when the GEMM's A has fewer rows
// than BLOCK_SIZE_M, and tokens·k·BM under naive block assignment
// WHEN 12 tokens (top_k 8, 256 experts, BM 16) run w13 (A = the 12 tokens) and w2 (A = the 96 rows), and when
// 2 tokens run naive
// THEN 12 tokens launch 96 m-blocks for both GEMMs (96 rows under 256 experts: the buffer itself is capped at
// rows·BM, so the A-rows cap never binds beyond it), 40 tokens the full aligned buffer, 2 naive tokens 16.
func TestFusedMoEGrid(t *testing.T) {
	inst := facts.Instance{Kernel: moe.KernelFusedMoE, Tile: [3]uint16{16, 128, 128}, Warps: 4, Stages: 3}
	for _, c := range []struct {
		m      int64
		flags  uint32
		n, k   int64
		mblock float64
	}{
		{12, 0, 768, 3072, 96},
		{12, moe.FlagDown, 3072, 384, 96},
		{40, 0, 768, 3072, 260}, // (320 rows + 256·15 padding) / 16
		{2, moe.FlagNaive, 768, 3072, 16},
	} {
		s := motif.Shape{M: c.m, N: c.n, K: c.k, Batch: 8, Groups: 256, In: plan.DtypeFP8, Flags: c.flags | moe.BlockFlags(128)}
		ws, err := moe.FusedMoE(inst, s, motif.Load{}, facts.KernelFacts{}, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		nt := float64((c.n + 127) / 128)
		if ws[0].Grid != c.mblock*nt {
			t.Errorf("M %d flags %#x: grid %.0f, want %.0f x %.0f", c.m, c.flags, ws[0].Grid, c.mblock, nt)
		}
	}
}

// GIVEN topk_sigmoid with a correction bias over fp32 logits (round 3's fused_topk_bias)
// WHEN the token count grows past a CTA's four rows
// THEN one CTA per four tokens, every logit read once in 4 bytes, the bias once, k ids and weights per token.
func TestTopkSigmoidCounts(t *testing.T) {
	for _, m := range []int64{1, 4, 5, 512} {
		ws, err := moe.TopkSigmoid(facts.Instance{}, motif.Shape{M: m, Batch: 8, Groups: 256, In: plan.DtypeFP32}, motif.Load{}, facts.KernelFacts{}, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		if g, hbm := float64((m+3)/4), float64(m*256*4+256*4+m*8*8); ws[0].Grid != g || ws[0].HBM != hbm {
			t.Errorf("M %d: grid %.0f hbm %.0f, want %.0f %.0f", m, ws[0].Grid, ws[0].HBM, g, hbm)
		}
	}
}

// GIVEN Triton's sm_90 MMA rule and vLLM's SWAP_AB for fp8 (utils.py:874-879@3b3ffc97: BLOCK_SIZE_M < 64 and
// BLOCK_SIZE_N >= 64 compute tl.dot(b, a), so the MMA's M side is BLOCK_SIZE_N)
// WHEN Layer 2 states no compiled facts, and when it states the MMA kind
// THEN a 16x64 tile issues wgmma (swapped: M 64), an 8x32 tile mma.sync (unswapped M 8), a 64x128 tile wgmma;
// a stated kind wins over the rule.
func TestFusedMoEMMAKind(t *testing.T) {
	for _, c := range []struct {
		bm, bn uint16
		f      facts.KernelFacts
		v2     float64
	}{
		{16, 64, facts.KernelFacts{}, 0},
		{8, 32, facts.KernelFacts{}, 1},
		{64, 128, facts.KernelFacts{}, 0},
		{16, 64, facts.KernelFacts{Regs: 56, Smem: 41984, MMA: facts.MMAMMASync}, 1},
	} {
		inst := facts.Instance{Kernel: moe.KernelFusedMoE, Tile: [3]uint16{c.bm, c.bn, 128}, Warps: 4, Stages: 3}
		s := motif.Shape{M: 1, N: 768, K: 3072, Batch: 8, Groups: 256, In: plan.DtypeFP8, Flags: moe.FlagNaive | moe.BlockFlags(128)}
		ws, err := moe.FusedMoE(inst, s, motif.Load{}, c.f, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		if ws[0].MMAV2 != c.v2 {
			t.Errorf("%dx%d facts %+v: mma_v2 %v, want %v", c.bm, c.bn, c.f, ws[0].MMAV2, c.v2)
		}
	}
}

// GIVEN fused_moe_kernel over bf16 weights, one expert and rows that fill the tiles
// WHEN it runs, and when the same product runs over block-FP8 weights
// THEN it does two operations a multiply-accumulate in bf16, reads each weight and input element once in two bytes and writes the
// rows, nothing is rescaled outside the matrix instruction, and it moves nearly twice the bytes; a tile of fewer than 64 rows runs
// on mma.sync, as a block-FP8 one does on a GPU that swaps nothing, there in fp16; and a shape with both formats is refused.
func TestFusedMoEOverUnquantizedWeights(t *testing.T) {
	const m, n, k = 128, 512, 6144
	run := func(tile [3]uint16, algo uint8, in plan.Dtype, blk int64) (motif.Work, error) {
		s := motif.Shape{M: m, N: n, K: k, Batch: 1, Groups: 1, In: in, Flags: moe.BlockFlags(blk)}
		ws, err := moe.FusedMoE(facts.Instance{Kernel: moe.KernelFusedMoE, Tile: tile, Warps: 4, Stages: 3, Algo: algo}, s, motif.Load{}, facts.KernelFacts{}, nil, nil)
		if err != nil {
			return motif.Work{}, err
		}
		return ws[0], nil
	}
	big, small := [3]uint16{64, 64, 32}, [3]uint16{16, 64, 64}
	for _, c := range []struct {
		tile [3]uint16
		sync float64
	}{{big, 0}, {small, 1}} {
		w, err := run(c.tile, moe.AlgoUnswapped, plan.DtypeBF16, 0)
		if err != nil {
			t.Fatal(err)
		}
		q, err := run(c.tile, 0, plan.DtypeFP8, 128)
		if err != nil {
			t.Fatal(err)
		}
		if w.TCBF16*w.Units != 2*m*n*k || w.TCFP8 != 0 || w.CC != 0 || w.MMAV2 != c.sync {
			t.Errorf("tile %v: %v bf16 and %v fp8 tensor operations, %v others, mma.sync %v", c.tile, w.TCBF16*w.Units, w.TCFP8, w.CC, w.MMAV2)
		}
		if w.HBM != 2*(n*k+m*k+m*n) || w.HBM < 1.8*q.HBM || w.HBM > 2*q.HBM {
			t.Errorf("tile %v: %v bytes, block-FP8 %v", c.tile, w.HBM, q.HBM)
		}
	}
	if w, err := run(small, moe.AlgoUnswapped, plan.DtypeFP8, 128); err != nil || w.TCBF16*w.Units != 2*m*n*k || w.TCFP8 != 0 || w.MMAV2 != 1 {
		t.Errorf("block-FP8 unswapped: %+v, %v", w, err)
	}
	if w, err := run(small, 0, plan.DtypeFP8, 128); err != nil || w.TCFP8*w.Units != 2*m*n*k || w.TCBF16 != 0 || w.MMAV2 != 0 {
		t.Errorf("block-FP8 swapped: %+v, %v", w, err)
	}
	for in, blk := range map[plan.Dtype]int64{plan.DtypeBF16: 128, plan.DtypeFP8: 0} {
		if _, err := run(big, 0, in, blk); err == nil {
			t.Errorf("%q weights with a scale block of %d run", in, blk)
		}
	}
}

// GIVEN fused_moe_kernel over block-FP8 weights on a GPU that swaps its operands, one expert
// WHEN the model is deeper, a tile is only partly filled, or the tile's depth step is less than a line of the L2
// THEN every depth step costs the same clocks on top of a fixed start and end; an empty row of a tile takes the tile's time but is
// not read; and a step of half a line takes each line twice from the L2, not from the HBM.
func TestFusedMoEOverBlockScaledWeightsCountsItsDepthSteps(t *testing.T) {
	run := func(tile [3]uint16, m, k int64) motif.Work {
		s := motif.Shape{M: m, N: 512, K: k, Batch: 1, Groups: 1, In: plan.DtypeFP8, Flags: moe.BlockFlags(128)}
		ws, err := moe.FusedMoE(facts.Instance{Kernel: moe.KernelFusedMoE, Tile: tile, Warps: 4, Stages: 3}, s, motif.Load{}, facts.KernelFacts{}, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		return ws[0]
	}
	line, half := [3]uint16{64, 64, 128}, [3]uint16{16, 256, 64}
	for _, tile := range [][3]uint16{line, half} {
		a, b, c := run(tile, 64, 2048).UClocks, run(tile, 64, 4096).UClocks, run(tile, 64, 6144).UClocks
		if step := b - a; step <= 0 || math.Abs(step-(c-b)) > 1e-6*step || a <= step {
			t.Errorf("tile %v: %g, %g and %g clocks at 2,048, 4,096 and 6,144 deep", tile, a, b, c)
		}
	}
	full, part := run(line, 64, 4096), run(line, 40, 4096)
	if part.UClocks != full.UClocks || part.Grid != full.Grid {
		t.Errorf("a tile of 40 rows takes %g clocks on %g CTAs, one of 64 %g on %g", part.UClocks, part.Grid, full.UClocks, full.Grid)
	}
	if part.HBM >= full.HBM || part.L2 >= full.L2 {
		t.Errorf("a tile of 40 rows reads %g bytes (%g from the L2), one of 64 %g (%g)", part.HBM, part.L2, full.HBM, full.L2)
	}
	if w := run(half, 16, 4096); w.L2 < 1.7*w.HBM {
		t.Errorf("a step of half a line takes %g bytes from the L2 for %g of the HBM", w.L2, w.HBM)
	}
}
