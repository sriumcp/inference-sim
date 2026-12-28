package moe_test

import (
	"testing"

	"github.com/inference-sim/inference-sim/engines/vllm/kernels/moe"
	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
)

// GIVEN fused_marlin_moe's block-size loop (marlin_moe.py:309-319@3b3ffc97)
// WHEN the routed rows per local expert cross 0.9 of a block
// THEN the block is the first of 8, 16, 32, 48, 64 that holds them below 0.9, else 64; a rank
// with a quarter of the experts sizes by its share of the tokens.
func TestBlockSizeMFollowsTheRowsPerExpert(t *testing.T) {
	for _, c := range []struct{ tokens, topk, local, global, want int64 }{
		{1, 4, 128, 128, 8},
		{230, 4, 128, 128, 8},  // 7.19 rows per expert < 7.2
		{231, 4, 128, 128, 16}, // 7.22 >= 0.9 x 8
		{460, 4, 128, 128, 16},
		{461, 4, 128, 128, 32},
		{1382, 4, 128, 128, 48},
		{1383, 4, 128, 128, 64},
		{8192, 4, 128, 128, 64},
		{231, 4, 32, 128, 16}, // M = ceil(231·32/128) = 58: 7.25 rows per local expert
		{228, 4, 32, 128, 8},  // M = 57: 7.125

	} {
		if got := moe.BlockSizeM(c.tokens, c.topk, c.local, c.global); got != c.want {
			t.Errorf("tokens %d topk %d experts %d/%d: block %d, want %d", c.tokens, c.topk, c.local, c.global, got, c.want)
		}
	}
}

// GIVEN triton_kernels v3.5.1's default opt flags for an sm_90 MXFP4 matmul_ogs
// WHEN the rows per expert and the output width vary
// THEN block_m is the next power of two of rows // experts clamped to [16, 128], block_n is 256
// above 128 columns and the next power of two (at least 16) below, block_k 128, 8 warps, and the
// stages are the shared memory over the stage's bytes, at most 4.
func TestOptFlagsFollowTritonKernels(t *testing.T) {
	const optin = 232448
	for _, c := range []struct {
		rows, n        int64
		bm, bn, stages int64
	}{
		{4, 5760, 16, 256, 4},
		{4 * 1024, 5760, 32, 256, 4},
		{4 * 8192, 2880, 128, 256, 4}, // 49152 B a stage: 4 fit
		{4 * 4096, 2880, 128, 256, 4},
		{4 * 64, 96, 16, 128, 4},
		{4 * 64, 64, 16, 64, 4},
	} {
		f, err := moe.OptFlags(c.rows, 128, c.n, plan.DtypeMXFP4, optin, false)
		if err != nil {
			t.Fatal(err)
		}
		if f.BlockM != c.bm || f.BlockN != c.bn || f.BlockK != 128 || f.Warps != 8 || f.Stages != c.stages {
			t.Errorf("rows %d n %d: %+v, want block_m %d block_n %d stages %d", c.rows, c.n, f, c.bm, c.bn, c.stages)
		}
	}
	f, err := moe.OptFlags(4*8192, 128, 2880, plan.DtypeMXFP4, 100*1024, false)
	if err != nil || f.Stages != 2 {
		t.Errorf("99 KB of shared memory: %+v %v, want 2 stages", f, err)
	}
}

// GIVEN determine_exec_config for a gpt-oss Marlin GEMM (MXFP4, group 32, 132 SMs, 227 KB opt-in)
// WHEN the kernel's register count rises, or the routed rows fall below the grid
// THEN fewer CTAs fit per SM (the register file binds: 4, the cap, at 64 registers, 2 at 201 for
// thread_m_blocks 1), and a step with little work gets the work's share of the SMs: one token's
// 4 rows over 1536 columns favour the narrow 64-column tile, 24 x 16 = 384 slices over 132 SMs, 2.
func TestMarlinExecReadsRegistersAndWork(t *testing.T) {
	const sms, optin = 132, 232448
	regs := func(r int64) func(moe.ThreadConfig) (int64, error) {
		return func(moe.ThreadConfig) (int64, error) { return r, nil }
	}
	exec := func(rows, n, block, r int64) moe.Exec {
		e, err := moe.MarlinExec(rows, n, 3072, block, 4, 32, sms, optin, regs(r))
		if err != nil {
			t.Fatal(err)
		}
		return e
	}
	lo, hi := exec(8192*4, 5888, 16, 64), exec(8192*4, 5888, 16, 201)
	if lo.BlocksPerSM != 4 || hi.BlocksPerSM != 2 {
		t.Errorf("64 registers: %+v; 201: %+v; want 4 and 2 CTAs per SM", lo, hi)
	}
	one := exec(4, 1536, 8, 64)
	if one.BlocksPerSM != 2 || one.Config != (moe.ThreadConfig{K: 128, N: 64, Threads: 128}) {
		t.Errorf("one token: %+v, want the 128x64 tile at 2 CTAs per SM", one)
	}
	if moe.MarlinConfig(8, one.Config) == moe.MarlinConfig(16, one.Config) {
		t.Error("block 8 and block 16 share a compiled template key")
	}
}
