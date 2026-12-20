package latencykernel

import (
	"math/rand"
	"testing"

	"github.com/inference-sim/inference-sim/substrate/contracts/kernel"
	"github.com/inference-sim/inference-sim/substrate/contracts/spec/model"
	"github.com/inference-sim/inference-sim/substrate/kernel/internal/price"
)

// GIVEN decodes stated by totals at one width (a parallel-block drafter's block of queries)
// WHEN atWidth restates them at another (its head's sampled rows, or one row)
// THEN the count, context and longest context are those the same requests state at that width
// directly (AddRows), and the bounded terms are zero and aligned with the original's.
func TestAtWidthStatesTheSameRequestsAtTheWidth(t *testing.T) {
	bounds := []kernel.DecodeBound{{Entry: 1, Cap: 128}, {Entry: 64, Cap: 4096}}
	rng := rand.New(rand.NewSource(3))
	for range 200 {
		from, to := 1+rng.Intn(8), 1+rng.Intn(8)
		var at, want kernel.DecodeTotals
		for range 1 + rng.Intn(40) {
			c := rng.Intn(100_000)
			at.AddRows(c, from, bounds)
			want.AddRows(c, to, bounds)
		}
		got := atWidth(&at, to)
		if got.Count != want.Count || got.Context != want.Context || got.Longest != want.Longest || got.RowWidth() != to {
			t.Fatalf("%d->%d: got count %d context %d longest %d width %d, want %d %d %d %d", from, to,
				got.Count, got.Context, got.Longest, got.RowWidth(), want.Count, want.Context, want.Longest, to)
		}
		if len(got.Bounded) != len(at.Bounded) {
			t.Fatalf("bounded terms %d, want %d aligned", len(got.Bounded), len(at.Bounded))
		}
		for i, v := range got.Bounded {
			if v != 0 || to > 1 && got.Rows[i] != 0 {
				t.Fatalf("%d->%d: bounded term %d carried over", from, to, i)
			}
		}
	}
}

// GIVEN a parallel-block drafter's heads
// WHEN one counted head reads attention (any cache, window, top-k or chunk)
// THEN headsUnbounded says no, so its pass is not priced from totals; heads with no attention, or
// an attention layer counted zero times, say yes.
func TestHeadsUnboundedSeesAnyAttentionInACountedHead(t *testing.T) {
	attn := []func(*price.PlannedLayer){
		func(l *price.PlannedLayer) { l.AttnCaches = []price.PlannedCache{{}} },
		func(l *price.PlannedLayer) { l.Attentions = []price.PlannedAttention{{}} },
		func(l *price.PlannedLayer) { l.AttnWindow = 128 },
		func(l *price.PlannedLayer) { l.AttnIndexTopK = 2048 },
		func(l *price.PlannedLayer) { l.AttnChunk = 8192 },
	}
	if !headsUnbounded(&price.DraftPlan{Head: price.PlannedLayer{Count: 1}, SequentialHead: price.PlannedLayer{Count: 1}}) {
		t.Fatal("heads with no attention are bounded")
	}
	for i, set := range attn {
		for _, seq := range []bool{false, true} {
			d := &price.DraftPlan{Head: price.PlannedLayer{Count: 1}, SequentialHead: price.PlannedLayer{Count: 1}}
			l := &d.Head
			if seq {
				l = &d.SequentialHead
			}
			set(l)
			if headsUnbounded(d) {
				t.Errorf("attention %d in head (sequential %v) not seen", i, seq)
			}
			l.Count = 0
			if !headsUnbounded(d) {
				t.Errorf("attention %d in an uncounted head (sequential %v) refused", i, seq)
			}
		}
	}
}

// GIVEN a speculating kernel whose parallel-block drafter's head reads attention
// WHEN it declares whether it prices decodes by totals
// THEN it declines; the same drafter with an attention-free head is accepted.
func TestDecodeBoundsDeclineAParallelBlockHeadThatAttends(t *testing.T) {
	for _, attends := range []bool{false, true} {
		k := &Kernel{speculating: true, plan: &price.Plan{}}
		k.plan.Draft = &price.DraftPlan{Drafting: model.DraftingParallelBlock, Head: price.PlannedLayer{Count: 1}}
		if attends {
			k.plan.Draft.Head.AttnWindow = 128
		}
		k.initDecodeBounds()
		if _, ok := k.DraftDecodeBounds(); ok == attends {
			t.Errorf("head attends %v: DraftDecodeBounds ok %v", attends, ok)
		}
	}
}
