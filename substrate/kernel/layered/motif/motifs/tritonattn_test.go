// Original to blis. EXPERIMENTAL: SGLang's Triton attention.

package motifs_test

import (
	"testing"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/facts"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/motifs"
)

func tritonLaunches(t *testing.T, batch, queries, keys, sms int64) []motif.Work {
	t.Helper()
	f, inst := motifs.TritonExtend, facts.Instance{Tile: [3]uint16{64, 64}}
	if queries == 1 {
		f, inst = motifs.TritonDecode, facts.Instance{Tile: [3]uint16{16, 32}, Split: 8}
	}
	ws, err := f(inst, motif.Shape{Batch: batch, M: queries, K: keys, N: 256, Groups: 32<<16 | 2, In: plan.DtypeBF16}, motif.Load{}, facts.KernelFacts{}, &motif.Env{SMs: int(sms)}, nil)
	if err != nil {
		t.Fatal(err)
	}
	return ws
}

func total(ws []motif.Work, of func(motif.Work) float64) (sum float64) {
	for _, w := range ws {
		sum += of(w)
	}
	return sum
}

// GIVEN SGLang's Triton attention over a prompt chunk
// WHEN the chunk comes in two halves, the second over the first's cached keys, instead of whole
// THEN the tensor work is the same, since the same query and key tiles meet; and the halves read the cache of the first again.
func TestTritonExtendComputesAChunkOnceHoweverItIsCut(t *testing.T) {
	tensor := func(w motif.Work) float64 { return w.TCBF16 * w.Units }
	bytes := func(w motif.Work) float64 { return w.HBM }
	for _, n := range []int64{128, 1024, 8192} {
		whole, a, b := tritonLaunches(t, 2, n, n, 148), tritonLaunches(t, 2, n/2, n/2, 148), tritonLaunches(t, 2, n/2, n, 148)
		if one, two := total(whole, tensor), total(a, tensor)+total(b, tensor); one != two {
			t.Errorf("%d tokens: %g tensor operations whole, %g in halves", n, one, two)
		}
		if one, two := total(whole, bytes), total(a, bytes)+total(b, bytes); two <= one {
			t.Errorf("%d tokens: %g bytes whole, %g in halves", n, one, two)
		}
	}
	// A causal query tile stops at its own keys: a whole prompt costs about half of what as many cached keys do.
	if own, cached := total(tritonLaunches(t, 1, 8192, 8192, 148), tensor), total(tritonLaunches(t, 1, 8192, 16384, 148), tensor); cached < 2.9*own || cached > 3*own {
		t.Errorf("8192 queries take %g tensor operations over their own keys, %g with as many cached", own, cached)
	}
}

// GIVEN SGLang's Triton attention over one query a request
// WHEN requests, keys and SMs change
// THEN every key is read once whatever the splits; a lone request's keys are split over programs, and a batch that fills the GPU
// keeps them whole; and the splits' key tiles hold every key, with less than half as many again to spare.
func TestTritonDecodeSplitsKeysToFillTheGPU(t *testing.T) {
	const tile, headTiles, width = 32, 2, 256
	for _, sms := range []int64{132, 148} {
		for _, keys := range []int64{33, 1000, 8192, 100_000} {
			last := 0.0
			for _, batch := range []int64{1, 16, 128, 1024, 8192} {
				ws := tritonLaunches(t, batch, 1, keys, sms)
				splits := ws[0].Units / float64(batch*headTiles)
				if splits < 1 || splits > 8 || last != 0 && splits > last {
					t.Errorf("%d requests of %d keys: %g splits, %g with fewer requests", batch, keys, splits, last)
				}
				last = splits
				steps := ws[0].TCBF16 * ws[0].Units / float64(2*2*16*tile*width*batch*headTiles)
				if need := float64((keys + tile - 1) / tile); steps < need || steps > 1.5*need+8 {
					t.Errorf("%d requests of %d keys: %g key tiles a head tile, %g hold them", batch, keys, steps, need)
				}
				if cache := float64(batch * keys * 2 * 2 * width * 2); ws[0].HBM < cache || ws[0].HBM > 1.5*cache && keys > 1000 {
					t.Errorf("%d requests of %d keys read %g bytes, the cache holds %g", batch, keys, ws[0].HBM, cache)
				}
			}
			if lone := tritonLaunches(t, 1, 1, keys, sms)[0].Units / headTiles; keys >= 1000 && lone < 8 || last != 1 {
				t.Errorf("%d SMs, %d keys: a lone request takes %g splits, 8192 requests %g", sms, keys, lone, last)
			}
		}
	}
}
