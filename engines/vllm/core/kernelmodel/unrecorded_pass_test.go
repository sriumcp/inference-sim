// Original to blis. EXPERIMENTAL.

package kernelmodel

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/contracts/kernel"
)

// GIVEN MiniMax-M3 or Kimi-K2.5 with graphs recorded up to 2,048 tokens
// WHEN steps are priced with what an unrecorded pass costs the host and without it
// THEN a step that replays a graph costs the same under both; a prompt just past the largest graph costs more, by the
// same amount whether its tokens come in one prompt or in several; and the longer the prompt, the less it adds, since
// the GPU works while the host issues.
func TestPassWithoutARecordedGraphWaitsForTheHost(t *testing.T) {
	for _, tc := range []struct {
		model string
		tp    int
	}{{"minimax-m3-mxfp8", 4}, {"kimi-k2.5", 8}, {"kimi-k2.5-nvfp4", 8}} {
		t.Run(tc.model, func(t *testing.T) { unrecordedPassWaits(t, tc.model, tc.tp) })
	}
}

func unrecordedPassWaits(t *testing.T, model string, tp int) {
	doc := strings.Replace(m3BreakDoc, "minimax-m3-mxfp8", model, 1)
	m := openEP(t, fmt.Sprintf(doc, "b200", tp, "FULL_AND_PIECEWISE", ", max_cudagraph_capture_size: 2048"))
	p := m.Lowered().Plan
	q := p
	q.Forward = append([]plan.LoweredLayer(nil), p.Forward...)
	for i := range q.Forward {
		terms := []plan.HostTerm{}
		for _, h := range q.Forward[i].EagerHostTerms() {
			if h.Count.Unrecorded == 0 {
				terms = append(terms, h)
			}
		}
		if len(terms) != len(q.Forward[i].EagerHostTerms()) {
			q.Forward[i].EagerHost = &terms
		}
	}
	with, err := m.layered.core(&p)
	if err != nil {
		t.Fatal(err)
	}
	without, err := m.layered.core(&q)
	if err != nil {
		t.Fatal(err)
	}
	adds := func(b kernel.Batch) time.Duration { return with.StepTime(b).Overlap - without.StepTime(b).Overlap }
	for _, b := range []kernel.Batch{m3Step(16), m3Step(0, 1024), m3Step(0, 2048), m3Step(16, 1024)} {
		if d := adds(b); d != 0 {
			t.Errorf("a step of %d requests that replays a graph changes by %v", len(b.Reqs), d)
		}
	}
	one, several := adds(m3Step(0, 2304)), adds(m3Step(0, 1024, 1024, 256))
	if one <= 0 {
		t.Fatalf("2,304 tokens past the largest graph add %v", one)
	}
	if d := (one - several).Abs(); d > one/10 {
		t.Errorf("one prompt adds %v, three prompts of the same tokens %v", one, several)
	}
	if long := adds(m3Step(0, 16384)); long >= one {
		t.Errorf("16,384 tokens add %v, 2,304 tokens %v", long, one)
	}
}
