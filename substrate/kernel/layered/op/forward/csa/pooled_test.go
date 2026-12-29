package csa_test

import (
	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan/shapeflag"
	"math/rand"
	"reflect"
	"testing"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/contracts/kernel"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/dispatch"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/op"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/op/forward"
)

const (
	poolTokens, poolsChosen = 4, 512
	selected                = poolsChosen*poolTokens + poolTokens - 1
)

// pooled is a plan holding the index and the attention of one layer that attends the tokens a pooled index selects.
func pooled(t *testing.T, variant, reuse int, keys, cache plan.Dtype) (o *forward.Lowerer, index, attention *plan.LoweredLayer) {
	t.Helper()
	p := &plan.PoolPlan{
		ForwardRows: append([]plan.KernelImpl{impl("vllm-csrc", "triton.attention[jit]"), impl("cublas", "cublasLtMatmul[precompiled]"), impl("vllm-csrc", "qsa.tilelang[jit]")}, rows...),
		Forward: []plan.LoweredLayer{
			{Role: plan.RolePooledIndex, KernelImpl: impl("vllm-csrc", "qsa.tilelang[jit]"),
				Shape: plan.PrimitiveShape{Heads: 4, HeadDim: 128, N: 8, KVHeads: poolTokens, M: poolsChosen, K: 2560, Window: reuse, Dtype: keys}},
			{Role: plan.RoleSelectedAttention, KernelImpl: impl("flashmla", "flash_mla_with_kvcache"),
				Shape: plan.PrimitiveShape{Heads: 32, KVHeads: 4, HeadDim: 128, M: selected, Window: variant, Dtype: cache}},
		}}
	o, err := forward.New(p)
	if err != nil {
		t.Fatal(err)
	}
	return o, &p.Forward[0], &p.Forward[1]
}

// decoders is n requests that each decode one token on ctx of context.
func decoders(n, ctx int) *op.Shape {
	return &op.Shape{Counts: op.Counts{Tokens: n, Padded: n, Requests: n},
		Decodes: kernel.DecodeTotals{Count: n, Width: 1, Context: int64(n * (ctx + 1)), Longest: ctx + 1}}
}

// scored is the bytes the launch that scores an index moves.
func scored(t *testing.T, ps []op.Problem) int64 {
	t.Helper()
	for _, p := range ps {
		if p.Desc.Kind == dispatch.ProblemAttention {
			return p.Desc.Shape.Batch // of a tile loop
		}
	}
	t.Fatal("nothing scores the index")
	return 0
}

// GIVEN attention over the tokens a pooled index selects
// WHEN decoders sit on contexts up to and past what the index may choose
// THEN the attention's launches stop changing once a context holds more, while the index scores every pool, and scores none
// where all of them fit; and an 8-bit index moves fewer bytes to score them.
func TestSelectedAttentionReadsItsSelectionAndTheIndexEveryPool(t *testing.T) {
	o, index, attention := pooled(t, shapeflag.SelectFused, 0, plan.DtypeBF16, plan.DtypeBF16)
	short, full, long := decoders(8, 300), decoders(8, 16000), decoders(8, 128000)
	if a, b := problems(t, o, attention, full), problems(t, o, attention, long); !reflect.DeepEqual(a, b) {
		t.Errorf("the attention on 16,000 tokens %+v, on 128,000 %+v", a, b)
	}
	if a, b := problems(t, o, attention, short), problems(t, o, attention, full); reflect.DeepEqual(a, b) {
		t.Error("the attention on 300 tokens is that on 16,000")
	}
	if a, b, c := problems(t, o, index, short), problems(t, o, index, full), problems(t, o, index, long); len(a) >= len(b) || len(b) != len(c) || scored(t, b) >= scored(t, c) {
		t.Errorf("the index on 300 tokens runs %d launches, on 16,000 %d, on 128,000 %d, moving %d and %d bytes", len(a), len(b), len(c), scored(t, b), scored(t, c))
	}
	o8, index8, _ := pooled(t, shapeflag.SelectFused, 0, plan.DtypeFP8, plan.DtypeBF16)
	if a, b := scored(t, problems(t, o8, index8, long)), scored(t, problems(t, o, index, long)); a > b*6/10 {
		t.Errorf("an 8-bit index of 128,000 tokens moves %d bytes, a bf16 one %d", a, b)
	}
}

// GIVEN a drafter that keeps its first pass's selection WHEN its passes are lowered
// THEN the first runs the index and the later ones none of it, though they still attend; one that selects anew runs it in each.
func TestALaterDraftPassKeepsTheFirstSelection(t *testing.T) {
	for reuse, later := range map[int]bool{shapeflag.ReusedSelection: false, 0: true} {
		o, index, attention := pooled(t, shapeflag.SelectApart, reuse, plan.DtypeBF16, plan.DtypeBF16)
		for _, pass := range []int{1, 2, 3} {
			s := decoders(4, 9000)
			s.Pass = pass
			if got := len(problems(t, o, index, s)) > 0; got != (later || pass == 1) {
				t.Errorf("reuse %d, pass %d: the index runs: %t", reuse, pass, got)
			}
			if len(problems(t, o, attention, s)) == 0 {
				t.Errorf("reuse %d, pass %d attends nothing", reuse, pass)
			}
		}
	}
}

// GIVEN the three ways the selected tokens reach a paged kernel WHEN decoders are lowered
// THEN gathering them apart from the store takes more launches than one kernel for both, and rows of varying length one more;
// and a prefill, which gathers nothing, takes the same in all.
func TestGatheringApartTakesMoreLaunches(t *testing.T) {
	launches := func(variant int, s *op.Shape) int {
		o, _, attention := pooled(t, variant, 0, plan.DtypeBF16, plan.DtypeFP8)
		return len(problems(t, o, attention, s))
	}
	d, p := decoders(8, 9000), listed(1, 5000, 0)
	if a, b, c := launches(shapeflag.SelectFused, d), launches(shapeflag.SelectApart, d), launches(shapeflag.SelectVarlen, d); a >= b || b >= c {
		t.Errorf("decoders take %d launches fused, %d apart, %d at varying lengths", a, b, c)
	}
	if a, b, c := launches(shapeflag.SelectFused, p), launches(shapeflag.SelectApart, p), launches(shapeflag.SelectVarlen, p); a != b || b != c {
		t.Errorf("a prefill takes %d, %d and %d launches", a, b, c)
	}
}

// GIVEN random steps of prefills, verifies and decoders
// WHEN two of them have the same key (the shared step tables then price one for both)
// THEN they lower to the same launches; and a verify stated by totals has the key and the launches of the same one listed.
func TestStepsOfOneKeyLowerAlike(t *testing.T) {
	o, index, attention := pooled(t, shapeflag.SelectFused, shapeflag.ReusedSelection, plan.DtypeBF16, plan.DtypeFP8)
	oneKey(t, o, index, attention)
}

// oneKey holds the entries of o to TestStepsOfOneKeyLowerAlike.
func oneKey(t *testing.T, o *forward.Lowerer, entries ...*plan.LoweredLayer) {
	t.Helper()
	r := rand.New(rand.NewSource(8))
	type seen struct {
		s  *op.Shape
		ps []op.Problem
	}
	shared := 0
	for _, l := range entries {
		by := map[op.ContextKey]seen{}
		for range 4000 {
			// few distinct lengths, in either order, so that keys meet
			s := &op.Shape{}
			for range r.Intn(3) {
				n, c := []int{3, 40, 5000}[r.Intn(3)], []int{0, 7000}[r.Intn(2)]
				s.Prefill = append(s.Prefill, kernel.ReqShape{Scheduled: n, Computed: c, PromptLen: c + n})
				s.Tokens += n
			}
			if n := r.Intn(4); n > 0 {
				c := []int{100, 9000}[r.Intn(2)]
				s.Decodes = kernel.DecodeTotals{Count: n, Width: 1, Context: int64(n * (c + 1)), Longest: c + 1}
				s.Tokens += n
			}
			verifies := r.Intn(3)
			if verifies > 0 {
				s.Verifies = kernel.DecodeTotals{Count: verifies, Width: 2, Context: int64(verifies * 9001), Longest: 9001}
				s.Tokens += 2 * verifies
			}
			if s.Tokens == 0 {
				continue
			}
			s.Padded, s.Requests = s.Tokens, len(s.Prefill)+s.Decodes.Count+verifies
			key, ok := o.ContextKey(l, s)
			if !ok {
				t.Fatalf("%s states no key", l.Role)
			}
			ps := problems(t, o, l, s)
			if was, ok := by[key]; !ok {
				by[key] = seen{s, ps}
			} else if shared++; !reflect.DeepEqual(was.ps, ps) {
				t.Fatalf("%s: one key %v for %+v, %+v and %+v, %+v", l.Role, key, was.s, was.ps, s, ps)
			}
		}
		for _, n := range []int{1, 6} {
			a := listed(n, 4, 9000)
			b := &op.Shape{Counts: a.Counts, Verifies: kernel.DecodeTotals{Count: n, Width: 4, Context: int64(n * 9004), Longest: 9004}}
			ka, _ := o.ContextKey(l, a)
			kb, _ := o.ContextKey(l, b)
			if ka != kb || !reflect.DeepEqual(problems(t, o, l, a), problems(t, o, l, b)) {
				t.Errorf("%s: %d verifies of 4 tokens: key %v listed, %v by totals", l.Role, n, ka, kb)
			}
		}
	}
	if shared < 1000 {
		t.Errorf("%d steps shared a key", shared)
	}
}
