package coll_test

import (
	"testing"

	"github.com/inference-sim/inference-sim/substrate/kernel/layered/facts"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/coll"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/motifs"
)

// GIVEN vLLM's all-gather and reduce-scatter over multicast symmetric memory, S bytes over n ranks
// WHEN they are costed
// THEN each is one launch in which the ranks meet once, with a thread for every 16 bytes of a rank's part; the gather sends
// and the reduce-scatter writes the other ranks (n-1)/n of S; and twice the bytes are twice the traffic.
func TestALamportExchangeMeetsOnce(t *testing.T) {
	for _, flags := range []uint32{coll.FlagAllGather, coll.FlagReduceScatter} {
		for _, n := range []int32{2, 8} {
			for _, S := range []int64{1 << 16, 8 << 20} {
				one := cost(t, facts.Instance{Kernel: coll.KernelLamport}, motif.Shape{Flags: flags | motifs.FlagGraph, Coll: motif.Collective{Group: n, Bytes: S}})
				two := cost(t, facts.Instance{Kernel: coll.KernelLamport}, motif.Shape{Flags: flags | motifs.FlagGraph, Coll: motif.Collective{Group: n, Bytes: 2 * S}})
				if len(one) != 1 || len(two) != 1 {
					t.Fatalf("%d and %d launches", len(one), len(two))
				}
				w := one[0]
				if want := float64(S) * float64(n-1) / float64(n); w.Barriers != 1 || w.LinkBytes != want || two[0].LinkBytes != 2*want || two[0].HBM != 2*w.HBM {
					t.Errorf("flags %#x, %d ranks, %d bytes: %v meetings, %v bytes over the links, want 1 and %v", flags, n, S, w.Barriers, w.LinkBytes, want)
				}
				threads, blocks := int64(128), S/int64(n)/16/128
				if flags == coll.FlagReduceScatter {
					threads, blocks = 256, S/16/256 // a thread a pack of every part
				}
				if int64(w.Grid) != blocks || int64(w.Occ)*threads != 2048 {
					t.Errorf("flags %#x, %d ranks, %d bytes: %v blocks of which an SM holds %v, want %d", flags, n, S, w.Grid, w.Occ, blocks)
				}
			}
		}
	}
}

// GIVEN an exchange of rows' query or output parts between 8 ranks
// WHEN it is costed
// THEN the ranks meet before and after one launch, which has a block for every 1024 bf16 elements of a row's part and rank,
// writes the other 7 ranks their parts and reads its own rows once; and a shape that does not state the exchange is refused.
func TestATokenPushMeetsBeforeAndAfter(t *testing.T) {
	const rows, ranks = 1024, 8
	for _, width := range []int64{8 * 576, 8 * 512, 100} {
		S := int64(rows * ranks * width * 2)
		s := motif.Shape{M: rows, N: width, Flags: coll.FlagTokenPush, Coll: motif.Collective{Group: ranks, Bytes: S}}
		ws := cost(t, facts.Instance{Kernel: coll.KernelTokenPush}, s)
		if len(ws) != 3 || ws[0].Barriers != 1 || ws[2].Barriers != 1 || ws[0].LinkBytes+ws[2].LinkBytes != 0 {
			t.Fatalf("width %d: %d launches %+v", width, len(ws), ws)
		}
		if w := ws[1]; int64(w.Grid) != rows*ranks*((width+1023)/1024) || w.LinkBytes != float64(S)*7/8 || w.HBM != float64(2*S) {
			t.Errorf("width %d: %v blocks, %v bytes over the links, %v of memory", width, w.Grid, w.LinkBytes, w.HBM)
		}
		s.Flags = 0
		if _, err := (motifs.Coster{}).CostAll(facts.Instance{Kernel: coll.KernelTokenPush}, s, motif.Load{}, facts.KernelFacts{}, env, nil); err == nil {
			t.Error("a shape without the exchange's flag was costed")
		}
	}
}
