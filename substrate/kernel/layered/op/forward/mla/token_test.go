package mla_test

import (
	"testing"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan/shapeflag"
	"github.com/inference-sim/inference-sim/substrate/contracts/kernel"
	"github.com/inference-sim/inference-sim/substrate/contracts/units"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/dispatch"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/facts"
	mcoll "github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/coll"
	mcsa "github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/csa"
	mm "github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/mla"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/op"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/op/forward"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/op/forward/csa"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/op/forward/mla"
)

const (
	topk, ranks     = 2048, 8
	latent, rotary  = 512, 64
	allHeads, chain = 64, 3
)

// glm is GLM-5's attention over 8 ranks (64 heads, latent 512, rotary 64, top-k 2048), drafting 3 tokens: its index, its
// attention over an fp8 cache (FlashMLA) and over a bf16 one (FlashAttention 3).
type glm struct {
	o                 *forward.Lowerer
	index, flash, fa3 *plan.LoweredLayer
}

func newGLM(t *testing.T) glm {
	t.Helper()
	impl := func(r [2]string) plan.KernelImpl {
		return plan.KernelImpl{Library: r[0], Variant: r[1], Version: "test", CodeHash: "test", Toolkit: "test", Arch: "sm_90a"}
	}
	var rows []plan.KernelImpl
	for _, r := range [][2]string{{csa.DeepGEMM.Library, csa.DeepGEMM.Variant}, {csa.Stable.Library, csa.Stable.Variant}, {csa.Triton.Library, csa.Triton.Variant},
		mla.FlashMLA, mla.VLLMFA3, mla.Cublas, mla.Aten} {
		rows = append(rows, impl(r))
	}
	attention := plan.PrimitiveShape{Heads: allHeads / ranks, KVHeads: 1, HeadDim: latent, N: 192, K: rotary, M: 256, Window: topk, Dtype: plan.DtypeFP8,
		Format: units.QuantFormat{PayloadBits: 8}, Experts: ranks}
	p := &plan.PoolPlan{ForwardRows: rows, Drafts: plan.DraftPolicy{Chain: chain, FirstPassRows: plan.FirstPassScheduled, PassRequests: plan.PassRequestsAll},
		Forward: []plan.LoweredLayer{
			{Role: plan.RoleTokenIndex, KernelImpl: impl([2]string{csa.DeepGEMM.Library, csa.DeepGEMM.Variant}), Shape: plan.PrimitiveShape{Heads: 32, HeadDim: 128, M: topk, N: ranks}},
			{Role: plan.RoleTokenAttention, KernelImpl: impl(mla.FlashMLA), Shape: attention},
			{Role: plan.RoleTokenAttention, KernelImpl: impl(mla.VLLMFA3), Shape: attention},
		}}
	p.Forward[2].Shape.Dtype = plan.DtypeBF16
	o, err := forward.New(p)
	if err != nil {
		t.Fatal(err)
	}
	return glm{o, &p.Forward[0], &p.Forward[1], &p.Forward[2]}
}

// step is a step in pieces of prompts, and of verifies of the chain and one token on 9000 computed ones.
func step(verifies int, prompts ...kernel.ReqShape) *op.Shape {
	s := &op.Shape{}
	s.Prefill = append(s.Prefill, prompts...)
	for range verifies {
		s.Prefill = append(s.Prefill, kernel.ReqShape{Scheduled: chain + 1, Computed: 9000, PromptLen: 9000})
	}
	for _, r := range s.Prefill {
		s.Tokens += r.Scheduled
	}
	s.Padded, s.Requests, s.Launch = s.Tokens, len(s.Prefill), plan.LaunchPiecewise
	return s
}

func prompt(n, computed int) kernel.ReqShape {
	return kernel.ReqShape{Scheduled: n, Computed: computed, PromptLen: n + computed}
}

func lowered(t *testing.T, o *forward.Lowerer, l *plan.LoweredLayer, s *op.Shape) []op.Problem {
	t.Helper()
	ps, err := o.Context(l, s, nil)
	if err != nil {
		t.Fatal(err)
	}
	return ps
}

func of(ps []op.Problem, k facts.KernelID) (out []op.Problem) {
	for i := range ps {
		if got, ok := mcsa.KernelOf(ps[i].Desc.Shape.Flags); ok && got == k && ps[i].Desc.Kind != dispatch.ProblemCollective {
			out = append(out, ps[i])
		}
	}
	return out
}

func pushes(ps []op.Problem) (out []op.Problem) {
	for i := range ps {
		if ps[i].Desc.Kind == dispatch.ProblemCollective && ps[i].Desc.Shape.Flags&mcoll.FlagTokenPush != 0 {
			out = append(out, ps[i])
		}
	}
	return out
}

// GIVEN GLM-5's attention over 8 ranks on an fp8 cache
// WHEN a step's prompts are split over the ranks by tokens or, being short, stay split by heads
// THEN a split prompt runs an eighth of its rows with all 64 heads, so the ranks attend each row with each head once, and
// two exchanges move the 8 local heads' queries (576 bf16 elements each) and outputs (512); an unsplit one runs every row,
// padded to the 64 heads the kernel is built for, and exchanges nothing. Verifies beside a split prompt keep a call of their
// own over their rows.
func TestSplitPromptsAttendEachRowAndHeadOnce(t *testing.T) {
	g := newGLM(t)
	const local = allHeads / ranks
	for _, x := range []struct {
		tokens, computed, verifies int
		split                      bool
	}{{8192, 0, 0, true}, {1024, 5000, 0, true}, {4001, 0, 6, true}, {1023, 5000, 0, false}, {600, 5000, 6, false}} {
		ps := lowered(t, g.o, g.flash, step(x.verifies, prompt(x.tokens, x.computed)))
		calls, ex, decodes := of(ps, mcsa.KernelFMLADecode), pushes(ps), int64(x.verifies*(chain+1))
		for _, c := range calls {
			if s := c.Desc.Shape; s.Groups != allHeads || s.N != topk || s.Batch != 656 || s.K != latent+rotary {
				t.Errorf("%+v: the kernel runs %d heads over %d slots of %d-byte records", x, s.Groups, s.N, s.Batch)
			}
		}
		if !x.split {
			if len(calls) != 1 || calls[0].Desc.Shape.M != int64(x.tokens)+decodes || len(ex) != 0 {
				t.Errorf("%+v: %d calls, %d exchanges", x, len(calls), len(ex))
			}
			continue
		}
		own := int64((x.tokens + ranks - 1) / ranks)
		want := 1
		if x.verifies > 0 {
			want = 2
		}
		if len(calls) != want || calls[want-1].Desc.Shape.M != own || want == 2 && calls[0].Desc.Shape.M != decodes {
			t.Fatalf("%+v: calls %+v, want the rank's %d rows last", x, calls, own)
		}
		if len(ex) != 2 || ex[0].Desc.Shape.Coll.Bytes != own*ranks*local*(latent+rotary)*2 || ex[1].Desc.Shape.Coll.Bytes != own*ranks*local*latent*2 {
			t.Errorf("%+v: exchanges %+v", x, ex)
		}
	}
}

// GIVEN the same step over an fp8 and a bf16 cache
// WHEN it is lowered
// THEN FlashMLA's kernel or FlashAttention's absorbed one runs the same rows; FlashAttention is padded to no head count and
// reads the rows that count alone, so short contexts shorten its rows and not FlashMLA's; and neither reads more distinct
// cached rows than the requests have.
func TestTheCacheTypeChoosesTheSparseKernel(t *testing.T) {
	g := newGLM(t)
	for _, computed := range []int{0, 4000, 60000} {
		s := step(0, prompt(350, computed), prompt(350, 2400))
		a, b := of(lowered(t, g.o, g.flash, s), mcsa.KernelFMLADecode), []op.Problem(nil)
		for _, p := range lowered(t, g.o, g.fa3, s) {
			if p.Desc.Kind == dispatch.ProblemAttention && p.Desc.Shape.Flags&mm.FlagAbsorbed != 0 {
				b = append(b, p)
			}
		}
		if len(a) != 1 || len(b) != 1 {
			t.Fatalf("%d computed: %d FlashMLA and %d FlashAttention calls", computed, len(a), len(b))
		}
		x, y := a[0].Desc.Shape, b[0].Desc.Shape
		if x.M != 700 || y.Batch != 700 || y.M != 1 || y.Groups>>16 != allHeads/ranks {
			t.Errorf("%d computed: FlashMLA %+v, FlashAttention %+v", computed, x, y)
		}
		if x.N != topk || y.K > topk || (computed == 0) != (y.K < topk) {
			t.Errorf("%d computed: FlashMLA reads %d slots a row, FlashAttention %d", computed, x.N, y.K)
		}
		if most := int64(computed + 350 + 2750); x.Coll.Bytes != y.Wide[0] || x.Coll.Bytes > most {
			t.Errorf("%d computed: %d and %d distinct rows of %d cached", computed, x.Coll.Bytes, y.Wide[0], most)
		}
	}
}

// GIVEN a step whose prompts all fit in the top-k
// WHEN it is lowered, alone and beside verifies
// THEN the prompts run no sparse kernel, whatever their count of tokens: one dense attention; the sparse kernel runs the
// verifies' rows alone.
func TestPromptsWithinTheTopKAttendWhole(t *testing.T) {
	g := newGLM(t)
	for _, verifies := range []int{0, 5} {
		ps := lowered(t, g.o, g.flash, step(verifies, prompt(2048, 0), prompt(1500, 0)))
		dense := 0
		for _, p := range ps {
			if p.Desc.Kind == dispatch.ProblemAttention && p.Desc.Shape.Groups == allHeads/ranks<<16|allHeads/ranks {
				dense++
			}
		}
		calls := of(ps, mcsa.KernelFMLADecode)
		if dense != 1 || len(pushes(ps)) != 0 || len(calls) != min(verifies, 1) {
			t.Fatalf("%d verifies: %d dense calls, %d sparse, %d exchanges", verifies, dense, len(calls), len(pushes(ps)))
		}
		if verifies > 0 && calls[0].Desc.Shape.M != int64(verifies*(chain+1)) {
			t.Errorf("the sparse kernel runs %d rows of %d verifies", calls[0].Desc.Shape.M, verifies)
		}
	}
}

// GIVEN n verifies of 4 rows, listed or stated by totals
// WHEN the index and the attention are lowered
// THEN both statements lower alike; up to 64 rows one launch picks the top-k, over clusters of 8 blocks up to 8 rows, 4 up
// to 33 and 2 above; past 64 the one a row runs; and every row is scored once over its whole context.
func TestVerifiesPickTheirRowsInClustersUpToSixtyFour(t *testing.T) {
	g := newGLM(t)
	for n, blocks := range map[int]int64{1: 8, 2: 8, 3: 4, 8: 4, 9: 2, 16: 2, 17: 0} {
		list := step(n)
		totals := &op.Shape{Counts: list.Counts, Verifies: kernel.DecodeTotals{Count: n, Width: chain + 1, Context: int64(n * 9004), Longest: 9004}}
		for _, l := range []*plan.LoweredLayer{g.index, g.flash, g.fa3} {
			a, b := lowered(t, g.o, l, list), lowered(t, g.o, l, totals)
			if len(a) == 0 || len(a) != len(b) {
				t.Fatalf("%d verifies: %d launches listed, %d by totals", n, len(a), len(b))
			}
			for i := range a {
				if a[i].Desc != b[i].Desc {
					t.Errorf("%d verifies, launch %d: %+v listed, %+v by totals", n, i, a[i].Desc.Shape, b[i].Desc.Shape)
				}
			}
		}
		ps := lowered(t, g.o, g.index, list)
		score, coop, each := of(ps, mcsa.KernelMQAPaged), of(ps, mcsa.KernelTopKCoop), of(ps, mcsa.KernelTopKPerRow)
		if len(score) != 1 || score[0].Desc.Shape.M != int64(4*n) || score[0].Desc.Shape.Batch < 9001 || score[0].Desc.Shape.Batch > 9004 {
			t.Errorf("%d verifies: scores %+v", n, score)
		}
		if blocks == 0 && (len(coop) != 0 || len(each) != 1) || blocks > 0 && (len(coop) != 1 || len(each) != 0 || coop[0].Desc.Shape.Batch != blocks) {
			t.Errorf("%d verifies: %d clustered launches, %d of one a row", n, len(coop), len(each))
		}
	}
}

// GIVEN the index entry of the target, which skips prompts that attend whole, and of a drafter that shares its choice
// WHEN steps and passes are lowered
// THEN prompts within the top-k alone launch nothing and beside verifies all is scored; a longer prompt split over the ranks
// scores an eighth of its rows, in as many launches as keep the scores within 512 MiB; and a pass after the first launches
// nothing.
func TestTheIndexScoresOnlyWhatIsRead(t *testing.T) {
	g := newGLM(t)
	g.index.Shape.K = shapeflag.TokenSkipsWhole
	if ps := lowered(t, g.o, g.index, step(0, prompt(2048, 0), prompt(9, 0))); len(ps) != 0 {
		t.Errorf("short prompts: %d launches", len(ps))
	}
	if ps := lowered(t, g.o, g.index, step(2, prompt(2048, 0))); len(of(ps, mcsa.KernelMQARagged)) != 1 || len(of(ps, mcsa.KernelMQAPaged)) != 1 {
		t.Errorf("short prompts beside verifies are not both scored")
	}
	for _, computed := range []int{0, 100_000, 180_000} {
		scores, rows := of(lowered(t, g.o, g.index, step(0, prompt(8192, computed))), mcsa.KernelMQARagged), int64(0)
		for _, s := range scores {
			rows += s.Desc.Shape.M
			if b := s.Desc.Shape.M * int64(computed+8192) * 4; b > 513<<20 {
				t.Errorf("%d computed: one launch scores %d bytes", computed, b)
			}
		}
		if rows != 1024 || (computed > 150_000) != (len(scores) > 1) {
			t.Errorf("%d computed: %d rows in %d launches", computed, rows, len(scores))
		}
	}
	g.index.Shape.K = shapeflag.TokenFirstPass
	s := step(4)
	for pass := 1; pass <= 3; pass++ {
		s.Pass, s.DraftRequests = pass, 4
		if n := len(lowered(t, g.o, g.index, s)); (n > 0) != (pass == 1) {
			t.Errorf("pass %d: %d launches", pass, n)
		}
	}
}
