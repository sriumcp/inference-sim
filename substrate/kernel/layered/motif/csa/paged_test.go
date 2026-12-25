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
