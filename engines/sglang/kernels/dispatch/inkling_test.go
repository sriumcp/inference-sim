// Original to blis-sglang.

package dispatch

import (
	"testing"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/dispatch"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/dispatch/rules"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/facts"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/coll"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/motifs"
)

func sumOf(tokens, conv int64, ranks int32, flags uint32) *dispatch.Query {
	var q dispatch.Query
	q.Desc.Kind, q.Ctx.SMs = dispatch.ProblemCollective, 148
	s := &q.Desc.Shape
	s.M, s.N, s.K, s.In, s.Flags = tokens, 6144, conv, plan.DtypeBF16, flags
	s.Coll.Group, s.Coll.Bytes = ranks, tokens*6144*2
	return &q
}

// GIVEN the sums of a layer's outputs in the symmetric buffer
// WHEN the step grows across the rows of SGLang's table for eight ranks (_AR_TUNED_TP8, inkling_all_reduce.py:128-158)
// THEN the blocks are the listed ones, a step between two rows taking the larger row's; a sum from elsewhere is copied in and out.
func TestSymmetricAllReduceTakesTheListedBlocks(t *testing.T) {
	for _, c := range []struct {
		tokens int64
		blocks uint16
	}{{1, 1}, {2, 1}, {16, 2}, {768, 8}, {769, 32}, {1024, 32}, {1025, 16}, {2048, 32}, {3000, 48}, {8192, 96}, {8193, 64}, {20000, 64}} {
		if in := choose(t, symmetric, sumOf(c.tokens, 0, 8, coll.FlagInPlace)); in.Kernel != coll.KernelMulticastAR || in.Algo != coll.AlgoInPlace || in.Split != c.blocks {
			t.Errorf("%d tokens: %+v, want %d blocks", c.tokens, in, c.blocks)
		}
	}
	if in := choose(t, symmetric, sumOf(8192, 0, 8, 0)); in.Kernel != coll.KernelSymmAR || in.Split != 8 {
		t.Errorf("a sum outside the buffer: %+v", in)
	}
}

// GIVEN the kernels that convolve the sum they make
// WHEN a step of each size asks for one
// THEN up to 96 tokens each token has a block, from 3072 on the streaming kernel runs in the blocks its bands name, and a size
// neither takes, or another group, is refused.
func TestConvolvedAllReduceFollowsTheBands(t *testing.T) {
	rule := AllReduce(false, func(*dispatch.Query, dispatch.Env) (dispatch.KernelChoice, error) {
		t.Fatal("NCCL asked for a sum with a convolution")
		return dispatch.KernelChoice{}, nil
	})
	for _, c := range []struct {
		tokens int64
		algo   uint8
		blocks uint16
	}{{1, coll.AlgoMulticastPush, 1}, {96, coll.AlgoMulticastPush, 96}, {3072, coll.AlgoInPlace, 36}, {4096, coll.AlgoInPlace, 33},
		{6144, coll.AlgoInPlace, 36}, {8192, coll.AlgoInPlace, 33}, {16384, coll.AlgoInPlace, 96}} {
		if in := choose(t, rule, sumOf(c.tokens, 4, 8, coll.FlagNorm)); in.Kernel != coll.KernelMulticastAR || in.Algo != c.algo || in.Split != c.blocks {
			t.Errorf("%d tokens: %+v, want algorithm %d in %d blocks", c.tokens, in, c.algo, c.blocks)
		}
	}
	for name, q := range map[string]*dispatch.Query{"97 tokens": sumOf(97, 4, 8, 0), "3071 tokens": sumOf(3071, 4, 8, 0), "four ranks": sumOf(16, 4, 4, 0)} {
		if c, err := rule(q, nil); err == nil {
			t.Errorf("%s: %+v, want a refusal", name, c.Instance())
		}
	}
}

func biasedQuery(batch, queries, kv, window int64) *dispatch.Query {
	var q dispatch.Query
	q.Desc.Kind, q.Ctx.SMs, q.Row = dispatch.ProblemAttention, 148, facts.Row{Arch: "sm_100a"}
	s := &q.Desc.Shape
	s.Batch, s.M, s.K, s.N, s.Groups, s.In, s.Spread = batch, queries, max(queries, 8192), 128, 8<<16|kv, plan.DtypeBF16, 1024
	s.Wide = [3]int64{queries, s.K, batch}
	if window > 0 {
		s.Flags = motifs.FlagWindowed | uint32(window)<<motifs.WindowShift
	}
	return &q
}

// GIVEN attention with a relative bias over a full cache and behind a window of 512
// WHEN the batch or the prompt grows
// THEN the free SMs split the keys, up to 128 ways over the pool and 5 over the window (num_splits_heuristic,
// flash_attn/cute/interface.py:311-323), until the blocks fill the device; without a bias, or on an fp8 cache, it is refused.
func TestFA4SplitsTheKeysOverFreeSMs(t *testing.T) {
	for _, c := range []struct {
		batch, queries, kv, window int64
		split                      uint16
	}{{1, 1, 1, 0, 128}, {8, 1, 1, 0, 18}, {16, 1, 1, 0, 9}, {1, 1, 2, 512, 5}, {16, 1, 2, 512, 4}, {1, 8192, 1, 0, 1}, {1, 2048, 1, 0, 2}} {
		if in := choose(t, fa4, biasedQuery(c.batch, c.queries, c.kv, c.window)); in.Kernel != motifs.KernelFA4Bias || in.Split != c.split {
			t.Errorf("%+v: %+v", c, in)
		}
	}
	bare, small := biasedQuery(1, 1, 1, 0), biasedQuery(1, 1, 1, 0)
	bare.Desc.Shape.Spread, small.Desc.Shape.In = 0, plan.DtypeFP8
	for _, q := range []*dispatch.Query{bare, small} {
		if _, err := fa4(q, nil); err == nil {
			t.Errorf("%+v: not refused", q.Desc.Shape)
		}
	}
}

// GIVEN the bf16 experts under Inkling's own functions and under SGLang's shared kernel
// WHEN the routed rows cross 6144
// THEN the first moves from 16 rows a block to 128, and the second stays on its own configuration.
func TestInklingMoEBlocksFollowTheRoutedRows(t *testing.T) {
	at := func(tokens int64, version string) facts.Instance {
		q := fiQuery(dispatch.ProblemGroupedGEMM, tokens, 768, 6144, 0)
		q.Desc.Shape.Batch, q.Desc.Shape.Groups = 6, 256
		q.Row = facts.Row{Arch: "sm_100a", Version: version}
		return choose(t, rules.Rule(tritonMoE), q)
	}
	if few, many := at(1024, InklingMoE), at(1025, InklingMoE); few.Tile != [3]uint16{16, 128, 128} || many.Tile != [3]uint16{128, 256, 64} {
		t.Errorf("1024 tokens %+v, 1025 %+v", few, many)
	}
	if own, shared := at(8192, InklingMoE), at(8192, ""); own.Tile == shared.Tile {
		t.Errorf("both run %+v", own.Tile)
	}
}
