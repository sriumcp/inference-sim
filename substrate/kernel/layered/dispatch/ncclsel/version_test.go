package ncclsel

import (
	"testing"

	"github.com/inference-sim/inference-sim/substrate/kernel/libsel/nccl"
)

// GIVEN the versioned entry point
// WHEN it is asked at 2.30.7 and at 2.31.2 over a grid of all-reduce and all-gather sizes, groups
// and capture states, and at a release libsel/nccl does not port
// THEN 2.30.7 answers exactly what Choose answers (vLLM's pin is unchanged), 2.31.2 answers every
// cell, and an unported version is refused rather than answered by another release's tuner.
func TestChooseAtIsChooseAt2307AndRefusesUnportedReleases(t *testing.T) {
	for _, op := range []Op{AllReduce, AllGather} {
		for _, n := range []int{2, 4, 8} {
			for S := int64(1024); S <= 256<<20; S *= 4 {
				S := S * int64(n)
				for _, capture := range []bool{false, true} {
					a, errA := Choose(op, n, S, capture)
					b, errB := ChooseAt(nccl.Version2307, op, n, S, capture)
					if (errA != nil) != (errB != nil) || a != b {
						t.Fatalf("op %d n %d S %d capture %v: Choose %+v (%v), ChooseAt 2.30.7 %+v (%v)", op, n, S, capture, a, errA, b, errB)
					}
					if _, err := ChooseAt(nccl.Version2312, op, n, S, capture); err != nil {
						t.Fatalf("2.31.2 op %d n %d S %d: %v", op, n, S, err)
					}
				}
			}
		}
	}
	if _, err := ChooseAt("2.31.1", AllReduce, 8, 1<<20, false); err == nil {
		t.Fatal("an unported NCCL release was answered")
	}
}
