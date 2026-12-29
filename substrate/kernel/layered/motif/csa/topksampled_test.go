package csa

import (
	"testing"

	"github.com/inference-sim/inference-sim/substrate/kernel/layered/facts"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif"
)

func sampled(t *testing.T, rows, parts int64, length float64) motif.Work {
	t.Helper()
	ws, err := TopKSampled(facts.Instance{}, motif.Shape{M: rows, N: 512, Groups: parts, Batch: Bits(length)}, motif.Load{}, facts.KernelFacts{}, nil, nil)
	if err != nil || len(ws) != 1 {
		t.Fatalf("%d works, %v", len(ws), err)
	}
	return ws[0]
}

// GIVEN rows of scores WHEN their best 512 are chosen under a sampled threshold
// THEN a row's scores are read from memory once, so doubling a long row adds their bytes alone; splitting a row divides a
// program's work and moves nothing more; and a row that fits the choice reads no score.
func TestSampledTopKReadsARowOnce(t *testing.T) {
	a, b := sampled(t, 300, 1, 4000), sampled(t, 300, 1, 8000)
	if got := b.HBM - a.HBM; got != 300*4000*fp32Bytes {
		t.Errorf("4,000 more scores a row move %g bytes more", got)
	}
	if s := sampled(t, 300, 4, 8000); s.CC >= b.CC || s.HBM != b.HBM || s.Units != 4*b.Units {
		t.Errorf("split four ways: %+v, whole %+v", s, b)
	}
	if s := sampled(t, 300, 1, 500); s.HBM != 300*512*fp32Bytes {
		t.Errorf("a row of 500 scores moves %g bytes", s.HBM)
	}
	if k, ok := KernelOf(Tag(KernelTopKSampled)); !ok || k != KernelTopKSampled {
		t.Errorf("the tag reads back as %d", k)
	}
}
