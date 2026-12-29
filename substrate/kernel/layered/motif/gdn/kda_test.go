package gdn

import (
	"testing"

	"github.com/inference-sim/inference-sim/substrate/kernel/layered/facts"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif"
)

// GIVEN FlashKDA on 132 SMs, for prompts of 1,024 tokens
// WHEN the requests double, or a prompt does, or checkpoints are kept
// THEN the walk of a head stays one chain over its request's tiles; twice the tokens are twice the chain; eight heads of one
// request are walked by two programs each, which halves a program's products, and 256 heads by one; and a checkpoint is one
// more state written a head.
func TestAHeadsPromptIsOneChain(t *testing.T) {
	run := func(b, l, h, ckpt int64) (prep, walk motif.Work) {
		ws := kdaPrefill(motif.Shape{M: b, N: l, K: b * l, Groups: h, Wide: [3]int64{ckpt}}, 132, nil)
		return ws[0], ws[1]
	}
	p1, w1 := run(1, 1024, 8, 0)
	p2, w2 := run(1, 2048, 8, 0)
	if w2.UChain != 2*w1.UChain || p2.UChain != p1.UChain || p2.Grid != 2*p1.Grid {
		t.Errorf("1,024 tokens: %+v %+v; 2,048: %+v %+v", p1, w1, p2, w2)
	}
	if _, w := run(32, 1024, 8, 0); w1.Grid != 16 || w.Grid != 256 || w.TCBF16 != 2*w1.TCBF16 || w.UChain != w1.UChain {
		t.Errorf("one request: %+v, 32: %+v", w1, w)
	}
	if _, w := run(1, 1024, 8, 1); w.HBM-w1.HBM != 8*128*128*4 {
		t.Errorf("a checkpoint adds %g bytes", w.HBM-w1.HBM)
	}
}

// GIVEN a verify's six tokens a request
// WHEN the Triton walk and FlashInfer's packed decode run them
// THEN both write the state after each token; the packed decode splits a head's rows over a cluster while the SMs outnumber
// the heads, which leaves the bytes of memory as they are; and it runs on compute capability 10 alone.
func TestAVerifyWritesAStateAToken(t *testing.T) {
	const state = 128 * 128 * 4
	for name, run := range map[string]func(q int64) motif.Work{
		"walk":   func(q int64) motif.Work { return kdaWalk(motif.Shape{M: 64, N: q, K: 16}) },
		"packed": func(q int64) motif.Work { return kdaPacked(motif.Shape{M: 64, N: q, K: 16, Batch: 4}, 148) },
	} {
		a, b := run(6), run(7)
		if d := b.HBM - a.HBM; d < 64*16*state || d > 64*16*state*1.05 {
			t.Errorf("%s: a seventh token moves %g bytes, the states %d", name, d, 64*16*state)
		}
	}
	few, many := kdaPacked(motif.Shape{M: 1, N: 6, K: 16, Batch: 4}, 148), kdaPacked(motif.Shape{M: 64, N: 6, K: 16, Batch: 4}, 148)
	if few.Grid != 16*8 || many.Grid != 64*16 || 64*few.HBM != many.HBM || few.CC >= many.CC {
		t.Errorf("one request: %+v, 64: %+v", few, many)
	}
	if _, err := kdaLaunches(KernelKDAPacked)(facts.Instance{}, motif.Shape{M: 1, N: 6, K: 16, Batch: 4}, motif.Load{}, facts.KernelFacts{}, &motif.Env{SMs: 132}, nil); err == nil {
		t.Error("the packed decode ran on an unnamed chip")
	}
	for k := KernelConvUpdate; k <= KernelKDAConv; k++ {
		if got, ok := KernelOf(Tag(k)); ok != (k <= KernelCuteDecode || k >= KernelKDAPrefill) || ok && got != k {
			t.Errorf("kernel %d reads back as %d, %t", k, got, ok)
		}
	}
}
