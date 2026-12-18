package latencykernel

import (
	"math/rand"
	"reflect"
	"testing"

	"github.com/inference-sim/inference-sim/substrate/contracts/kernel"
	"github.com/inference-sim/inference-sim/substrate/load"
)

// TestPooledShapesPriceAsFreshOnes is the differential test for the step shape's scratch pool:
// on random batches (mixed prefill and decode, speculative rows, varied contexts and sizes) over
// dense, sliding-window and sparse-attention models, the pooled path prices every step exactly
// as the reference path, which allocates each shape (freshShapes). The batches are priced in
// one interleaved sequence so a shape that kept a slice from an earlier step would show.
func TestPooledShapesPriceAsFreshOnes(t *testing.T) {
	d, err := load.Embedded()
	if err != nil {
		t.Fatal(err)
	}
	models := []string{"llama-3.1-8b-instruct", "minimax-m3", "deepseek-v4.1-flash", "gpt-oss-120b"}
	tested := 0
	for _, m := range models {
		cases := perturbationScenarios(t, d, m)
		if len(cases) == 0 {
			t.Fatalf("no scenario builds for %s", m)
		}
		for ci, c := range []perturbationCase{cases[0], cases[len(cases)/2]} {
			k := mustKernel(t, c.in)
			rng := rand.New(rand.NewSource(int64(len(m)*100 + ci)))
			batches := make([]kernel.Batch, 60)
			for i := range batches {
				n := 1 + rng.Intn(300)
				if i%7 == 0 {
					n = 1 + rng.Intn(3)
				}
				reqs := make([]kernel.ReqShape, n)
				for j := range reqs {
					switch rng.Intn(4) {
					case 0: // prefill chunk
						sched := 1 + rng.Intn(4096)
						comp := rng.Intn(16384)
						reqs[j] = kernel.ReqShape{Scheduled: sched, Computed: comp, PromptLen: comp + sched}
					case 1: // speculative verify
						comp := 1 + rng.Intn(65536)
						reqs[j] = kernel.ReqShape{Scheduled: 1 + rng.Intn(5), Computed: comp, PromptLen: comp / 2}
					default: // decode
						comp := 1 + rng.Intn(131072)
						reqs[j] = kernel.ReqShape{Scheduled: 1, Computed: comp, PromptLen: 1 + comp/3}
					}
				}
				batches[i] = kernel.Batch{DecodeThreshold: 1 + rng.Intn(4), Reqs: reqs}
			}
			price := func(fresh bool) []kernel.StepEstimate {
				freshShapes = fresh
				defer func() { freshShapes = false }()
				out := make([]kernel.StepEstimate, len(batches))
				for i, b := range batches {
					out[i] = k.StepTime(b)
				}
				return out
			}
			want, got := price(true), price(false)
			for i := range want {
				if !reflect.DeepEqual(got[i], want[i]) {
					t.Fatalf("%s case %d batch %d (%d reqs): pooled %+v, fresh %+v", c.label, ci, i,
						len(batches[i].Reqs), got[i], want[i])
				}
			}
			tested++
		}
	}
	if tested == 0 {
		t.Fatal("no case priced")
	}
}
