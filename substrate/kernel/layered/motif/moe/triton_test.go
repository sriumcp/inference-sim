package moe_test

import (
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
