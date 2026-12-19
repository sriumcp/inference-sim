package bytegate

import (
	"encoding/json"
	"math"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/inference-sim/inference-sim/internal/substratedata"
)

// replayPairSections are the Result members a replay of a run's trace must reproduce byte for
// byte (INV-13): the measured figures and the per-request rows.
var replayPairSections = []string{"metrics", "requests", "breakdowns", "goodput", "window", "request_rows"}

// workloadFlags are the run arguments that generate the workload; a replay takes its workload
// from the trace instead, so the pair drops them (with their values) from the replay.
var workloadFlags = map[string]bool{"--rate": true, "--num-requests": true, "--prefix-tokens": true}

// TestByteGateReplayPairs is INV-13 held by the gate (inference-sim#3167).
//
// GIVEN each run of replay-pairs.txt,
// WHEN it exports its trace (at a stated horizon) and `blis replay` replays the trace with the
// run's arguments less the workload's,
// THEN each of replayPairSections in the replay's Result is byte-identical to the run's.
func TestByteGateReplayPairs(t *testing.T) {
	if testing.Short() {
		t.Skip("builds and runs the blis binary")
	}
	root := repoRoot(t)
	gate := filepath.Join(root, "testdata", "bytegate")
	pairs, err := readCases(filepath.Join(gate, "replay-pairs.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if len(pairs) == 0 {
		t.Fatal("replay-pairs.txt holds no pair")
	}
	catalog, registry := substratedata.MustCatalog(), substratedata.MustRegistry()
	bin := buildBlis(t, root)
	horizon := strconv.FormatInt(math.MaxInt64, 10)
	data := []string{"--scenarios", filepath.Join(gate, "scenarios"), "--catalog", catalog, "--registry", registry,
		"--horizon", horizon}
	for _, c := range pairs {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			if c.refused || len(c.args) == 0 || c.args[0] != "run" {
				t.Fatalf("a pair is a `run` invocation, got %v", c.args)
			}
			prefix := filepath.Join(t.TempDir(), c.name)
			runOut := runBlis(t, bin, "1", append(append(append([]string{}, c.args...), data...), "--trace-output", prefix)...)
			replay := []string{"replay", "--trace-header", prefix + ".yaml", "--trace-data", prefix + ".csv"}
			for i := 1; i < len(c.args); i++ {
				if workloadFlags[c.args[i]] {
					i++
					continue
				}
				replay = append(replay, c.args[i])
			}
			replayOut := runBlis(t, bin, "1", append(replay, data...)...)
			run, rep := sectionsOf(t, runOut), sectionsOf(t, replayOut)
			if string(run["requests"]) == "" || string(run["request_rows"]) == "" {
				t.Fatal("the run's Result has no requests: the pair would be vacuous")
			}
			for _, s := range replayPairSections {
				if string(run[s]) != string(rep[s]) {
					t.Errorf("INV-13: the replay's %s differs from the run's at byte %d", s, firstDiff(run[s], rep[s]))
				}
			}
		})
	}
}

// sectionsOf is a Result's top-level members, each as the bytes the Result wrote.
func sectionsOf(t *testing.T, out []byte) map[string]json.RawMessage {
	t.Helper()
	var doc map[string]json.RawMessage
	if err := json.Unmarshal(out, &doc); err != nil {
		t.Fatal(err)
	}
	return doc
}
