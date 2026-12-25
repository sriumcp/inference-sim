package speedguard

import (
	"flag"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"testing"

	"gopkg.in/yaml.v3"
)

var (
	update = flag.Bool("update", false, "record the measured work as the new limits; a limit rises only with -reason")
	reason = flag.String("reason", "", "with -update: why these runs must do more work")
)

const header = `# How much work each representative run may do, on BLIS and on Tripod (internal/speedguard).
#
# statements: Go statements of this module the run executes. objects, bytes: what it asks of the
# memory allocator. start is a run of one request; serve is the full run less that start.
# The numbers are counts, so they are the same on every machine.
#
# Do not edit the limits by hand:
#   go test ./internal/speedguard                                       # check
#   go test ./internal/speedguard -update                               # record less work, or a new case
#   go test ./internal/speedguard -update -reason "why it costs more"   # raise a limit
# A run that does less work than its limit fails too, so that a gain is recorded and kept.

`

func repoRoot(t *testing.T) string {
	t.Helper()
	_, self, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("no caller information")
	}
	return filepath.Dir(filepath.Dir(filepath.Dir(self)))
}

// measureAll measures the cases on as many processors as the machine has. Counts do not depend on
// what else runs.
func measureAll(t *testing.T, bin, root string, cases []Case) (map[string]Limit, map[string]Profile) {
	t.Helper()
	scratch := t.TempDir()
	work, where := map[string]Limit{}, map[string]Profile{}
	var mu sync.Mutex
	var wg sync.WaitGroup
	next := make(chan Case)
	for range runtime.NumCPU() {
		wg.Go(func() {
			for c := range next {
				l, p, err := c.Measure(bin, root, scratch)
				mu.Lock()
				if err != nil {
					t.Error(err)
				} else {
					work[c.Name], where[c.Name] = l, p
				}
				mu.Unlock()
			}
		})
	}
	for _, c := range cases {
		next <- c
	}
	close(next)
	wg.Wait()
	if t.Failed() {
		t.FailNow()
	}
	return work, where
}

// TestRunsDoNoMoreWorkThanTheirLimits is the speed guard. GIVEN the representative runs on BLIS
// and on Tripod, WHEN each is run and its work counted, THEN none does more than its committed
// limit, and none does so much less that a gain would go unrecorded.
func TestRunsDoNoMoreWorkThanTheirLimits(t *testing.T) {
	if testing.Short() {
		t.Skip("builds the counting binary and runs every case")
	}
	root := repoRoot(t)
	path := filepath.Join(root, "testdata", "speedguard", "limits.yaml")
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	f, err := Parse(b)
	if err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(t.TempDir(), "blis")
	if err := Build(root, bin); err != nil {
		t.Fatal(err)
	}
	got, where := measureAll(t, bin, root, Cases())
	if *update {
		if err := f.Update(got, *reason); err != nil {
			t.Fatal(err)
		}
		out, err := yaml.Marshal(f)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, append([]byte(header), out...), 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	// Equal runs do equal work: without this a limit would hold only the luck of one run.
	for _, c := range Cases() {
		if c.Name != "minimax-vllm-mixed/tripod" && c.Name != "gpt-oss-vllm-mixed/blis" {
			continue
		}
		again, _, err := c.Measure(bin, root, t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		if a, b := again.Serve.Statements, got[c.Name].Serve.Statements; max(a, b)-min(a, b) > b/10000 {
			t.Errorf("%s: two equal runs execute %d and %d statements", c.Name, b, a)
		}
	}
	moves, err := f.Check(got)
	if err != nil {
		t.Error(err)
	}
	shown := map[string]bool{}
	for _, m := range moves {
		if !m.More() {
			t.Errorf("%s\n  Record the gain: go test ./internal/speedguard -update", m)
			continue
		}
		t.Errorf("%s\n  Make it cheaper. If the work is needed: go test ./internal/speedguard -update -reason \"...\"", m)
		if !shown[m.Case] {
			shown[m.Case] = true
			t.Logf("%s executes most of its statements in:\n%s", m.Case, where[m.Case].Top(8))
		}
	}
}

// TestTheGuardSeesASlowerBuild is the guard's own check on a real slowdown. GIVEN a build of the
// same source that gives the same answers without its price tables (the blis_nomemo tag), WHEN its
// work is counted, THEN the guard reports more serving work on both simulators.
func TestTheGuardSeesASlowerBuild(t *testing.T) {
	if testing.Short() {
		t.Skip("builds a second counting binary")
	}
	root := repoRoot(t)
	b, err := os.ReadFile(filepath.Join(root, "testdata", "speedguard", "limits.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	f, err := Parse(b)
	if err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(t.TempDir(), "blis")
	if err := Build(root, bin, "-tags=blis_nomemo"); err != nil {
		t.Fatal(err)
	}
	var cases []Case
	for _, c := range Cases() {
		if c.Name == "gpt-oss-vllm-mixed/tripod" || c.Name == "deepseek-v4.1-flash-vllm-drafts-offload/blis" {
			cases = append(cases, c)
		}
	}
	if len(cases) != 2 {
		t.Fatalf("the slow build is checked on %d cases, want one per simulator", len(cases))
	}
	got, _ := measureAll(t, bin, root, cases)
	moves, _ := f.Check(got)
	slower := map[string]bool{}
	for _, m := range moves {
		if m.More() && m.Phase == "serve" {
			slower[m.Case] = true
		}
	}
	for _, c := range cases {
		if !slower[c.Name] {
			t.Errorf("%s without its price tables passes the guard: %+v against %+v", c.Name, got[c.Name], f.Limits[c.Name])
		}
	}
}
