package motifs

import (
	"math"
	"testing"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/facts"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/trtform"
)

func trtWork(t *testing.T, s motif.Shape) motif.Work {
	t.Helper()
	w, err := TRTAttention(facts.Instance{Kernel: KernelTRTAttention}, s, motif.Load{}, facts.KernelFacts{}, &motif.Env{SMs: 148}, nil)
	if err != nil || len(w) != 1 {
		t.Fatalf("%+v: %d launches, %v", s, len(w), err)
	}
	return w[0]
}

// GIVEN a TRT-LLM decode
// WHEN the context, the requests and the cache type vary
// THEN HBM traffic follows the cache bytes and nothing else, and more requests add dependent trips.
func TestTRTDecodeFollowsTheCacheBytes(t *testing.T) {
	s := motif.Shape{Batch: 4, M: 1, K: 8000, N: 128, Groups: 48<<16 | 8, In: plan.DtypeBF16}
	a := trtWork(t, s)
	long, more, fp8 := s, s, s
	long.K, more.Batch, fp8.In = 16000, 8, plan.DtypeFP8
	if b := trtWork(t, long); b.HBM != 2*a.HBM || b.Dep != a.Dep {
		t.Errorf("twice the context: HBM %g vs %g, trips %g vs %g", b.HBM, a.HBM, b.Dep, a.Dep)
	}
	if b := trtWork(t, more); b.HBM != 2*a.HBM || b.Dep <= a.Dep {
		t.Errorf("twice the requests: HBM %g vs %g, trips %g vs %g", b.HBM, a.HBM, b.Dep, a.Dep)
	}
	want := trtform.Attention.ReadFP8 / trtform.Attention.ReadBF16 / 2
	if b := trtWork(t, fp8); math.Abs(b.HBM/a.HBM-want) > 1e-12 {
		t.Errorf("fp8 cache reads %g of bf16's, want %g", b.HBM/a.HBM, want)
	}
}

// GIVEN a TRT-LLM prefill
// WHEN it grows, slides a window or extends a cached prefix
// THEN its scores grow with the square of the prompt, a window bounds them, and cached keys add to them.
func TestTRTPrefillIsBoundByItsScores(t *testing.T) {
	s := motif.Shape{Batch: 1, M: 8192, K: 8192, N: 64, Groups: 64<<16 | 8, In: plan.DtypeBF16}
	full := trtWork(t, s)
	half, cached := s, s
	half.M, half.K, cached.K = 4096, 4096, 16384
	if r := full.Clocks / trtWork(t, half).Clocks; r < 3.8 || r > 4 {
		t.Errorf("twice the prompt costs %.2f times the clocks, want just under 4", r)
	}
	if c := trtWork(t, cached); c.Clocks < 2.5*full.Clocks || c.HBM != full.HBM {
		t.Errorf("a cached prefix of the prompt's length: clocks %g vs %g, HBM %g vs %g", c.Clocks, full.Clocks, c.HBM, full.HBM)
	}
	s.Flags = 128 << WindowShift
	if w := trtWork(t, s); w.Clocks > full.Clocks/10 || w.HBM != full.HBM {
		t.Errorf("window 128: clocks %g of %g", w.Clocks, full.Clocks)
	}
}
