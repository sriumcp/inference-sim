package motifs

import (
	"testing"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/facts"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif"
)

func fa4Work(t *testing.T, algo uint8, d, keys int64) []motif.Work {
	t.Helper()
	s := motif.Shape{Batch: 128, M: 1, K: keys, N: d, Groups: 32<<16 | 4, In: plan.DtypeFP8}
	w, err := FA4(facts.Instance{Kernel: KernelFA4, Tile: [3]uint16{64, 64}, Split: 1, Algo: algo}, s, motif.Load{}, facts.KernelFacts{}, &motif.Env{SMs: 132}, nil)
	if err != nil {
		t.Fatal(err)
	}
	return w
}

// GIVEN one FA4 call shape at d 512 (two math warp-groups) on the fp8 cache
// WHEN it runs the fp8-KV dequant path (bf16 query) instead of a native fp8 query
// THEN (compensated fp8, flash_fwd_sm90.py:3123-3259) the tensor work is exactly twice the
// native path's (QK and PV each run a high and a residual pass), each tile iteration adds a chain of
// 1 + 2·4 synchronous commit groups (QK, then a high and a residual PV pass per 64-column chunk of
// a warp-group's 256 columns), and the query read halves on the native path; the bytes of K and V
// are unchanged.
func TestFA4DequantRunsCompensatedPasses(t *testing.T) {
	for _, keys := range []int64{1000, 8700} {
		deq, nat := fa4Work(t, FA4Pack, 512, keys)[0], fa4Work(t, FA4Pack|FA4Native, 512, keys)[0]
		if deq.TCFP8 != 2*nat.TCFP8 {
			t.Errorf("keys %d: dequant TC %g, native %g", keys, deq.TCFP8, nat.TCFP8)
		}
		iters := float64((keys + 63) / 64)
		if deq.UChain != 9*iters || nat.UChain != 0 {
			t.Errorf("keys %d: chains %g / %g, want %g / 0", keys, deq.UChain, nat.UChain, 9*iters)
		}
		q := float64(128 * 32 * 512)
		if deq.HBM-nat.HBM != q {
			t.Errorf("keys %d: query bytes differ by %g, want %g", keys, deq.HBM-nat.HBM, q)
		}
	}
}

// GIVEN an FA4 decode call
// WHEN the keys grow (no window)
// THEN the main kernel's bytes and tensor work never fall.
func TestFA4MonotoneInKeys(t *testing.T) {
	var prev motif.Work
	for keys := int64(64); keys <= 32768; keys *= 2 {
		w := fa4Work(t, FA4Pack, 512, keys)[0]
		if w.HBM < prev.HBM || w.TCFP8*w.Units < prev.TCFP8*prev.Units {
			t.Errorf("keys %d: HBM %g (was %g), TC %g (was %g)", keys, w.HBM, prev.HBM, w.TCFP8*w.Units, prev.TCFP8*prev.Units)
		}
		prev = w
	}
}

// GIVEN FA4 decode calls at head dim 256 (one math warp-group per 64 rows) and 512 (two, the QK
// tiled MMA laid out (1, 2, 1) over one 64 x 64 fp8 atom, flash_fwd_sm90.py:182-193@8bfb566)
// WHEN their tensor and softmax work per tile iteration is read
// THEN at 512 both warp-groups compute the whole S (each needs whole rows: the softmax reduces
// within a warp-group and each warp-group's register-sourced PV reads all of P for its half of O):
// the QK runs once per warp-group and per query term (four times on the dequant path, against
// the PV's two), and the softmax's exponentials run once per warp-group; at 256 each runs once
// per term.
func TestFA4BothWarpGroupsComputeTheWholeS(t *testing.T) {
	const keys = 8704 // 136 tiles of 64
	iters := float64(keys / 64)
	tile := float64(2 * 64 * 64)
	for _, c := range []struct {
		algo               uint8
		d                  int64
		qkPasses, pvPasses float64
		softmaxCopies      float64
	}{
		{FA4Pack, 512, 4, 2, 2},             // dequant: 2 warp-groups x 2 query terms; P high and residual
		{FA4Pack | FA4Native, 256, 1, 1, 1}, // native fp8, one warp-group
		{FA4Pack, 256, 2, 2, 1},             // dequant below 512 (not routed at the pin): terms only
	} {
		w := fa4Work(t, c.algo, c.d, keys)[0]
		if got, want := w.TCFP8, tile*(c.qkPasses+c.pvPasses)*float64(c.d)*iters; got != want {
			t.Errorf("d %d algo %b: tensor work %g, want %g (QK %g passes, PV %g)", c.d, c.algo, got, want, c.qkPasses, c.pvPasses)
		}
		if got, want := w.SFU, c.softmaxCopies*64*64*iters; got != want {
			t.Errorf("d %d algo %b: exponentials %g, want %g (%g softmax copies)", c.d, c.algo, got, want, c.softmaxCopies)
		}
	}
}
