package csa_test

import (
	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan/shapeflag"
	"testing"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/contracts/kernel"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/op"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/op/forward"
)

func impl(lib, variant string) plan.KernelImpl {
	return plan.KernelImpl{Library: lib, Variant: variant, Version: "test", CodeHash: "test", Toolkit: "test", Arch: "sm_100"}
}

var rows = []plan.KernelImpl{impl("vllm-csrc", "mhc.tilelang[jit]"), impl("deep_gemm", "fp8_gemm_nt[jit]"), impl("flashmla", "flash_mla_with_kvcache"),
	impl("vllm-csrc", "triton.elementwise[jit]"), impl("vllm-csrc", "_C_stable_libtorch[other]"), impl("pytorch", "aten"), impl("vllm", "engine-host")}

// sparse is a plan holding the entries of one compressed-attention layer, drafting chain tokens (0: no speculation).
func sparse(t *testing.T, chain, pairs int) (*forward.Lowerer, []plan.LoweredLayer) {
	t.Helper()
	p := &plan.PoolPlan{ForwardRows: rows, Forward: []plan.LoweredLayer{
		{Role: plan.RoleSparseIndexer, KernelImpl: rows[1], Shape: plan.PrimitiveShape{Heads: 64, HeadDim: 128, M: 1024, Window: pairs}},
		{Role: plan.RoleSparseMLA, KernelImpl: rows[2], Shape: plan.PrimitiveShape{Heads: 64, HeadDim: 512, Window: 128, K: 4, M: 1024, N: 584}},
		{Role: plan.RoleSparseMLA, KernelImpl: rows[2], Shape: plan.PrimitiveShape{Heads: 64, HeadDim: 512, Window: 128, N: 584}},
		{Role: plan.RoleCompressor, KernelImpl: rows[3], Shape: plan.PrimitiveShape{HeadDim: 512, N: 2048, K: 584, Window: 4}},
		{Role: plan.RoleSparseMetadata, KernelImpl: rows[3], Shape: plan.PrimitiveShape{Window: 128, M: 2}},
	}}
	if chain > 0 {
		p.Drafts = plan.DraftPolicy{Chain: chain, FirstPassRows: plan.FirstPassScheduled, PassRequests: plan.PassRequestsAll}
	}
	o, err := forward.New(p)
	if err != nil {
		t.Fatal(err)
	}
	return o, p.Forward
}

func listed(reqs, width, computed int) *op.Shape {
	s := &op.Shape{Counts: op.Counts{Tokens: reqs * width, Padded: reqs * width, Requests: reqs}}
	for range reqs {
		s.Prefill = append(s.Prefill, kernel.ReqShape{Scheduled: width, Computed: computed, PromptLen: computed})
	}
	return s
}

func problems(t *testing.T, o *forward.Lowerer, l *plan.LoweredLayer, s *op.Shape) []op.Problem {
	t.Helper()
	ps, err := o.Context(l, s, nil)
	if err != nil {
		t.Fatal(err)
	}
	return ps
}

// GIVEN n requests that each verify a chain of drafts, chain + 1 tokens on a context of c
// WHEN a drafting plan lowers the attention of the step, the verifies listed or stated by width totals
// THEN both statements lower alike; the launches are those of n (chain + 1) one-token decoders on the same contexts; what
// differs is only that the rows of one verify share its keys: a launch reads the unique keys of one decoder a request, and at
// most one more a row.
func TestAVerifyIsAttendedAsADecoderPerToken(t *testing.T) {
	for _, chain := range []int{1, 2, 4} {
		for _, n := range []int{1, 5, 40} {
			w, c := chain+1, 9000
			o, ls := sparse(t, chain, 0)
			verify := listed(n, w, c)
			totals := &op.Shape{Counts: verify.Counts, Verifies: kernel.DecodeTotals{Count: n, Width: w, Context: int64(n * (c + w)), Longest: c + w}}
			decoders := &op.Shape{Counts: verify.Counts}
			for j := range w {
				decoders.Prefill = append(decoders.Prefill, listed(n, 1, c+j).Prefill...)
			}
			last := listed(n, 1, c+w-1)
			for i := range ls {
				once := problems(t, o, &ls[i], last)
				v, tot, d := problems(t, o, &ls[i], verify), problems(t, o, &ls[i], totals), problems(t, o, &ls[i], decoders)
				if len(v) != len(d) || len(v) != len(tot) {
					t.Fatalf("chain %d, %d requests, %s: %d launches listed, %d by totals, %d as decoders", chain, n, ls[i].Role, len(v), len(tot), len(d))
				}
				for k := range v {
					a, b := v[k].Desc.Shape, d[k].Desc.Shape
					if a != tot[k].Desc.Shape {
						t.Errorf("chain %d, %d requests, %s launch %d: listed %+v, by totals %+v", chain, n, ls[i].Role, k, a, tot[k].Desc.Shape)
					}
					if u := once[k].Desc.Shape.Coll.Bytes; a.Coll.Bytes < u-int64(n*w) || a.Coll.Bytes > u+int64(n*w) {
						t.Errorf("chain %d, %d requests, %s launch %d: a verify reads %d unique keys, one decoder a request %d", chain, n, ls[i].Role, k, a.Coll.Bytes, u)
					}
					a.Coll, a.Groups, b.Groups = b.Coll, 0, 0
					if a != b {
						t.Errorf("chain %d, %d requests, %s launch %d: verify %+v, decoders %+v", chain, n, ls[i].Role, k, a, b)
					}
				}
			}
		}
	}
}

// GIVEN a request that schedules a few tokens on a computed context
// WHEN the plan drafts nothing
// THEN more than one token is a prompt's last chunk, attended as a prefill; under drafts it is a decode up to the chain + 1.
func TestTheDecodeWidthIsTheChainPlusOne(t *testing.T) {
	launches := func(chain, scheduled int) int {
		o, ls := sparse(t, chain, 0)
		return len(problems(t, o, &ls[1], listed(1, scheduled, 9000)))
	}
	decode, prefill := launches(0, 1), launches(0, 2)
	if decode == prefill {
		t.Fatal("the two paths launch alike; the test tells nothing")
	}
	for chain := range 5 {
		for n := 1; n <= 7; n++ {
			want := prefill
			if n <= chain+1 {
				want = decode
			}
			if got := launches(chain, n); got != want {
				t.Errorf("chain %d, %d tokens: %d launches, want %d", chain, n, got, want)
			}
		}
	}
}

// GIVEN a layer that attends its window alone and one that also attends compressed keys, on growing contexts
// WHEN lowered for decoders and for a prompt chunk
// THEN the window-only layer's work stops growing at the window, and its prefill gathers one cache fewer.
func TestAWindowOnlyLayerNeverReadsBeyondItsWindow(t *testing.T) {
	o, ls := sparse(t, 0, 0)
	whole, window := &ls[1], &ls[2]
	near, far := problems(t, o, window, listed(3, 1, 200)), problems(t, o, window, listed(3, 1, 100000))
	for k := range near {
		if near[k].Desc.Shape != far[k].Desc.Shape {
			t.Errorf("launch %d grows with the context: %+v, %+v", k, near[k].Desc.Shape, far[k].Desc.Shape)
		}
	}
	if a, b := problems(t, o, window, listed(1, 512, 4096)), problems(t, o, whole, listed(1, 512, 4096)); len(a) != len(b)-1 {
		t.Errorf("the window-only prefill launches %d times, the compressed one %d", len(a), len(b))
	}
}

// GIVEN the drafter's head entry (HeadSampled) and its final post-mix (HeadFinalPost)
// WHEN the step's tokens grow at fixed requests, then its requests at fixed tokens
// THEN the head follows the requests alone and the post-mix the tokens alone.
func TestTheDraftersHeadRunsOverTheSampledRows(t *testing.T) {
	head := plan.LoweredLayer{Role: plan.RoleHyperHead, KernelImpl: rows[0], Shape: plan.PrimitiveShape{N: 7168, K: 4, M: shapeflag.HeadSampled}}
	post := head
	post.Shape.M = shapeflag.HeadFinalPost
	p := &plan.PoolPlan{ForwardRows: rows, Forward: []plan.LoweredLayer{head, post}}
	o, err := forward.New(p)
	if err != nil {
		t.Fatal(err)
	}
	m := func(i, tokens, reqs int) int64 {
		ps, err := o.Counts(&p.Forward[i], &op.Counts{Tokens: tokens, Padded: tokens, Requests: reqs}, nil)
		if err != nil {
			t.Fatal(err)
		}
		return ps[0].Desc.Shape.M
	}
	if a, b, c := m(0, 100, 4), m(0, 900, 4), m(0, 900, 8); a != b || c != 2*a {
		t.Errorf("head rows %d, %d with more tokens, %d with twice the requests", a, b, c)
	}
	if a, b, c := m(1, 100, 4), m(1, 200, 4), m(1, 100, 8); b != 2*a || c != a {
		t.Errorf("post-mix rows %d, %d with twice the tokens, %d with twice the requests", a, b, c)
	}
}
