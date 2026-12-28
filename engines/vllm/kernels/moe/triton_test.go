package moe_test

import (
	"strings"
	"testing"

	"github.com/inference-sim/inference-sim/engines/vllm/kernels/moe"
	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/dispatch"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/dispatch/rules"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/layeredtest"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/layeredtest/r3"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/op"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/op/forward"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/op/forward/experts"
)

// GIVEN try_get_optimal_moe_config for block-FP8 on an H200 (fused_moe.py:1594-1659@3b3ffc97)
// WHEN a tuned file exists for (E, N, fp8_w8a8, [128,128]) and when none does
// THEN the file's entry nearest the token count runs (the smaller key on a tie), BLOCK_SIZE_K capped at the
// block; without a file get_default_config: BLOCK_SIZE_M 16 up to 64 tokens then 64, BLOCK_SIZE_N 64 up to 8
// tokens (4 stages up to 4) else the block's 128 with 3 stages, 4 warps.
func TestTritonConfigSelection(t *testing.T) {
	for _, c := range []struct {
		m, e, n    int64
		src        string
		bm, bn, st int64
	}{
		{1, 256, 384, "default", 16, 64, 4},
		{4, 256, 384, "default", 16, 64, 4},
		{5, 256, 384, "default", 16, 64, 3},
		{8, 256, 384, "default", 16, 64, 3},
		{9, 256, 384, "default", 16, 128, 3},
		{64, 256, 384, "default", 16, 128, 3},
		{65, 256, 384, "default", 64, 128, 3},
		{8192, 256, 384, "default", 64, 128, 3},
		{1, 256, 256, "E=256,N=256,device_name=NVIDIA_H200,dtype=fp8_w8a8,block_shape=[128,128].json", 8, 32, 4},
		{3, 256, 256, "E=256,N=256,device_name=NVIDIA_H200,dtype=fp8_w8a8,block_shape=[128,128].json", 8, 32, 5},    // tie 2|4: 2
		{6, 256, 256, "E=256,N=256,device_name=NVIDIA_H200,dtype=fp8_w8a8,block_shape=[128,128].json", 8, 64, 4},    // tie 4|8: 4
		{20, 256, 256, "E=256,N=256,device_name=NVIDIA_H200,dtype=fp8_w8a8,block_shape=[128,128].json", 16, 128, 3}, // tie 16|24: 16
	} {
		got, src := moe.SelectTritonConfig(c.m, c.e, c.n, 128)
		if src != c.src || got.BM != c.bm || got.BN != c.bn || got.Stages != c.st || got.BK != 128 || got.Warps != 4 {
			t.Errorf("M %d E %d N %d: %+v from %s, want BM %d BN %d stages %d from %s", c.m, c.e, c.n, got, src, c.bm, c.bn, c.st, c.src)
		}
	}
}

// GIVEN refine_fp8_moe_block_shape (oracle/fp8.py:317-344@3b3ffc97) for a 128 x 128 checkpoint
// WHEN the per-rank intermediate divides the block, or not
// THEN no refinement (128), else gcd(128, intermediate, hidden) when at least 32, else none possible.
func TestRefinedBlock(t *testing.T) {
	for _, c := range []struct {
		i, h, want int64
		ok         bool
	}{{384, 3072, 128, true}, {192, 3072, 64, true}, {1536 / 8, 6144, 64, true}, {160, 3072, 32, true}, {208, 3072, 128, false}, {200, 3072, 128, false}} {
		if g, ok := moe.RefinedBlock(c.i, c.h); g != c.want || ok != c.ok {
			t.Errorf("I %d H %d: %d %v, want %d %v", c.i, c.h, g, ok, c.want, c.ok)
		}
	}
}

// GIVEN MiniMax-M2.5's experts at TP 4 lowered and costed for every token count from 1 to 4096
// WHEN the token count grows
// THEN the w13 and w2 launches never lose tensor work in total, nor CTAs while the config is unchanged (more
// rows never price fewer tiles; a config change to a wider tile may launch fewer CTAs),
// and moe_align_block_size runs exactly when tokens·top_k·4 > experts (naive block assignment below,
// fused_moe.py:1787-1797@3b3ffc97).
func TestTritonExpertsMonotoneInTokens(t *testing.T) {
	c0 := layeredtest.Chip(t)
	me := &motif.Env{Chip: c0, SMs: c0.SMCount}
	prev := map[string][2]float64{}
	var prevCfg moe.TunedTile
	for m := 1; m <= 4096; m = m*5/4 + 1 {
		o, probs := lower(t, minimaxEntry(4), tritonRows, [2]float64{float64(m), 0})
		h := r3.NewHarness(t, o.Rows(), rules.Chooser{moe.Rules(), streamSet})
		ws := tritonWorks(t, h, probs, me)
		cfg, _ := moe.SelectTritonConfig(int64(m), mmExperts, mmInter/4, 128)
		cfg.M = 0
		align := false
		gi := 0
		for i := range probs {
			if probs[i].Desc.Kind == dispatch.ProblemScan {
				align = true
			}
		}
		if want := int64(m)*mmTopK*4 > mmExperts; align != want {
			t.Errorf("M %d: alignment %v, want %v", m, align, want)
		}
		for i, p := range probs {
			if p.Desc.Kind != dispatch.ProblemGroupedGEMM {
				continue
			}
			w := ws[launchIndex(probs, i)]
			name := []string{"w13", "w2"}[gi]
			gi++
			cur := [2]float64{w.Units, w.TCFP8 * w.Units}
			sameCfg := cfg == prevCfg
			if p0, ok := prev[name]; ok && ((sameCfg && cur[0] < p0[0]) || cur[1] < p0[1]*(1-1e-12)) {
				t.Errorf("M %d %s: units %.0f tensor work %.4g after %.0f %.4g", m, name, cur[0], cur[1], p0[0], p0[1])
			}
			prev[name] = cur
		}
		prevCfg = cfg
	}
}

// launchIndex is the work vector of problem i: every problem of this sequence is one launch, except the Triton
// alignment scan, which is two (moe_align, count_and_sort) above the small-batch bound.
func launchIndex(probs []op.Problem, i int) int {
	n := 0
	for j := 0; j < i; j++ {
		n++
		if probs[j].Desc.Kind == dispatch.ProblemScan {
			n++
		}
	}
	return n
}

// GIVEN a Triton experts entry whose ForwardRows omit the quantization row, and one with MXFP4 weights
// WHEN Layer 5 lowers them
// THEN it refuses, naming the missing row or the format: no launch is priced on another row.
func TestTritonExpertsRefuse(t *testing.T) {
	p := &plan.PoolPlan{Forward: []plan.LoweredLayer{minimaxEntry(4)}, ForwardRows: []plan.KernelImpl{rowRouting, rowAct}}
	o, err := forward.New(p)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = o.Counts(&p.Forward[0], &op.Counts{Tokens: 1, Padded: 1, Launch: plan.LaunchEager}, nil); err == nil ||
		!strings.Contains(err.Error(), "per_token_group_fp8_quant") {
		t.Fatalf("missing quant row: %v", err)
	}
	l := minimaxEntry(4)
	l.Shape.Format = experts.MXFP4
	p = &plan.PoolPlan{Forward: []plan.LoweredLayer{l}, ForwardRows: []plan.KernelImpl{rowRouting, rowAct, rowQuant}}
	if o, err = forward.New(p); err != nil {
		t.Fatal(err)
	}
	if _, err = o.Counts(&p.Forward[0], &op.Counts{Tokens: 1, Padded: 1, Launch: plan.LaunchEager}, nil); err == nil ||
		!strings.Contains(err.Error(), "block-FP8") {
		t.Fatalf("MXFP4 on the Triton row: %v", err)
	}
}

// GIVEN the experts of a 256-expert model of hidden size 6144 on 8 and 4 ranks, whose down configurations on H200 name TMA at
// 1024 and 3072 tokens and not at 512 (nor, at 512 wide, 1023) or 4096
// WHEN the token count grows
// THEN the second GEMM reads sorted rows from where 1024 is the nearest entry to where 4096 is, a tie going to the lower; its
// blocks keep the first GEMM's rows there; and a hidden size under 4096, or a size with no such file, never does.
func TestTheSortedDownWindowFollowsTheNearestConfiguration(t *testing.T) {
	for _, x := range []struct{ experts, inter, hidden, from, to int64 }{
		{256, 256, 6144, 769, 3584}, {256, 512, 6144, 1024, 3584}, {256, 256, 3072, 0, 0}, {256, 384, 6144, 0, 0}, {128, 256, 6144, 0, 0}} {
		if from, to := moe.SortedDownTokens(x.experts, x.inter, x.hidden, 128); from != x.from || to != x.to {
			t.Errorf("%+v: from %d to %d", x, from, to)
		}
	}
}
