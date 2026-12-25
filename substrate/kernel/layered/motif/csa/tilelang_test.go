// Original to blis. EXPERIMENTAL (substrate/registry/experiments/invariance/DESIGN_R4.md §2, Layer 3).

package csa_test

import (
	"testing"

	"github.com/inference-sim/inference-sim/substrate/kernel/layered/facts"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/csa"
)

func tileLang(t *testing.T, tokens, heads, columns int64, rows float64) motif.Work {
	t.Helper()
	ws, err := csa.TileLangSparse(facts.Instance{}, motif.Shape{M: tokens, N: heads, K: 512, Groups: columns, Batch: csa.Bits(rows)}, motif.Load{}, facts.KernelFacts{}, &motif.Env{SMs: 132}, nil)
	if err != nil || len(ws) != 1 {
		t.Fatalf("%d tokens, %d heads, %d columns: %d launches, %v", tokens, heads, columns, len(ws), err)
	}
	return ws[0]
}

// GIVEN TileLang's sparse attention, which walks a token's whole index list
// WHEN tokens, heads, columns or the cache rows behind the list change
// THEN the tokens' work adds up; the list costs its length however few rows of the cache stand behind it, which only
// spares memory reads, never more than once a row; and 8 heads compute what 16 do, the least the kernel is built for,
// while 128 take two programs of 64.
func TestTileLangSparseLaws(t *testing.T) {
	const cols = 2112
	compute := func(w motif.Work) float64 { return w.Units * w.TCBF16 }
	one, many := tileLang(t, 1, 8, cols, cols), tileLang(t, 40, 8, cols, 40*cols)
	if many.Units != 40*one.Units || compute(many) != 40*compute(one) || many.HBM != 40*one.HBM || many.L2 != 40*one.L2 {
		t.Errorf("40 tokens are not 40 times one: %+v, %+v", many, one)
	}
	shared := tileLang(t, 40, 8, cols, 3000)
	if compute(shared) != compute(many) || shared.L2 != many.L2 || shared.HBM >= many.HBM {
		t.Errorf("a shared cache changes more than the memory read: %+v, %+v", shared, many)
	}
	if over := tileLang(t, 40, 8, cols, 1e9); over.HBM != many.HBM {
		t.Errorf("reads %v from memory for a list of %v", over.HBM, many.HBM)
	}
	if a, b := compute(tileLang(t, 4, 8, 2*cols, 100)), compute(tileLang(t, 4, 8, cols, 100)); a != 2*b {
		t.Errorf("a list twice as long computes %v, not twice %v", a, b)
	}
	if a, b := compute(tileLang(t, 4, 8, cols, 100)), compute(tileLang(t, 4, 16, cols, 100)); a != b {
		t.Errorf("8 heads compute %v, 16 heads %v", a, b)
	}
	if a, b := tileLang(t, 4, 64, cols, 100), tileLang(t, 4, 128, cols, 100); b.Units != 2*a.Units || a.TCBF16 != b.TCBF16 || a.MMAV2 != 0 || one.MMAV2 != 1 {
		t.Errorf("64 heads %+v, 128 heads %+v", a, b)
	}
}

// GIVEN an index list that is no whole number of blocks, or a head count the kernel is not built for
// WHEN the attention is priced
// THEN it is refused.
func TestTileLangSparseRefusals(t *testing.T) {
	for _, s := range []motif.Shape{{M: 1, N: 8, K: 512, Groups: 2051, Batch: csa.Bits(1)}, {M: 1, N: 96, K: 512, Groups: 2048, Batch: csa.Bits(1)}, {M: 0, N: 8, K: 512, Groups: 2048, Batch: csa.Bits(1)}} {
		if ws, err := csa.TileLangSparse(facts.Instance{}, s, motif.Load{}, facts.KernelFacts{}, &motif.Env{SMs: 132}, nil); err == nil {
			t.Errorf("%+v priced as %+v", s, ws)
		}
	}
}
