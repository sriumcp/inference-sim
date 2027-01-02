package csa

import (
	"testing"

	"github.com/inference-sim/inference-sim/substrate/kernel/layered/facts"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif"
)

// GIVEN requests that verify q rows each against the same compressed keys
// WHEN DeepGEMM's paged logits run them one row at a time (Hopper) and in pairs (Blackwell)
// THEN one row at a time is the tensor work of as many separate requests, reading each request's keys from memory once; pairs
// cost the tensor work of q rounded up to even, half the reads of the keys through L2 per row, and store only the real rows.
func TestPagedLogitsShareAVerifysKeys(t *testing.T) {
	env := &motif.Env{SMs: 148}
	run := func(rows, reqs int64, flags uint32) motif.Work {
		w, err := MQAPaged(facts.Instance{}, motif.Shape{M: rows, N: 64, K: 128, Batch: 10000, Groups: reqs, Flags: flags}, motif.Load{}, facts.KernelFacts{}, env, nil)
		if err != nil {
			t.Fatal(err)
		}
		return w[0]
	}
	tensor := func(w motif.Work) float64 { return w.TCFP8 * w.Units }
	near := func(a, b float64) bool { return a > b*0.999999 && a < b*1.000001 }
	for _, reqs := range []int64{1, 6, 50} {
		for q := int64(2); q <= 5; q++ {
			apart, flat, pairs := run(reqs*q, 0, 0), run(reqs*q, reqs, 0), run(reqs*q, reqs, FlagPairedRows)
			if !near(tensor(flat), tensor(apart)) || flat.HBM >= apart.HBM || flat.L2 != apart.L2 {
				t.Errorf("%d requests of %d rows: flattened %+v, separate requests %+v", reqs, q, flat, apart)
			}
			even := run(reqs*(q+q%2), reqs, FlagPairedRows)
			if !near(tensor(pairs), tensor(even)) || !near(tensor(pairs)*float64(q), tensor(flat)*float64(q+q%2)) {
				t.Errorf("%d requests of %d rows: pairs' tensor work %g, the even verify's %g, one row at a time %g", reqs, q, tensor(pairs), tensor(even), tensor(flat))
			}
			if pairs.L2 >= flat.L2 || q%2 == 1 && pairs.HBM >= even.HBM {
				t.Errorf("%d requests of %d rows: pairs move %g through L2 and %g from memory; flattened %g, the even verify %g", reqs, q, pairs.L2, pairs.HBM, flat.L2, even.HBM)
			}
		}
	}
}

// GIVEN rows that score the same request's keys on DeepGEMM's later Blackwell kernel
// WHEN the engine hands them over together, or each as a request
// THEN together they read the keys once for as many rows as fill a tile of 128 row-head pairs, and score as many pairs; the
// splits are shared evenly, so no SM has more than one over the mean; and a 4-bit key moves half the payload.
func TestSplitKeysShareATile(t *testing.T) {
	env := &motif.Env{SMs: 148}
	run := func(rows, heads, keys, reqs int64, flags uint32) motif.Work {
		w, err := MQAPaged(facts.Instance{}, motif.Shape{M: rows, N: heads, K: 128, Batch: keys, Groups: reqs, Flags: flags | FlagSplitKeys}, motif.Load{}, facts.KernelFacts{}, env, nil)
		if err != nil {
			t.Fatal(err)
		}
		return w[0]
	}
	record := int64(128 + 4)
	for _, heads := range []int64{32, 64} {
		for _, keys := range []int64{200, 10000, 335000} {
			one := run(1, heads, keys, 0, 0)
			for rows := int64(2); rows <= 5; rows++ {
				together, apart := run(rows, heads, keys, 1, FlagPairedRows), run(rows, heads, keys, 1, 0)
				walks := (rows*heads + 127) / 128
				stored := (keys + 383) / 384 * 384
				if extra := together.L2 - together.HBM; extra != float64((walks-1)*stored*record) {
					t.Errorf("%d rows of %d heads, %d keys: %g bytes come from L2 again, want %d walks", rows, heads, keys, extra, walks-1)
				}
				if extra := apart.L2 - apart.HBM; extra != float64((rows-1)*stored*record) {
					t.Errorf("%d rows of %d heads apart, %d keys: %g bytes come from L2 again, want %d walks", rows, heads, keys, extra, rows-1)
				}
				if a, b := together.CC*together.Units*together.Skew, one.CC*one.Units*one.Skew; a <= b {
					t.Errorf("%d rows of %d heads: %g operations, no more than one row's %g", rows, heads, a, b)
				}
			}
			if one.Units > 148 || one.Skew < 1 || one.Skew > 2 {
				t.Errorf("%d heads, %d keys: %g SMs, the busiest %g times the mean", heads, keys, one.Units, one.Skew)
			}
			if fp4 := run(1, heads, keys, 0, FlagFP4Keys); fp4.HBM >= one.HBM || fp4.TCFP8*2 != one.TCFP8 || fp4.UChain >= one.UChain {
				t.Errorf("%d heads, %d keys: 4-bit keys %+v, 8-bit %+v", heads, keys, fp4, one)
			}
		}
	}
}
