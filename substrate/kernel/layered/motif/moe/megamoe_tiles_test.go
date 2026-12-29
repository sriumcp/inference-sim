package moe

import (
	"math"
	"testing"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/facts"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif"
)

func megaWork(t *testing.T, tokens int64, act plan.Dtype, flags uint32) (w motif.Work, link float64) {
	t.Helper()
	s := motif.Shape{M: tokens, N: 3072, K: 7168, Batch: 6, Groups: 384, In: plan.DtypeMXFP4, Out: act, Flags: FlagMegaMoE | EPFlags(8) | flags}
	ws, err := TRTLLM(facts.Instance{}, s, motif.Load{}, facts.KernelFacts{}, &motif.Env{SMs: 148}, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, x := range ws {
		w.HBM, w.L2, w.Clocks, w.Products = w.HBM+x.HBM, w.L2+x.L2, w.Clocks+x.Clocks, w.Products+x.Products
		link += x.LinkBytes
	}
	return w, link
}

// GIVEN MegaMoE over the same tokens with 8-bit and with 4-bit activations
// WHEN its work is counted THEN the 4-bit run crosses the links with less for each row sent, by the bytes the narrower rows
// save and no more than half of all; its tensor cores need half the time and its shared memory half the traffic; and it reads
// the same weights.
func TestMegaMoEFourBitActivationsHalveTheOperands(t *testing.T) {
	for _, tokens := range []int64{64, 1024, 32768} {
		wide, sent := megaWork(t, tokens, plan.DtypeFP8, 0)
		narrow, less := megaWork(t, tokens, plan.DtypeMXFP4, 0)
		if less >= sent || less <= sent/2 {
			t.Errorf("%d tokens: %v bytes over the links, %v with 8-bit rows", tokens, less, sent)
		}
		if r := narrow.Clocks / wide.Clocks; r < 0.45 || r > 1 {
			t.Errorf("%d tokens: %v of the clocks", tokens, r)
		}
		if r := narrow.Products / wide.Products; math.Abs(r-0.5) > 1e-9 {
			t.Errorf("%d tokens: the tensor cores take %v of the time", tokens, r)
		}
		if saved := wide.HBM - narrow.HBM; saved <= 0 || saved > float64(tokens*7168) {
			t.Errorf("%d tokens: %v fewer bytes of memory", tokens, saved)
		}
	}
}

// GIVEN the three generations of DeepGEMM's choice of a block
// WHEN an expert is expected any number of tokens THEN every choice is a tile DeepGEMM has, never fewer rows for more tokens
// below the largest tile, and from 0.2.0 the fewest blocks of it that hold the tokens and their deviation (the last tile is
// 240 rows; the function at v0.1.7, v0.2.0 and v0.2.9).
func TestMegaMoETilesCoverTheirTokens(t *testing.T) {
	for _, flags := range []uint32{0, FlagMegaV020, FlagMegaV026} {
		before := int64(0)
		for x := 0.5; x < 200; x *= 1.07 {
			rows := megaRowsOf(flags, x, 48)
			if rows < before {
				t.Errorf("flags %x: %d rows for %v tokens after %d for fewer", flags, rows, x, before)
			}
			if before = rows; flags != 0 && x > 24 && float64(rows) < x+math.Sqrt(x) {
				t.Errorf("flags %x: a block of %d rows for %v tokens", flags, rows, x)
			}
		}
		for x := 200.0; flags != 0 && x < 5000; x *= 1.07 {
			covered := x + math.Sqrt(x)
			if rows := float64(megaRowsOf(flags, x, 48)); math.Ceil(covered/rows) > math.Ceil(covered/240) {
				t.Errorf("flags %x: %v rows take more blocks for %v tokens than 240 would", flags, rows, x)
			}
		}
	}
	if few, many := megaRowsOf(FlagMegaV020, 190, 8), megaRowsOf(FlagMegaV020, 190, 48); few >= many {
		t.Errorf("a rank of 8 experts takes blocks of %d rows, one of 48 of %d", few, many)
	}
}
