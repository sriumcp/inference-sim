package latencykernel

import (
	"math"
	"math/rand/v2"
	"testing"
	"time"

	"github.com/inference-sim/inference-sim/substrate/contracts/kernel"
	"github.com/inference-sim/inference-sim/substrate/load"
)

// busiestDistinct is an exact expectation, so a direct simulation of the draw it describes agrees.
func TestBusiestDistinctIsTheExpectedMaximum(t *testing.T) {
	rng := rand.New(rand.NewPCG(1, 2))
	for _, c := range []struct {
		held, ranks int
		touched     float64
	}{{64, 8, 1.25}, {64, 8, 10}, {32, 4, 24}, {128, 2, 5}} {
		const draws = 20000
		sum := 0.0
		for range draws {
			top := 0
			for range c.ranks {
				n := 0
				for range c.held {
					if rng.Float64() < c.touched/float64(c.held) {
						n++
					}
				}
				top = max(top, n)
			}
			sum += float64(top)
		}
		want := sum / draws / c.touched
		if got := busiestDistinct(c.touched, float64(c.held), c.ranks); math.Abs(got/want-1) > 0.02 {
			t.Errorf("held %d, touched %v, %d ranks: %v, simulated %v", c.held, c.touched, c.ranks, got, want)
		}
	}
}

// One rank has no peer to wait for, a rank that reaches all its experts can reach no more, and the
// excess shrinks as a step grows.
func TestBusiestDistinctLimits(t *testing.T) {
	if got := busiestDistinct(5, 64, 1); got != 1 {
		t.Errorf("one rank: %v, want 1", got)
	}
	if got := busiestDistinct(64, 64, 8); got != 1 {
		t.Errorf("every expert reached: %v, want 1", got)
	}
	last := math.Inf(1)
	for _, touched := range []float64{0.5, 2, 8, 32, 60} {
		got := busiestDistinct(touched, 64, 8)
		if got < 1 || got >= last {
			t.Errorf("touched %v: %v after %v, want a fall towards 1", touched, got, last)
		}
		last = got
	}
}

// Issuing a forward that has no graph runs beside the device: a step pays only what the device does
// not cover, and a captured forward pays nothing.
func TestEagerIssueIsPaidOnlyBeyondTheDevice(t *testing.T) {
	d, err := load.Embedded()
	if err != nil {
		t.Fatal(err)
	}
	k := mustKernel(t, quantCase(t, d, "kimi-k2.5", "h200"))
	k.graphOther, k.captureTokens, k.issueEager = graphModeEager, 0, 100*time.Microsecond
	b := kernel.Batch{DecodeThreshold: 1, Reqs: []kernel.ReqShape{{Scheduled: 512, PromptLen: 512}}}
	issue := time.Duration(k.stepKernels(b)) * k.issueEager
	if issue <= 0 {
		t.Fatal("the step launches no kernel")
	}
	if got := k.eagerIssueHost(b, 0); got != issue {
		t.Errorf("idle device: %v, want all of %v", got, issue)
	}
	if got := k.eagerIssueHost(b, issue/4); got != issue-issue/4 {
		t.Errorf("a device busy for a quarter of it: %v, want %v", got, issue-issue/4)
	}
	if got := k.eagerIssueHost(b, 2*issue); got != 0 {
		t.Errorf("a device busy for longer: %v, want 0", got)
	}
	k.graphOther, k.captureTokens = graphModePiecewise, 1024
	if got := k.eagerIssueHost(b, 0); got != 0 {
		t.Errorf("a captured forward: %v, want 0", got)
	}

	// An engine that captures its decode graphs by batch size (plan.GraphByBatch) replays a graph for a decode
	// of as many requests as the largest, whatever each verifies, and issues a larger one kernel by kernel.
	k.graphDecode, k.graphOther, k.captureTokens, k.captureRequests, k.uniformDecodeWidth, k.issueEagerDecode = graphModeFull, graphModeEager, 2, 2, 4, k.issueEager/2
	decode := func(n int) kernel.Batch {
		b := kernel.Batch{DecodeThreshold: 4}
		for range n {
			b.Reqs = append(b.Reqs, kernel.ReqShape{Scheduled: 4, Computed: 512, PromptLen: 512})
		}
		return b
	}
	if got := k.eagerIssueHost(decode(2), 0); got != 0 {
		t.Errorf("two requests verifying eight tokens under a graph for two: %v, want 0", got)
	}
	if got, want := k.eagerIssueHost(decode(3), 0), time.Duration(k.stepKernels(decode(3)))*(k.issueEager/2); got != want {
		t.Errorf("three requests past a graph for two: %v, want %v", got, want)
	}
}
