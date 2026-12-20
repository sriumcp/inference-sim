package mla

import (
	"testing"

	"github.com/inference-sim/inference-sim/substrate/kernel/layered/dispatch"
	mm "github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/mla"
)

const h200SMs = 132

// absorbed asks the attention rule for one absorbed decode problem: b requests of one query token
// over lk cached tokens, 8 query heads on one latent head.
func absorbed(t *testing.T, b, lk int64, capped bool) int64 {
	t.Helper()
	var q dispatch.Query
	q.Desc.Kind = dispatch.ProblemAttention
	q.Ctx.SMs = h200SMs
	s := &q.Desc.Shape
	s.Batch, s.M, s.K, s.Groups = b, 1, lk, 8<<16|1
	s.Flags = mm.FlagMLA | mm.FlagAbsorbed
	if capped {
		s.Flags |= mm.FlagSplitCap
	}
	c, err := attention(&q, nil)
	if err != nil {
		t.Fatal(err)
	}
	if c.Instance().Kernel != mm.KernelAbsorbed {
		t.Fatalf("absorbed decode chose kernel %d", c.Instance().Kernel)
	}
	return int64(c.Instance().Split)
}

// GIVEN an absorbed decode of one request over a long context
// WHEN the decode tokens are within the capture ceiling (split bound 32) and when they are not (bound 1)
// THEN the capped step splits the KV (an SM-starved problem), the uncapped step never does, and no
// split exceeds its bound (flashattn_mla.py:140-266@3b3ffc97).
func TestAbsorbedDecodeSplitsOnlyUnderTheCaptureCeiling(t *testing.T) {
	if s := absorbed(t, 1, 32768, true); s <= 1 || s > capSplits {
		t.Fatalf("capped long decode: %d splits, want 2..%d", s, capSplits)
	}
	for _, lk := range []int64{64, 4096, 32768, 262144} {
		if s := absorbed(t, 1, lk, false); s != 1 {
			t.Fatalf("uncapped decode over %d tokens: %d splits, want 1", lk, s)
		}
	}
}

// GIVEN the split heuristics
// THEN splits never grow as the batch grows (more CTAs fill the SMs), a problem that already fills
// 80% of the SMs runs one split, and every answer is within [1, bound].
func TestSplitLaws(t *testing.T) {
	for _, nb := range []int64{8, 64, 512, 4096} {
		prev := int64(1 << 30)
		for b := int64(1); b <= 2048; b *= 2 {
			s := Splits(b, 1, 1, nb, capSplits, h200SMs)
			if s < 1 || s > capSplits {
				t.Fatalf("nb %d b %d: %d splits out of [1,%d]", nb, b, s, capSplits)
			}
			if s > prev {
				t.Fatalf("nb %d: splits grew from %d to %d as the batch doubled to %d", nb, prev, s, b)
			}
			prev = s
		}
		if s := Splits(1, 1, 106, nb, capSplits, h200SMs); s != 1 {
			t.Fatalf("106 m-tiles on 132 SMs: %d splits, want 1", s)
		}
	}
}
