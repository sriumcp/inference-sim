package csa_test

import (
	"slices"
	"testing"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan/shapeflag"
	"github.com/inference-sim/inference-sim/substrate/contracts/kernel"
	"github.com/inference-sim/inference-sim/substrate/contracts/units"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/facts"
	mcsa "github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/csa"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/op"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/op/forward"
)

// asRows is sparse's index, two attentions and metadata after a drafter's chain, with KVHeads kv and, if fp4, 4-bit index keys.
func asRows(t *testing.T, chain, kv int, fp4 bool) (*forward.Lowerer, []plan.LoweredLayer) {
	t.Helper()
	_, ls := sparse(t, 0, 0)
	p := &plan.PoolPlan{ForwardRows: rows, Forward: []plan.LoweredLayer{ls[0], ls[1], ls[2], ls[4]}}
	p.Drafts.Chain = chain
	for i := range p.Forward {
		p.Forward[i].Shape.KVHeads = kv
	}
	if fp4 {
		p.Forward[0].Shape.Format = units.QuantFormat{PayloadBits: 4, ScaleBits: 8, BlockElements: 32}
	}
	o, err := forward.New(p)
	if err != nil {
		t.Fatal(err)
	}
	return o, p.Forward
}

func sameProblems(a, b []op.Problem) bool {
	return slices.EqualFunc(a, b, func(x, y op.Problem) bool { return x.Row == y.Row && x.Desc == y.Desc })
}

func launchesOf(ps []op.Problem, k facts.KernelID) (n int) {
	for _, x := range kernels(ps) {
		if x == k {
			n++
		}
	}
	return n
}

// GIVEN an engine that attends decodes and verifies as query rows of their own and prompts with FlashMLA's sparse prefill
// WHEN a step holds decodes or verifies alone
// THEN it lowers as one whose every token is a row; WHEN it holds a prompt alone THEN no launch is the decode's, a gather
// precedes the prefill, and the metadata plans no decode tiles.
func TestPromptsLeaveTheDecodeKernelsAndDecodesKeepThem(t *testing.T) {
	const chain = 3
	o, ls := asRows(t, chain, shapeflag.PromptRows, false)
	ref, rs := asRows(t, chain, shapeflag.TokenRows, false)
	for _, reqs := range []int{1, 24} {
		for _, s := range []*op.Shape{listed(reqs, 1, 9000), listed(reqs, chain+1, 9000),
			{Counts: listed(reqs, chain+1, 9000).Counts, Verifies: kernel.DecodeTotals{Count: reqs, Width: chain + 1, Context: int64(reqs * 9004), Longest: 9004}}} {
			for i := range ls {
				if a, b := problems(t, o, &ls[i], s), problems(t, ref, &rs[i], s); len(a) == 0 || !sameProblems(a, b) {
					t.Errorf("%d requests of %d tokens, %s: %+v, as rows %+v", reqs, s.Tokens, ls[i].Role, a, b)
				}
			}
		}
	}
	for _, n := range []int{200, 8192} {
		s := listed(1, n, 9000)
		for i := range ls {
			ps := problems(t, o, &ls[i], s)
			if launchesOf(ps, mcsa.KernelFMLADecode) != 0 {
				t.Errorf("a prompt of %d, %s: runs the decode kernel", n, ls[i].Role)
			}
			if ls[i].Role == plan.RoleSparseMLA && (launchesOf(ps, mcsa.KernelFMLAPrefill) != 1 || len(ps) < 2) {
				t.Errorf("a prompt of %d: attention launches %v, want one sparse prefill after its gathers", n, kernels(ps))
			}
		}
	}
}

// GIVEN such an engine and a step of prompts beside verifies
// WHEN the attention is lowered THEN it makes the launches of the verifies alone and those of the prompts alone.
func TestAMixedStepRunsBothKernels(t *testing.T) {
	const chain = 3
	o, ls := asRows(t, chain, shapeflag.PromptRows, false)
	both := listed(5, chain+1, 9000)
	both.Prefill = append(both.Prefill, listed(1, 500, 0).Prefill...)
	both.Tokens += 500
	for _, i := range []int{1, 2} {
		ps := problems(t, o, &ls[i], both)
		if launchesOf(ps, mcsa.KernelFMLADecode) != 1 || launchesOf(ps, mcsa.KernelFMLAPrefill) != 1 {
			t.Errorf("entry %d: launches %v, want one decode and one prefill", i, kernels(ps))
		}
	}
}

// GIVEN such an engine's index
// WHEN one prompt of at least 8,192 tokens runs eagerly over fp8 keys
// THEN its keys are gathered, once, and scored where they lie together; a shorter prompt, two prompts, a captured step or
// 4-bit keys keep the paged kernel (dsv4/indexer.py:688-770@v0.5.17).
func TestOnlyALoneLongPromptIsScoredOffItsPages(t *testing.T) {
	for _, c := range []struct {
		name    string
		reqs, n int
		launch  plan.Launch
		fp4     bool
		off     bool
	}{
		{"a long prompt", 1, 8192, plan.LaunchEager, false, true},
		{"a token short", 1, 8191, plan.LaunchEager, false, false},
		{"two prompts", 2, 8192, plan.LaunchEager, false, false},
		{"captured", 1, 8192, plan.LaunchPiecewise, false, false},
		{"4-bit keys", 1, 8192, plan.LaunchEager, true, false},
	} {
		o, ls := asRows(t, 0, shapeflag.PromptRows, c.fp4)
		s := listed(c.reqs, c.n, 9000)
		s.Launch = c.launch
		ps := problems(t, o, &ls[0], s)
		if off := launchesOf(ps, mcsa.KernelMQARagged) == 1; off != c.off || off == (launchesOf(ps, mcsa.KernelMQAPaged) == 1) {
			t.Errorf("%s: launches %v, off its pages %t", c.name, kernels(ps), c.off)
		}
	}
}

// GIVEN 4-bit index keys THEN the index makes the launches it makes over fp8 keys, for decodes and for prompts, and only the
// scoring launch differs, by its keys' format.
func TestFourBitKeysChangeOnlyTheScores(t *testing.T) {
	o, ls := asRows(t, 0, shapeflag.PromptRows, false)
	o4, ls4 := asRows(t, 0, shapeflag.PromptRows, true)
	for _, s := range []*op.Shape{listed(8, 1, 9000), listed(1, 500, 9000)} {
		a, b := problems(t, o, &ls[0], s), problems(t, o4, &ls4[0], s)
		if len(a) != len(b) {
			t.Fatalf("%d launches over fp8 keys, %d over 4-bit", len(a), len(b))
		}
		differ := 0
		for i := range a {
			x, y := a[i].Desc, b[i].Desc
			if x == y {
				continue
			}
			differ++
			if y.Shape.Flags &^= mcsa.FlagFP4Keys; x != y || kernels(b)[i] != mcsa.KernelMQAPaged {
				t.Errorf("launch %d: %+v over fp8 keys, %+v over 4-bit", i, a[i], b[i])
			}
		}
		if differ != 1 {
			t.Errorf("%d launches differ, want the scores", differ)
		}
	}
}
