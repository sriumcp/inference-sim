// Original to blis-sglang.

package sglangengine

import (
	"fmt"
	"math/rand"
	"testing"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine"
	"github.com/inference-sim/inference-sim/substrate/contracts/kernel"
)

// GIVEN random passes of decodes and prefills, with and without CUDA graph buckets
// WHEN a pass is shaped listed (the reference) and with a random subset of its one-token decodes
// stated by totals
// THEN the cost model sees the same listed rows, the same decodes in all and the same graph pad.
// (The kernel prices totals as it prices the rows they sum: substrate/kernel's own property.)
func TestAPassStatedByTotalsIsShapedAsThePassListed(t *testing.T) {
	bounds := []kernel.DecodeBound{{Entry: 1, Cap: 128}, {Entry: 64}}
	rng := rand.New(rand.NewSource(5))
	for _, buckets := range [][]int{nil, {1, 2, 4, 8, 16, 32}} {
		p := &pricer{k: newHost().k, buckets: buckets, width: 1}
		for i := 0; i < 2000; i++ {
			var full, listed engine.Batch
			var d kernel.DecodeTotals
			for j := rng.Intn(40); j > 0; j-- {
				s := engine.Scheduled{ID: fmt.Sprint(j), Tokens: 1, PromptLen: 1 + rng.Intn(50)}
				s.Computed = s.PromptLen + rng.Intn(300)
				if rng.Intn(8) == 0 {
					s.Tokens, s.Computed = 1+rng.Intn(64), rng.Intn(s.PromptLen)
				}
				full.Reqs = append(full.Reqs, s)
				if s.Tokens == 1 && rng.Intn(3) > 0 {
					d.Add(s.Computed+1, bounds)
					continue
				}
				listed.Reqs = append(listed.Reqs, s)
			}
			want, got := p.shape(full), p.shapeTotals(listed, &d)
			if want.PadTokens != got.PadTokens || want.Requests() != got.Requests() || want.DecodeThreshold != got.DecodeThreshold ||
				len(got.Reqs) != len(listed.Reqs) || got.Decodes.Count != d.Count || got.Decodes.Context != d.Context {
				t.Fatalf("buckets %v: listed shape %+v, by totals %+v", buckets, want, got)
			}
		}
	}
}

// GIVEN random lock-step iterations of an attention-DP group (ranks idle, decoding or prefilling,
// CUDA graphs on or off, the MoE input gathered across ranks or not)
// WHEN each rank's one-token decoders beyond its first listed ones are stated by totals instead
// THEN every rank's priced batch has the same request count, tokens, graph padding and group
// tokens as when every request is listed: the iteration is shaped alike, so priced alike.
func TestADPIterationStatedByTotalsIsShapedAsTheIterationListed(t *testing.T) {
	bounds := []kernel.DecodeBound{{Entry: 1, Cap: 128}, {Entry: 64}}
	rng := rand.New(rand.NewSource(11))
	for _, gather := range []bool{false, true} {
		for _, buckets := range [][]int{nil, {1, 2, 4, 8, 16, 32, 64}} {
			p := &pricer{k: newHost().k, buckets: buckets, width: 1, gather: gather}
			for i := 0; i < 2000; i++ {
				dp := 2 + rng.Intn(4)
				full, listed := make([]engine.Batch, dp), make([]engine.Batch, dp)
				totals := make([]*kernel.DecodeTotals, dp)
				for r := 0; r < dp; r++ {
					if rng.Intn(4) == 0 {
						continue // an idle rank
					}
					var d kernel.DecodeTotals
					for j := rng.Intn(40); j > 0; j-- {
						s := engine.Scheduled{ID: fmt.Sprintf("%d/%d", r, j), Tokens: 1, PromptLen: 1 + rng.Intn(50)}
						s.Computed = s.PromptLen + rng.Intn(300)
						if rng.Intn(10) == 0 {
							s.Tokens, s.Computed = 1+rng.Intn(64), rng.Intn(s.PromptLen)
						}
						full[r].Reqs = append(full[r].Reqs, s)
						if s.Tokens == 1 && rng.Intn(3) > 0 {
							d.Add(s.Computed+1, bounds)
							continue
						}
						listed[r].Reqs = append(listed[r].Reqs, s)
					}
					if d.Count > 0 {
						totals[r] = &d
					}
				}
				_, want := p.dpEstimates(full)
				_, got := p.dpEstimatesTotals(listed, totals)
				for r := range want {
					w, g := want[r], got[r]
					if w.PadTokens != g.PadTokens || w.Requests() != g.Requests() || w.Tokens() != g.Tokens() ||
						w.GroupTokens != g.GroupTokens || w.DecodeThreshold != g.DecodeThreshold || len(g.Reqs) != len(listed[r].Reqs) {
						t.Fatalf("gather %v buckets %v rank %d: listed shape %+v, by totals %+v", gather, buckets, r, w, g)
					}
				}
			}
		}
	}
}
