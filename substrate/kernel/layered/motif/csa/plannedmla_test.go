package csa

import (
	"testing"

	"github.com/inference-sim/inference-sim/substrate/kernel/layered/facts"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif"
)

func planned(t *testing.T, rows, keys, heads int64) motif.Work {
	t.Helper()
	s := motif.Shape{M: rows, N: keys, K: 512, Groups: heads, Batch: 1024, Coll: motif.Collective{Bytes: rows * keys}}
	ws, err := PlannedMLA(facts.Instance{}, s, motif.Load{}, facts.KernelFacts{}, &motif.Env{SMs: 132}, nil)
	if err != nil || len(ws) != 1 {
		t.Fatalf("%d works, %v", len(ws), err)
	}
	return ws[0]
}

// GIVEN rows that each attend 2,048 cached ones of their own on 132 SMs
// WHEN FlashInfer's plan shares them out
// THEN an SM's work goes up a row at a time past 132 rows; fewer rows are cut so that every SM works, whose parts move
// bytes of their own; 8 heads cost what 64 do in tensor work, since a row's tile is padded; and 512 heads run in pairs.
func TestThePlanFillsTheSMs(t *testing.T) {
	one, two := planned(t, 132, 2048, 8), planned(t, 133, 2048, 8)
	if two.TCBF16 != 2*one.TCBF16 {
		t.Errorf("the 133rd row takes an SM's work from %g to %g", one.TCBF16, two.TCBF16)
	}
	half := planned(t, 66, 2048, 8)
	if half.Grid != 132 || half.TCBF16 != one.TCBF16/2 || half.HBM <= one.HBM/2 {
		t.Errorf("66 rows: %+v, 132 rows: %+v", half, one)
	}
	if h := planned(t, 132, 2048, 64); h.TCBF16 != one.TCBF16 || h.HBM <= one.HBM {
		t.Errorf("64 heads: %+v, 8 heads: %+v", h, one)
	}
	if h := planned(t, 132, 2048, 512); h.Grid != 132 || h.TCBF16 != 8*one.TCBF16 {
		t.Errorf("512 heads: %+v", h)
	}
	if k, ok := KernelOf(Tag(KernelPlannedMLA)); !ok || k != KernelPlannedMLA {
		t.Errorf("the tag reads back as %d", k)
	}
}
