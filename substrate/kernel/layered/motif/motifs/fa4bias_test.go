// Original to blis. EXPERIMENTAL: FlashAttention 4 with a relative bias at compute capability 10.

package motifs_test

import (
	"testing"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/facts"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/motifs"
)

func biased(t *testing.T, batch, queries, keys, bias, window int64, split uint16) []motif.Work {
	t.Helper()
	s := motif.Shape{Batch: batch, M: queries, K: keys, N: 128, Groups: 8<<16 | 1, In: plan.DtypeBF16, Spread: bias, Flags: motifs.FlagGraph}
	if window > 0 {
		s.Flags |= motifs.FlagWindowed | uint32(window)<<motifs.WindowShift
	}
	ws, err := motifs.FA4Bias(facts.Instance{Split: split}, s, motif.Load{}, facts.KernelFacts{}, &motif.Env{SMs: 148}, nil)
	if err != nil {
		t.Fatal(err)
	}
	return ws
}

// GIVEN one query token over a growing cache, and a prompt of growing length
// WHEN the attention reads a bias
// THEN a wider bias costs more clocks only while the keys reach past the narrower one, a longer cache always more, and a
// window holds both; and the launch starts behind the shear it reads.
func TestFA4BiasReachesAsFarAsItsPositions(t *testing.T) {
	for _, queries := range []int64{1, 2048} {
		at := func(keys, bias, window int64) float64 {
			return biased(t, 1, queries, max(keys, queries), bias, window, 1)[0].Clocks
		}
		if near, far := at(2048, 1024, 0), at(8192, 1024, 0); far <= near {
			t.Errorf("%d queries: %g clocks over 8192 keys, %g over 2048", queries, far, near)
		}
		if narrow, wide := at(8192, 512, 0), at(8192, 1024, 0); wide <= narrow {
			t.Errorf("%d queries: %g clocks with a bias over 1024 positions, %g over 512", queries, wide, narrow)
		}
		if a, b := at(8192, 512, 512), at(16384, 512, 512); a != b {
			t.Errorf("%d queries behind a window of 512: %g clocks over 8192 keys, %g over 16384", queries, a, b)
		}
	}
	if short, wide := biased(t, 1, 1, 640, 512, 0, 1)[0].Clocks, biased(t, 1, 1, 640, 1024, 0, 1)[0].Clocks; short != wide {
		t.Errorf("640 keys: %g clocks with a bias over 512 positions, %g over 1024", short, wide)
	}
	if w := biased(t, 1, 1, 8192, 1024, 0, 1); !w[0].Linked || len(w) != 1 {
		t.Errorf("%+v", w)
	}
}

// GIVEN one token's query over 8192 keys
// WHEN its keys are split over more blocks
// THEN the blocks finish sooner, read the same cache, and one more launch sums their partial results.
func TestFA4BiasSplitsTheKeys(t *testing.T) {
	whole, split := biased(t, 1, 1, 8192, 1024, 0, 1), biased(t, 1, 1, 8192, 1024, 0, 16)
	if len(split) != 2 || split[0].Clocks >= whole[0].Clocks || split[0].HBM != whole[0].HBM {
		t.Errorf("whole %+v, split %+v", whole, split)
	}
	if more := biased(t, 1, 1, 8192, 1024, 0, 64); more[0].Clocks > split[0].Clocks || more[1].HBM <= split[1].HBM {
		t.Errorf("64 blocks %+v, 16 blocks %+v", more, split)
	}
}

// GIVEN shapes and formats the kernel was not read for WHEN they are costed THEN each is refused.
func TestFA4BiasRefusesOtherShapes(t *testing.T) {
	good := motif.Shape{Batch: 1, M: 1, K: 128, N: 128, Groups: 8<<16 | 1, In: plan.DtypeBF16, Spread: 512}
	for name, change := range map[string]func(*motif.Shape){
		"no bias": func(s *motif.Shape) { s.Spread = 0 }, "a wider head": func(s *motif.Shape) { s.N = 256 },
		"an fp8 cache": func(s *motif.Shape) { s.In = plan.DtypeFP8 }, "keys that do not divide the queries": func(s *motif.Shape) { s.Groups = 8<<16 | 3 },
	} {
		s := good
		change(&s)
		if _, err := motifs.FA4Bias(facts.Instance{}, s, motif.Load{}, facts.KernelFacts{}, &motif.Env{SMs: 148}, nil); err == nil {
			t.Errorf("%s: not refused", name)
		}
	}
}
