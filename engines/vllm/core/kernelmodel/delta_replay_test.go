// Original to blis-vllm.

package kernelmodel

import (
	"math/rand"
	"testing"

	"github.com/inference-sim/inference-sim/substrate/contracts/kernel"
)

// steadyTotals states the verifies of decodes (each scheduling width tokens past its prompt) by
// width totals with their drafter's pass, as the vLLM engine does (core/vllm deltaState.add).
func steadyTotals(m *Model, decodes []ReqShape, width int) *kernel.DecodeTotals {
	bounds, ok := m.DraftDecodeBounds()
	if !ok {
		return nil
	}
	t := new(kernel.DecodeTotals)
	t.Draft = new(kernel.DecodeTotals)
	for _, r := range decodes {
		t.AddRows(r.Computed, width, bounds)
		t.Draft.AddRows(r.Computed+width, m.DraftWidth(), bounds)
	}
	return t
}

// randomReplayStep is a step of prefill chunks (some past the replay window, some far from their
// prompt's end, some short) and DSpark verifies of six tokens.
func randomReplayStep(rng *rand.Rand) (chunks, decodes []ReqShape) {
	for range rng.Intn(3) {
		n := []int{40, 700, 760, 1500, 4096, 8000}[rng.Intn(6)]
		c := rng.Intn(3) * 20000
		chunks = append(chunks, ReqShape{Scheduled: n, Computed: c, PromptLen: c + n + rng.Intn(2)*50000})
	}
	for i := range 1 + rng.Intn(60) {
		decodes = append(decodes, ReqShape{Scheduled: 6, Computed: 1000 + rng.Intn(200_000) + i, PromptLen: 900})
	}
	return chunks, decodes
}

// GIVEN DeepSeek-V4.1-Flash with DSpark and its decoder-side bounded replay (piecewise and FULL
// graphs, stated replay graph sizes, one rank and data-parallel groups)
// WHEN random steps of prefill chunks and verifies are priced with the verifies listed, and with
// them stated by width totals
// THEN the step times (each rank's, in a lockstep step) are equal: the replay keeps every row of a
// verify no wider than its window, and counts them in its batch whole.
func TestReplayPricesVerifiesByTotalsAsListed(t *testing.T) {
	for _, extra := range []string{"", "      max_cudagraph_capture_size: 2048\n",
		"      compilation_config: {decoder_replay_cudagraph_capture_sizes: [256, 4096]}\n"} {
		for _, dp := range []int{1, 4} {
			m, err := openReplayAt(t, 8/dp, dp, extra)
			if err != nil {
				t.Fatalf("dp %d %q: %v", dp, extra, err)
			}
			if _, ok := m.DraftDecodeBounds(); !ok {
				t.Fatalf("dp %d %q: the replay pool refuses verifies by totals", dp, extra)
			}
			rng := rand.New(rand.NewSource(int64(dp*7 + len(extra))))
			for range 60 {
				if dp == 1 {
					chunks, decodes := randomReplayStep(rng)
					listed := m.StepTimeOfStep(append(append([]ReqShape(nil), chunks...), decodes...), false)
					byTotals := m.StepTimeOfTotals(chunks, steadyTotals(m, decodes, 6), false)
					if listed != byTotals {
						t.Fatalf("%q: listed %d, by totals %d (%d chunks, %d verifies)", extra, listed, byTotals, len(chunks), len(decodes))
					}
					continue
				}
				listedRanks := make([][]ReqShape, dp)
				chunkRanks := make([][]ReqShape, dp)
				totals := make([]*kernel.DecodeTotals, dp)
				for r := range dp {
					if rng.Intn(4) == 0 {
						continue // an idle rank: its dummy batch
					}
					chunks, decodes := randomReplayStep(rng)
					chunkRanks[r] = chunks
					listedRanks[r] = append(append([]ReqShape(nil), chunks...), decodes...)
					totals[r] = steadyTotals(m, decodes, 6)
				}
				a := m.StepTimesAcrossDPOfStep(listedRanks, false)
				b := m.StepTimesAcrossDPOfTotals(chunkRanks, totals, false)
				for r := range a {
					if a[r] != b[r] {
						t.Fatalf("dp %d %q: rank %d listed %d, by totals %d", dp, extra, r, a[r], b[r])
					}
				}
			}
		}
	}
}

// GIVEN a pool with a decoder-side bounded replay
// WHEN its replay could cut a decoder stated by totals -- a verify wider than the window, or a
// replay split across prefill-context-parallel ranks
// THEN the model refuses totals; otherwise, and without a replay, it accepts them.
func TestReplayRefusesTotalsWhereItCouldCutAVerify(t *testing.T) {
	for _, c := range []struct {
		name   string
		replay *decoderReplay
		spec   int
		trims  bool
	}{
		{"no replay", nil, 5, false},
		{"window holds the verify", &decoderReplay{window: 128, pcp: 1}, 5, false},
		{"window just holds it", &decoderReplay{window: 6, pcp: 1}, 5, false},
		{"verify wider than the window", &decoderReplay{window: 5, pcp: 1}, 5, true},
		{"prefill context parallel", &decoderReplay{window: 128, pcp: 2}, 5, true},
	} {
		m := &Model{replay: c.replay, specTokens: c.spec}
		if got := m.replayTrimsSteady(); got != c.trims {
			t.Errorf("%s: replayTrimsSteady %v, want %v", c.name, got, c.trims)
		}
	}
}
