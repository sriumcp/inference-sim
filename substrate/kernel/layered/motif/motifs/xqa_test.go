package motifs

import (
	"testing"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/facts"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif"
)

// xqaWork is XQA on b requests of keys keys at MiniMax-M2's TP4 heads (12 query, 2 KV, d 128).
func xqaWork(t *testing.T, b, keys, split int64) motif.Work {
	t.Helper()
	s := motif.Shape{Batch: b, M: 1, K: keys, N: 128, Groups: 12<<16 | 2, In: plan.DtypeFP8}
	w, err := XQA(facts.Instance{Kernel: KernelXQA, Tile: [3]uint16{64}, Split: uint16(split)}, s, motif.Load{}, facts.KernelFacts{}, &motif.Env{SMs: 132}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(w) != 1 {
		t.Fatalf("%d launches, want one (the merge runs in the same launch)", len(w))
	}
	return w[0]
}

// GIVEN mha_sm90 on an fp8 cache over b requests
// WHEN the sub-sequences per request vary
// THEN (conservation) the tensor work summed over the CTAs is the same for every split: each 64-token
// tile is one CTA's, whatever the split; one CTA per (request, KV head, sub-sequence) runs; a split asks
// for at most the request's tiles (a larger one prices as the tiles), and below two tiles the kernel runs
// one sub-sequence (multiBlockMinNbTiles); only a multi-block launch writes and re-reads fp32 partials
// and waits on the semaphore (3 dependent trips, else 1).
func TestXQASplitsConserveTheTiles(t *testing.T) {
	for _, keys := range []int64{100, 1383, 8701} {
		tiles := (keys + 63) / 64
		one := xqaWork(t, 2, keys, 1)
		for _, sp := range []int64{1, 2, 5, 25, tiles, tiles + 7} {
			w := xqaWork(t, 2, keys, sp)
			eff := min(sp, tiles)
			if w.TCFP8*w.Units != one.TCFP8*one.Units || w.Units != float64(2*2*eff) {
				t.Errorf("keys %d split %d: TC·units %g (one: %g), units %g, want %d", keys, sp, w.TCFP8*w.Units, one.TCFP8*one.Units, w.Units, 4*eff)
			}
			if multi := eff > 1; multi != (w.Dep == 3) || multi != (w.HBM > one.HBM) {
				t.Errorf("keys %d split %d: dep %g, HBM %g vs one %g", keys, sp, w.Dep, w.HBM, one.HBM)
			}
		}
	}
	short := xqaWork(t, 2, 60, 25) // one tile
	if short.Units != 4 || short.Dep != 1 {
		t.Errorf("one tile: units %g dep %g, want 4 and 1", short.Units, short.Dep)
	}
}

// GIVEN XQA without a split
// WHEN the keys or the requests grow
// THEN the KV bytes grow by exactly one byte per K and V element (an fp8 cache) and nothing falls.
func TestXQAReadsOneBytePerCachedElement(t *testing.T) {
	a, b := xqaWork(t, 4, 1000, 1), xqaWork(t, 4, 2000, 1)
	if d := b.HBM - a.HBM; d != float64(4*2*1000*2*128) {
		t.Errorf("1000 more keys add %g bytes, want %d", d, 4*2*1000*2*128)
	}
	c := xqaWork(t, 8, 1000, 1)
	if c.HBM != 2*a.HBM || c.Units != 2*a.Units || c.TCFP8 != a.TCFP8 {
		t.Errorf("twice the requests: HBM %g (was %g), units %g (was %g)", c.HBM, a.HBM, c.Units, a.Units)
	}
}

// GIVEN an attention problem XQA does not run
// WHEN it is a prefill row block or a bf16 cache
// THEN the motif refuses it (mha_sm90 is the fp8, single-query decode kernel).
func TestXQARefusesWhatMhaSm90DoesNotRun(t *testing.T) {
	inst := facts.Instance{Kernel: KernelXQA, Split: 1}
	for _, s := range []motif.Shape{
		{Batch: 1, M: 4, K: 100, N: 128, Groups: 12<<16 | 2, In: plan.DtypeFP8},
		{Batch: 1, M: 1, K: 100, N: 128, Groups: 12<<16 | 2, In: plan.DtypeBF16},
	} {
		if _, err := XQA(inst, s, motif.Load{}, facts.KernelFacts{}, &motif.Env{SMs: 132}, nil); err == nil {
			t.Errorf("%+v: priced, want a refusal", s)
		}
	}
}
