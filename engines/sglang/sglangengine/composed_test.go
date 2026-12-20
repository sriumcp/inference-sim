// Original to blis-sglang.

package sglangengine

import (
	"testing"
	"time"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine"
	"github.com/inference-sim/inference-sim/substrate/contracts/kernel"
)

// splitKernel states a step whose composed edge (Overlap) differs from its serial edge (NoOverlap),
// as the layered core does when host work hides under the GPU.
type splitKernel struct {
	fakeKernel
	no, over time.Duration
}

func (k splitKernel) StepTime(kernel.Batch) kernel.StepEstimate {
	return kernel.StepEstimate{NoOverlap: k.no, Overlap: k.over,
		Stages: []kernel.StageEstimate{{NoOverlap: k.no * 2 / 3, Overlap: k.over * 3 / 4}, {NoOverlap: k.no / 3, Overlap: k.over / 4}}}
}

// GIVEN a kernel whose composed and serial edges differ
// WHEN the pool states Composed and when it does not
// THEN every pricing path (one pass, its stages, a DP group's ranks) takes the composed edge exactly
// when Composed is set and the serial edge otherwise, so today's pools are unchanged.
func TestAPassTakesTheComposedEdgeOnlyWhenThePoolSaysSo(t *testing.T) {
	k := splitKernel{no: 9 * time.Millisecond, over: 4 * time.Millisecond}
	b := decodes(4)
	for _, c := range []struct {
		composed bool
		want     engine.Duration
		stages   []engine.Duration
	}{{false, 9000, []engine.Duration{6000, 3000}}, {true, 4000, []engine.Duration{3000, 1000}}} {
		p := &pricer{k: k, composed: c.composed}
		if got := p.StepTime(b); got != c.want {
			t.Errorf("composed %v: StepTime %d, want %d", c.composed, got, c.want)
		}
		if st := p.StageTimes(b); len(st) != 2 || st[0] != c.stages[0] || st[1] != c.stages[1] {
			t.Errorf("composed %v: StageTimes %v, want %v", c.composed, st, c.stages)
		}
		if dp := p.StepTimesAcrossDP([]engine.Batch{b, b}); len(dp) != 2 || dp[0] != c.want || dp[1] != c.want {
			t.Errorf("composed %v: StepTimesAcrossDP %v, want both %d", c.composed, dp, c.want)
		}
	}
}
