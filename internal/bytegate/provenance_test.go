package bytegate

// The provenance guard (rule R10): the standard pricing core must score as it does upstream, except
// where an approved port-fidelity fix, tracked by a GitHub issue, says otherwise. The goldens cannot
// hold that alone, since a branch regenerates them with -update and so compares only with itself.
// This test compares every byte-gate case with a blis built at the upstream base,
// `git merge-base origin/main HEAD`, and passes only if the cases that differ are exactly the cases
// testdata/bytegate/approved_drift.yaml lists, each with the issue numbers that explain it.
//
// It builds a second binary in a temporary git worktree, so it is off unless asked for:
//
//	BYTEGATE_PROVENANCE=1 go test -count=1 -timeout 20m ./internal/bytegate -run TestStandardCoreMatchesTheUpstreamBase
//
// BYTEGATE_BASE names another base (any commit of the local repository); no network is used.
// Both binaries read the catalog and registry embedded in them, since the base's own data is part of
// what it prices; the Result members runtime, revisions and data (which name the build and the data
// hash, not a price) are left out of the comparison.

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// driftFile is testdata/bytegate/approved_drift.yaml.
type driftFile struct {
	Drift []driftEntry `yaml:"drift"`
}

type driftEntry struct {
	Case   string `yaml:"case"`
	Issues []int  `yaml:"issues"`
	Why    string `yaml:"why"`
}

func readDrift(path string) (map[string]driftEntry, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var f driftFile
	dec := yaml.NewDecoder(bytes.NewReader(b))
	dec.KnownFields(true)
	if err := dec.Decode(&f); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	out := map[string]driftEntry{}
	for _, e := range f.Drift {
		if e.Case == "" || len(e.Issues) == 0 || strings.TrimSpace(e.Why) == "" {
			return nil, fmt.Errorf("%s: an entry needs a case, at least one issue number and a reason: %+v", path, e)
		}
		for _, n := range e.Issues {
			if n <= 0 {
				return nil, fmt.Errorf("%s: case %s names issue %d", path, e.Case, n)
			}
		}
		if _, dup := out[e.Case]; dup {
			return nil, fmt.Errorf("%s: case %s is listed twice", path, e.Case)
		}
		out[e.Case] = e
	}
	return out, nil
}

func TestReadDriftRefusesAnEntryWithoutAnIssue(t *testing.T) {
	p := filepath.Join(t.TempDir(), "d.yaml")
	if err := os.WriteFile(p, []byte("drift:\n  - {case: a, issues: [], why: x}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := readDrift(p); err == nil {
		t.Fatal("an entry with no issue number must be refused")
	}
	if err := os.WriteFile(p, []byte("drift:\n  - {case: a, issues: [12], why: x}\n  - {case: a, issues: [13], why: y}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := readDrift(p); err == nil {
		t.Fatal("a case listed twice must be refused")
	}
}

func TestApprovedDriftFileIsWellFormed(t *testing.T) {
	root := repoRoot(t)
	gate := filepath.Join(root, "testdata", "bytegate")
	drift, err := readDrift(filepath.Join(gate, "approved_drift.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	cases, err := readCases(filepath.Join(gate, "cases.txt"))
	if err != nil {
		t.Fatal(err)
	}
	known := map[string]bool{}
	for _, c := range cases {
		known[c.name] = true
	}
	for name := range drift {
		if !known[name] {
			t.Errorf("approved_drift.yaml lists %q, which is no case in cases.txt", name)
		}
	}
}

func gitOut(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, out)
	}
	return strings.TrimSpace(string(out))
}

// outcome is what one binary gives for a case: its Result without the build-naming members, or the
// text of its refusal, or the error that stopped it.
func outcome(bin, gate string, c gateCase) string {
	args := append(append([]string{}, c.args...), "--scenarios", filepath.Join(gate, "scenarios"))
	cmd := exec.Command(bin, args...)
	cmd.Dir, _ = os.MkdirTemp("", "bytegate-prov")
	defer func() { _ = os.RemoveAll(cmd.Dir) }()
	cmd.Env = []string{"GOMAXPROCS=1", "HOME=" + cmd.Dir, "PATH=" + os.Getenv("PATH")}
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		if m := fatalMessage.FindStringSubmatch(stderr.String()); m != nil {
			return "refused: " + m[1]
		}
		return "failed: " + tail(stderr.String())
	}
	got, err := withoutMembers(stdout.Bytes(), map[string]bool{"runtime": true, "revisions": true, "data": true})
	if err != nil {
		return "unreadable: " + err.Error()
	}
	return string(got)
}

func TestStandardCoreMatchesTheUpstreamBase(t *testing.T) {
	if os.Getenv("BYTEGATE_PROVENANCE") == "" {
		t.Skip("builds the upstream base in a temporary worktree; set BYTEGATE_PROVENANCE=1 (see the file's comment)")
	}
	root := repoRoot(t)
	gate := filepath.Join(root, "testdata", "bytegate")
	cases, err := readCases(filepath.Join(gate, "cases.txt"))
	if err != nil {
		t.Fatal(err)
	}
	drift, err := readDrift(filepath.Join(gate, "approved_drift.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	base := os.Getenv("BYTEGATE_BASE")
	if base == "" {
		base = gitOut(t, root, "merge-base", "origin/main", "HEAD")
	}
	base = gitOut(t, root, "rev-parse", base)

	wt := filepath.Join(t.TempDir(), "base")
	gitOut(t, root, "worktree", "add", "--detach", wt, base)
	t.Cleanup(func() {
		cmd := exec.Command("git", "worktree", "remove", "--force", wt)
		cmd.Dir = root
		_ = cmd.Run()
	})
	baseBin := filepath.Join(t.TempDir(), "blis-base")
	build := exec.Command("go", "build", "-buildvcs=false", "-trimpath", "-o", baseBin, ".")
	build.Dir = wt
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("building the base %s: %v\n%s", base, err, out)
	}
	headBin := buildBlis(t, root)

	type result struct{ name, base, head string }
	results := make([]result, len(cases))
	done := make(chan int)
	sem := make(chan struct{}, 4)
	for i, c := range cases {
		go func() {
			sem <- struct{}{}
			results[i] = result{c.name, outcome(baseBin, gate, c), outcome(headBin, gate, c)}
			<-sem
			done <- i
		}()
	}
	for range cases {
		<-done
	}

	differ := map[string]bool{}
	for _, r := range results {
		if r.base != r.head {
			differ[r.name] = true
		}
	}
	var unexplained, stale []string
	for name := range differ {
		if _, ok := drift[name]; !ok {
			unexplained = append(unexplained, name)
		}
	}
	for name := range drift {
		if !differ[name] {
			stale = append(stale, name)
		}
	}
	sort.Strings(unexplained)
	sort.Strings(stale)
	if len(unexplained) > 0 {
		t.Errorf("these cases score differently from the upstream base %s and no approved issue explains them: %v.\n"+
			"Rule R10: the standard core changes only through an approved port-fidelity fix. Find the commit "+
			"(git bisect over the case), open or cite its issue, and list case, issues and reason in "+
			"testdata/bytegate/approved_drift.yaml; or revert the change.", base[:9], unexplained)
	}
	if len(stale) > 0 {
		t.Errorf("approved_drift.yaml lists cases that now match the base %s: %v; delete the entries", base[:9], stale)
	}
	t.Logf("base %s: %d of %d cases differ", base[:9], len(differ), len(cases))
}
