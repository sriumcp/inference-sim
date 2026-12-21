package fastpath

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"testing"
)

func repoRoot(t *testing.T) string {
	t.Helper()
	_, self, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("no caller information")
	}
	return filepath.Dir(filepath.Dir(filepath.Dir(self)))
}

// TestCopyIsTheList holds the embedded copy to the list: the binary refuses by the list the gate
// checks.
func TestCopyIsTheList(t *testing.T) {
	src, err := os.ReadFile(filepath.Join(repoRoot(t), "testdata", "fastpath", "exemptions.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(src, embedded) {
		t.Fatal("internal/fastpath/exemptions.yaml is not a byte copy of testdata/fastpath/exemptions.yaml: copy it")
	}
	if _, err := Embedded(); err != nil {
		t.Fatal(err)
	}
}

// gateLoad is the short run every scenario gets: enough requests for steady decoding, and the
// speculative profile's selectors, which a drafting scenario needs stated.
var gateLoad = []string{"--rate", "20", "--num-requests", "40", "--speculative-thinking", "on", "--speculative-category", "coding"}

// scenarioFiles are the repository's scenario files: every YAML under testdata and
// examplescenarios that holds a Scenario document, by path from the root.
func scenarioFiles(t *testing.T, root string) []string {
	t.Helper()
	var out []string
	for _, dir := range []string{"testdata", "examplescenarios"} {
		err := filepath.WalkDir(filepath.Join(root, dir), func(p string, d os.DirEntry, err error) error {
			if err != nil || d.IsDir() || !strings.HasSuffix(p, ".yaml") {
				return err
			}
			b, err := os.ReadFile(p)
			if err != nil {
				return err
			}
			if bytes.HasPrefix(b, []byte("kind: Scenario\n")) || bytes.Contains(b, []byte("\nkind: Scenario\n")) {
				rel, _ := filepath.Rel(root, p)
				out = append(out, filepath.ToSlash(rel))
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	sort.Strings(out)
	return out
}

// fastPathOf is the fast-path block of a Result on stdout.
type fastPathOf struct {
	Runtime struct {
		FastPath *struct {
			DeltaSteps   int64            `json:"delta_steps"`
			FullSteps    int64            `json:"full_steps"`
			Events       int64            `json:"events"`
			WindowEvents int64            `json:"window_events"`
			Refusals     map[string]int64 `json:"refusals"`
		} `json:"fast_path"`
	} `json:"runtime"`
}

// runScenario runs one scenario short with bin, under the layered core when layered (the
// scenario's directory copied and the pricing block appended to its deployment), and returns its
// outcome.
func runScenario(t *testing.T, bin, root, rel string, layered bool) Outcome {
	o := Outcome{Scenario: rel}
	dir := filepath.Join(root, filepath.Dir(rel))
	if layered {
		o.Scenario += LayeredSuffix
		tmp, err := os.MkdirTemp("", "fastpath-layered")
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = os.RemoveAll(tmp) }()
		files, _ := filepath.Glob(filepath.Join(dir, "*.yaml"))
		for _, f := range files {
			b, err := os.ReadFile(f)
			if err != nil {
				t.Fatal(err)
			}
			if filepath.Base(f) == filepath.Base(rel) {
				if len(b) > 0 && b[len(b)-1] != '\n' {
					b = append(b, '\n')
				}
				b = append(b, "pricing:\n  core: layered\n"...)
			}
			if err := os.WriteFile(filepath.Join(tmp, filepath.Base(f)), b, 0o644); err != nil {
				t.Fatal(err)
			}
		}
		dir = tmp
	}
	return runArgs(t, bin, o.Scenario, append([]string{"run", "--scenario", filepath.Base(rel), "--scenarios", dir}, gateLoad...))
}

// runArgs runs `bin args...` and returns the run's outcome under name.
func runArgs(t *testing.T, bin, name string, args []string) Outcome {
	o := Outcome{Scenario: name}
	c := exec.Command(bin, args...)
	c.Dir = os.TempDir()
	var out, errb bytes.Buffer
	c.Stdout, c.Stderr = &out, &errb
	if err := c.Run(); err != nil {
		msg := errb.String()
		if i := strings.LastIndex(msg, "msg=\""); i >= 0 {
			msg = msg[i+5:]
		}
		o.StartErr = strings.TrimSpace(msg)
		if o.StartErr == "" {
			o.StartErr = err.Error()
		}
		return o
	}
	var r fastPathOf
	if err := json.Unmarshal(out.Bytes(), &r); err != nil || r.Runtime.FastPath == nil {
		t.Errorf("%s: the Result states no runtime.fast_path (%v)", o.Scenario, err)
		return o
	}
	fp := r.Runtime.FastPath
	o.DeltaSteps, o.FullSteps, o.Refusals = fp.DeltaSteps, fp.FullSteps, fp.Refusals
	if fp.Events > 0 {
		o.WindowShare = float64(fp.WindowEvents) / float64(fp.Events)
	}
	return o
}

// TestEveryScenarioRunsFastOrIsListed is the fast-path coverage gate. GIVEN every scenario of the
// repository, run short with the standard core and again under the layered core, WHEN each run's
// fast-path report is read, THEN each takes the delta path with macro windows over the floor, or
// leaves it only for a reason testdata/fastpath/exemptions.yaml lists for it (List.Check: no new
// reason, no stale entry, no silent fallback, no layered scenario exempt). A layered variant the
// core refuses at startup is not a layered scenario and is not held. It prints the coverage table.
func TestEveryScenarioRunsFastOrIsListed(t *testing.T) {
	if testing.Short() {
		t.Skip("runs every scenario of the repository twice")
	}
	root := repoRoot(t)
	list, err := Parse(mustRead(t, filepath.Join(root, "testdata", "fastpath", "exemptions.yaml")))
	if err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(t.TempDir(), "blis")
	build := exec.Command("go", "build", "-o", bin, ".")
	build.Dir = root
	if b, err := build.CombinedOutput(); err != nil {
		t.Fatalf("go build: %v\n%s", err, b)
	}
	files := scenarioFiles(t, root)
	if len(files) < 100 {
		t.Fatalf("found %d scenarios; the gate expects the repository's hundreds", len(files))
	}
	type job struct {
		rel     string
		layered bool
	}
	jobs := make(chan job)
	var mu sync.Mutex
	var std, lay []Outcome
	var wg sync.WaitGroup
	for range max(runtime.NumCPU()-2, 1) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := range jobs {
				o := runScenario(t, bin, root, j.rel, j.layered)
				mu.Lock()
				if j.layered {
					lay = append(lay, o)
				} else {
					std = append(std, o)
				}
				mu.Unlock()
			}
		}()
	}
	for _, f := range files {
		jobs <- job{f, false}
		jobs <- job{f, true}
	}
	close(jobs)
	wg.Wait()
	outcomes := std
	layeredRan := 0
	for _, o := range lay {
		if o.StartErr == "" {
			outcomes = append(outcomes, o)
			layeredRan++
		}
	}
	t.Log(coverageTable(list, std, lay))
	if layeredRan == 0 {
		t.Error("no scenario ran under the layered core: the layered sweep checked nothing")
	}
	for _, p := range list.Check(outcomes) {
		t.Error(p)
	}
}

func mustRead(t *testing.T, p string) []byte {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// coverageTable is the gate's report: scenarios run, the share on the fast path, the exempt ones
// by reason.
func coverageTable(l *List, std, lay []Outcome) string {
	var b strings.Builder
	count := func(os []Outcome) (ran, fast int) {
		for _, o := range os {
			if o.StartErr != "" {
				continue
			}
			ran++
			if len(o.Refusals) == 0 && o.FullSteps == 0 && o.WindowShare >= l.WindowFloor {
				fast++
			}
		}
		return
	}
	r, f := count(std)
	fmt.Fprintf(&b, "\nfast-path coverage: %d scenarios, %d run, %d fast (%.1f%%)\n", len(std), r, f, 100*float64(f)/float64(max(r, 1)))
	r, f = count(lay)
	fmt.Fprintf(&b, "layered core: %d run, %d fast\n", r, f)
	by := map[string]int{}
	for _, o := range std {
		for why := range o.Refusals {
			by[why]++
		}
	}
	keys := make([]string, 0, len(by))
	for k := range by {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		fmt.Fprintf(&b, "  %4d  %s\n", by[k], k)
	}
	return b.String()
}
