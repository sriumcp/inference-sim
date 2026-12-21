// Original to blis. EXPERIMENTAL: FlashMLA's SM90 sparse decode motif against its tile scheduler.

package csa

import (
	"testing"

	"github.com/inference-sim/inference-sim/substrate/kernel/layered/facts"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/layeredtest"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/waves"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/theta"
)

// GIVEN batches of b requests of nb blocks over 132 partitions, the fixed work 5 blocks a split
// WHEN partitioned as get_mla_metadata_kernel does
// THEN the arithmetic is the kernel's (payload = ceil(b (nb + 5) / parts) + 5): one request of 3
// blocks is cut into 3 splits of one block, each loaded 1 + 5; 64 such requests fit one to a
// partition, unsplit (payload 9 >= 3 + 5); and for every batch the laws hold: no more partitions
// work than exist, every request is at least one split, the partitions' loads cover every block
// and every split's fixed work, and no partition is loaded beyond the payload.
func TestFlashMLAPartitionIsTheTileSchedulers(t *testing.T) {
	type out struct{ working, load, splits, splitReqs, maxSplits int64 }
	for _, tc := range []struct {
		b, nb int64
		want  out
	}{
		{1, 3, out{3, 6, 3, 1, 3}},
		{4, 3, out{12, 6, 12, 4, 3}},
		{64, 3, out{64, 8, 64, 0, 1}},
		{256, 3, out{128, 16, 256, 0, 1}},
	} {
		w, l, s, sr, ms := fmlaPartition(tc.b, tc.nb, 132, fmlaFixedBlocks)
		if got := (out{w, l, s, sr, ms}); got != tc.want {
			t.Errorf("b %d nb %d: %+v, want %+v", tc.b, tc.nb, got, tc.want)
		}
	}
	for b := int64(1); b <= 600; b += 7 {
		for _, nb := range []int64{1, 2, 3, 6, 10, 18, 40} {
			for _, parts := range []int64{66, 132} {
				w, l, s, sr, ms := fmlaPartition(b, nb, parts, fmlaFixedBlocks)
				payload := cdiv(b*(nb+fmlaFixedBlocks), parts) + fmlaFixedBlocks
				switch {
				case w < 1 || w > parts:
					t.Fatalf("b %d nb %d parts %d: %d partitions work", b, nb, parts, w)
				case s < b || sr > b || ms < 1 || (sr == 0) != (s == b):
					t.Fatalf("b %d nb %d parts %d: %d splits, %d split requests, at most %d", b, nb, parts, s, sr, ms)
				case w*l < b*nb+fmlaFixedBlocks*s:
					t.Fatalf("b %d nb %d parts %d: %d partitions at most %d cover less than %d blocks and %d splits", b, nb, parts, w, l, b*nb, s)
				case l > payload:
					t.Fatalf("b %d nb %d parts %d: load %d above payload %d", b, nb, parts, l, payload)
				}
			}
		}
	}
}

// GIVEN the DeepSeek-V4 decode shape (64 padded heads, head dim 512, 3 blocks a request)
// WHEN priced at batch 1, 4 and 16 (each partition one block, its split's fixed work beside it)
// THEN the decode kernel costs the same at all three (one wave of equal CTAs; within 1% for the
// bytes the larger batches add), and at least 1 + 5
// blocks' work, so more than six times its block-only part (the price less one unit's block,
// launch and wave terms); the price grows once partitions take several blocks (batch 256); and
// the combine reads no splits when no request is split (batch 64: one request to a partition).
func TestFlashMLADecodeChargesEverySplitsFixedWork(t *testing.T) {
	th, err := theta.Resolve(layeredtest.Theta(t), theta.Target{Chip: layeredtest.Chip(t)})
	if err != nil {
		t.Fatal(err)
	}
	env := &motif.Env{Chip: layeredtest.Chip(t), SMs: 132}
	works := func(b int64) []motif.Work {
		s := motif.Shape{M: b, N: 192, K: 512, Groups: 64, Batch: 584}
		s.Coll.Bytes = b * 192
		ws, err := FMLADecode(facts.Instance{}, s, motif.Load{}, facts.KernelFacts{}, env, nil)
		if err != nil || len(ws) != 2 {
			t.Fatalf("batch %d: %d works, %v", b, len(ws), err)
		}
		return ws
	}
	price := func(w motif.Work) float64 { v := th.Read(); return waves.Pricer{}.Price(w, env, &v).Device }
	one := price(works(1)[0])
	for _, b := range []int64{4, 16} {
		if p := price(works(b)[0]); p < one || p > one*1.01 {
			t.Errorf("batch %d: decode %.3g s, batch 1 %.3g s: one block a partition should price alike (within 1%%)", b, p, one)
		}
	}
	block := works(1)[0]
	block.TCBF16, block.CC, block.SFU, block.UChain = block.TCBF16/6, block.CC/6, block.SFU/6, block.UChain/6
	v := th.Read()
	floor := v.At(theta.TLaunch) + v.At(theta.CCTA)
	if body, blockBody := one-floor, price(block)-floor; !(body > 5.5*blockBody) {
		t.Errorf("batch 1: decode body %.3g s is not about 6 blocks of %.3g s (1 block + 5 fixed)", body, blockBody)
	}
	if p := price(works(256)[0]); !(p > one) {
		t.Errorf("batch 256: decode %.3g s not above batch 1's %.3g s", p, one)
	}
	if c := works(64)[1]; c.HBM != 0 || c.UGdep != 0 {
		t.Errorf("batch 64: no request is split, yet the combine reads %g bytes over %g dependent trips", c.HBM, c.UGdep)
	}
	if c := works(1)[1]; !(c.HBM > 0) {
		t.Errorf("batch 1: one request in 3 splits, yet the combine reads nothing")
	}
}
