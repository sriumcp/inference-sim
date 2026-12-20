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
