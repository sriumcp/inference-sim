package cmd

import (
	"fmt"
	"math"
	"math/rand"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// sglangParityDeployment is an SGLang deployment a parity draw runs: its scenario (from the
// byte gate's fixed copies) and the flags that shape it, which the run and the replay both take.
type sglangParityDeployment struct {
	name     string
	scenario string
	shape    []string
}

// sglangParityDeployments cover SGLang's paths a replay must reproduce: one instance at
// SGLang's default page of 1 (the radix cache matches single tokens), several instances behind
// the router, a disaggregated pair, data-parallel attention, and EAGLE speculation. A host KV
// tier is not among them: SGLang refuses it at this release (the byte gate's
// sglang-offload-refused case holds the refusal), so it has no run to replay.
var sglangParityDeployments = []sglangParityDeployment{
	{"single", "sglang-llama-default.yaml", nil},
	{"cluster", "sglang-llama-default.yaml", []string{"--num-instances", "3"}},
	{"pd", "sglang-llama-pd.yaml", []string{"--num-instances", "2", "--prefill-instances", "1", "--decode-instances", "1"}},
	{"dp-attention", "sglang-dsr1-h200-dpattn.yaml", nil},
	{"eagle", "sglang-glm-eagle.yaml", []string{"--speculative-thinking", "on", "--speculative-category", "coding"}},
}

// TestSGLangReplayOfARunsTraceIsTheRun is INV-13 for SGLang, as a property (#3167).
//
// GIVEN a random SGLang deployment (single instance, cluster, P/D, DP attention, EAGLE) and a
// random open-loop workload (rate, request count, seed, and a shared prefix or none),
// WHEN `blis run` exports its trace and `blis replay` replays it with the same flags and horizon,
// THEN the replay's INV-13 sections (metrics, requests, breakdowns, goodput, window, frame,
// reports) equal the run's, and so do its per-request rows.
//
// The draws include, on purpose, the case that found #3167: a replay that drew its own token
// IDs served prompts of the run's lengths but other IDs, and SGLang's page-1 radix cache
// matched a first token of one where the run matched none.
func TestSGLangReplayOfARunsTraceIsTheRun(t *testing.T) {
	if testing.Short() {
		t.Skip("runs blis run and replay per draw")
	}
	scenarios, err := filepath.Abs(filepath.Join("..", "testdata", "bytegate", "scenarios"))
	if err != nil {
		t.Fatal(err)
	}
	horizon := strconv.FormatInt(math.MaxInt64, 10)
	rng := rand.New(rand.NewSource(3167))
	type draw struct {
		dep               sglangParityDeployment
		rate, n, seed, pf int
	}
	// The pinned draw: the deployment, rate, size and seed #3167 was reported on.
	draws := []draw{{sglangParityDeployments[0], 10, 200, 42, 0}}
	for i := 0; i < 4*len(sglangParityDeployments); i++ {
		d := draw{dep: sglangParityDeployments[i%len(sglangParityDeployments)],
			rate: 4 + rng.Intn(28), n: 60 + rng.Intn(140), seed: 1 + rng.Intn(1000)}
		if rng.Intn(3) == 0 {
			d.pf = 64 << rng.Intn(4)
		}
		draws = append(draws, d)
	}
	for _, d := range draws {
		t.Run(fmt.Sprintf("%s-r%d-n%d-s%d-p%d", d.dep.name, d.rate, d.n, d.seed, d.pf), func(t *testing.T) {
			t.Parallel()
			common := append([]string{"--scenario", d.dep.scenario, "--scenarios", scenarios,
				"--seed", strconv.Itoa(d.seed), "--horizon", horizon}, d.dep.shape...)
			prefix := filepath.Join(t.TempDir(), "trace")
			run := append(append([]string{"run"}, common...), "--rate", strconv.Itoa(d.rate),
				"--num-requests", strconv.Itoa(d.n), "--trace-output", prefix)
			if d.pf > 0 {
				run = append(run, "--prefix-tokens", strconv.Itoa(d.pf))
			}
			runOut, stderr, err := runKernelCLI(t, run...)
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

// firstDifferingLine names the first line at which two documents differ, with both versions.
func firstDifferingLine(a, b string) string {
	la, lb := strings.Split(a, "\n"), strings.Split(b, "\n")
	for i := 0; i < len(la) && i < len(lb); i++ {
		if la[i] != lb[i] {
			return fmt.Sprintf("line %d\n--- run\n%s\n--- replay\n%s", i+1, la[i], lb[i])
		}
	}
	return fmt.Sprintf("one is a prefix of the other (%d and %d lines)", len(la), len(lb))
}
