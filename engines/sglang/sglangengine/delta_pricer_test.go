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
