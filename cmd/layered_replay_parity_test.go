package cmd

import (
	"fmt"
	"math"
	"path/filepath"
	"strconv"
	"testing"
)

// TestLayeredReplayOfARunsTraceIsTheRun is INV-13 for pools priced by the source-derived core (pricing: {core: layered}).
//
// GIVEN a vLLM and an SGLang pool that select it WHEN `blis run` exports its trace and `blis replay` replays it with the same
// flags and horizon THEN the replay's metrics, requests and breakdowns equal the run's, and so do its per-request rows.
func TestLayeredReplayOfARunsTraceIsTheRun(t *testing.T) {
	if testing.Short() {
		t.Skip("runs blis run and replay per scenario")
	}
	for _, dir := range []struct{ scenarios, scenario string }{
		{filepath.Join("..", "scripts", "bench", "scen"), "gpt-oss-tp2-layered.yaml"},
		{sglLayeredDir, "qwen3.5-fp8-h100-tp8-ep8-sglang.yaml"},
	} {
		t.Run(dir.scenario, func(t *testing.T) {
			t.Parallel()
			scenarios, err := filepath.Abs(dir.scenarios)
			if err != nil {
				t.Fatal(err)
			}
			common := []string{"--scenario", dir.scenario, "--scenarios", scenarios, "--seed", "7",
				"--horizon", strconv.FormatInt(math.MaxInt64, 10)}
			prefix := filepath.Join(t.TempDir(), "trace")
			runOut, stderr, err := runKernelCLI(t, append(append([]string{"run"}, common...),
				"--rate", "8", "--num-requests", "80", "--prefix-tokens", "256", "--trace-output", prefix)...)
			if err != nil {
				t.Fatalf("run: %v\n%s", err, lastLines(stderr, 3))
			}
			if completed := clusterMetricInt(t, runOut, "completed_requests"); completed <= 0 {
				t.Fatalf("parity would be vacuous: the run completed %d requests", completed)
			}
			replayOut, stderr, err := runKernelCLI(t, append(append([]string{"replay"}, common...),
				"--trace-header", prefix+".yaml", "--trace-data", prefix+".csv")...)
			if err != nil {
				t.Fatalf("replay: %v\n%s", err, lastLines(stderr, 3))
			}
			if a, b := inv13View(t, runOut), inv13View(t, replayOut); a != b {
				t.Errorf("INV-13: the replay differs from the run\n%s", firstDifferingLine(a, b))
			}
			if a, b := resultDoc(t, runOut)["request_rows"], resultDoc(t, replayOut)["request_rows"]; fmt.Sprint(a) != fmt.Sprint(b) {
				t.Errorf("INV-13: the replay's per-request rows differ from the run's")
			}
		})
	}
}
