package llmd

import (
	"bytes"
	"fmt"
	"math"
	"math/rand"
	"net/http"
	"strings"
	"testing"

	"github.com/inference-sim/inference-sim/sim"
)

// fmtCoreSeries is the fmt rendering appendCoreSeries replaced, kept as its reference.
func fmtCoreSeries(ems []sim.EngineMetrics, model string) []byte {
	var b bytes.Buffer
	series := func(kind, name string, v func(sim.EngineMetrics) any) {
		fmt.Fprintf(&b, "# TYPE %s %s\n", name, kind)
		for k, e := range ems {
			if len(ems) == 1 {
				fmt.Fprintf(&b, "%s{model_name=%q} %v\n", name, model, v(e))
			} else {
				fmt.Fprintf(&b, "%s{engine=\"%d\",model_name=%q} %v\n", name, k, model, v(e))
			}
		}
	}
	series("gauge", "vllm:num_requests_waiting", func(e sim.EngineMetrics) any { return e.Waiting })
	series("gauge", "vllm:num_requests_running", func(e sim.EngineMetrics) any { return e.Running })
	series("gauge", "vllm:kv_cache_usage_perc", func(e sim.EngineMetrics) any { return e.KVUsage })
	series("counter", "vllm:num_preemptions_total", func(e sim.EngineMetrics) any { return e.Preemptions })
	return b.Bytes()
}

func fmtPublicationKey(ems []sim.EngineMetrics) string {
	var b strings.Builder
	for _, e := range ems {
		fmt.Fprintf(&b, "%d@%d;", e.Seq, e.PublishedAt)
	}
	return b.String()
}

// TestCoreSeries_MatchesFmt: the strconv rendering of the published series and of the cache key
// is byte-for-byte fmt's, over random and edge-case values, one engine and several.
func TestCoreSeries_MatchesFmt(t *testing.T) {
	rng := rand.New(rand.NewSource(7))
	floats := []float64{0, 1, math.Copysign(0, -1), 0.5, 1e-7, 0.1 + 0.2, 1e21, 123456789.125, math.SmallestNonzeroFloat64,
		math.MaxFloat64, math.Inf(1), math.Inf(-1), math.NaN(), 2.0 / 3}
	models := []string{"m", "meta-llama/Llama-3.1-70B", `we"ird\name`, "ünï\tcode", ""}
	for trial := 0; trial < 2000; trial++ {
		ems := make([]sim.EngineMetrics, 1+rng.Intn(4))
		for i := range ems {
			kv := rng.Float64()
			if rng.Intn(3) == 0 {
				kv = floats[rng.Intn(len(floats))]
			}
			ems[i] = sim.EngineMetrics{
				PublishedAt: rng.Int63() - rng.Int63(), Seq: rng.Uint64(),
				Waiting: rng.Intn(1 << 20), Running: rng.Intn(1<<20) - 5, KVUsage: kv,
				Preemptions: rng.Int63() - rng.Int63(),
			}
		}
		model := models[rng.Intn(len(models))]
		if got, want := appendCoreSeries(nil, ems, model), fmtCoreSeries(ems, model); !bytes.Equal(got, want) {
			t.Fatalf("trial %d: series\n%s\nwant\n%s", trial, got, want)
		}
		if got, want := publicationKey(ems), fmtPublicationKey(ems); got != want {
			t.Fatalf("trial %d: key %q, want %q", trial, got, want)
		}
	}
	for _, code := range []int{200, 403, 404, 501, 503} {
		if got, want := respond(nil, code, "text/plain", nil).Status, fmt.Sprintf("%d %s", code, http.StatusText(code)); got != want {
			t.Fatalf("status %q, want %q", got, want)
		}
	}
}
