package motifs

import (
	"math"
	"testing"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/contracts/spec/hardware"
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
// THEN HBM traffic follows the cache bytes and nothing else, and more requests add SM clocks, which overlap the read,
// not dependent trips, which would add to it.
func TestTRTDecodeFollowsTheCacheBytes(t *testing.T) {
	s := motif.Shape{Batch: 4, M: 1, K: 8000, N: 128, Groups: 48<<16 | 8, In: plan.DtypeBF16}
	a := trtWork(t, s)
	long, more, fp8 := s, s, s
	long.K, more.Batch, fp8.In = 16000, 8, plan.DtypeFP8
	if b := trtWork(t, long); b.HBM != 2*a.HBM || b.Dep != a.Dep {
		t.Errorf("twice the context: HBM %g vs %g, trips %g vs %g", b.HBM, a.HBM, b.Dep, a.Dep)
	}
	if b := trtWork(t, more); b.HBM != 2*a.HBM || b.Clocks != 2*a.Clocks || b.Dep != a.Dep {
		t.Errorf("twice the requests: HBM %g vs %g, clocks %g vs %g, trips %g vs %g", b.HBM, a.HBM, b.Clocks, a.Clocks, b.Dep, a.Dep)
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

// GIVEN a TRT-LLM prefill and a decode on compute capabilities 10.0 and 10.3, whose exponential unit is twice as fast
// WHEN each is counted
// THEN the prefill's clocks fall by half the exponentials' share, its memory traffic is unchanged, and the decode, which
// memory binds, is the same work on both.
func TestTRTPrefillReadsTheExponentialUnitsRate(t *testing.T) {
	on := func(cc string, s motif.Shape) motif.Work {
		w, err := TRTAttention(facts.Instance{Kernel: KernelTRTAttention}, s, motif.Load{}, facts.KernelFacts{},
			&motif.Env{SMs: 148, Chip: &hardware.Chip{ComputeCapability: cc}}, nil)
		if err != nil || len(w) != 1 {
			t.Fatalf("%s %+v: %d launches, %v", cc, s, len(w), err)
		}
		return w[0]
	}
	s := motif.Shape{Batch: 1, M: 8192, K: 8192, N: 64, Groups: 64<<16 | 8, In: plan.DtypeBF16}
	base, ultra, f := on("10.0", s), on("10.3", s), trtform.Attention
	want := (f.ScoreClocks + f.ExpClocks/2) / (f.ScoreClocks + f.ExpClocks)
	if r := ultra.Clocks / base.Clocks; math.Abs(r-want) > 1e-12 || r > 0.75 || ultra.HBM != base.HBM {
		t.Errorf("clocks ratio %g, want %g; HBM %g vs %g", r, want, ultra.HBM, base.HBM)
	}
	if none := trtWork(t, s); none.Clocks != base.Clocks {
		t.Errorf("no chip: %g clocks, want 10.0's %g", none.Clocks, base.Clocks)
	}
	s.M = 1
	if a, b := on("10.0", s), on("10.3", s); a != b {
		t.Errorf("the decode differs: %+v vs %+v", a, b)
	}
}
