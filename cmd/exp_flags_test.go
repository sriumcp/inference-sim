package cmd

// Behavioral contract for the EXPERIMENTAL options (exp_flags.go):
//
//	E1 — absent, the Result carries no exp.* input and the diagnostic outputs
//	     (--exp-gaps-file, --exp-step-ir-init) change no Result byte outside runtime.
//	E2 — --exp-step-ir prices the run from the IR and records the IR's file name, sha256 and
//	     version in input.resolved, source the flag.
//	E3 — an IR lowered for another deployment is refused naming the flag.

import (
	"bufio"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const expScenario = "gpt-oss-120b-h200-fp4-vllm-tp4.yaml"

// expRun runs a small closed-loop run whose every step stays inside the fixture IR's bounds
// (mnbt 2048, mns 256): two requests in flight, prompts of at most 900 tokens.
func expRun(t *testing.T, extra ...string) (stdout, stderr string, err error) {
	t.Helper()
	args := append([]string{"run", "--scenario", expScenario, "--seed", "5", "--num-requests", "6",
		"--concurrency", "2", "--prompt-tokens", "400", "--prompt-tokens-stdev", "100", "--prompt-tokens-max", "900",
		"--output-tokens", "40", "--output-tokens-stdev", "10", "--output-tokens-max", "80"}, extra...)
	return runKernelCLI(t, args...)
}

func expResolved(t *testing.T, stdout string) map[string]map[string]any {
	t.Helper()
	var doc struct {
		Input struct {
			Resolved []map[string]any `json:"resolved"`
		} `json:"input"`
	}
	if err := json.Unmarshal([]byte(stdout), &doc); err != nil {
		t.Fatal(err)
	}
	out := map[string]map[string]any{}
	for _, r := range doc.Input.Resolved {
		if f, _ := r["field"].(string); strings.HasPrefix(f, "exp.") {
			out[f] = r
		}
	}
	return out
}

func TestExpFlags_AbsentAndDiagnosticChangeNoResultByte(t *testing.T) {
	plain, stderr, err := expRun(t)
	if err != nil {
		t.Fatalf("run: %v\n%s", err, stderr)
	}
	if !completedIs(plain, 6) {
		t.Fatalf("the run did not complete its 6 requests:\n%s", plain)
	}
	if got := expResolved(t, plain); len(got) != 0 {
		t.Errorf("a run without the experimental options records %v", got)
	}
	dir := t.TempDir()
	gaps, initFile := filepath.Join(dir, "gaps.jsonl"), filepath.Join(dir, "init.jsonl")
	diag, stderr, err := expRun(t, "--exp-gaps-file", gaps, "--exp-step-ir-init", initFile)
	if err != nil {
		t.Fatalf("run with diagnostics: %v\n%s", err, stderr)
	}
	if withoutRuntime(t, diag) != withoutRuntime(t, plain) {
		t.Errorf("the diagnostic options changed the Result outside runtime")
	}
	if n := countLines(t, gaps); n != 6 {
		t.Errorf("--exp-gaps-file holds %d lines, want one per completed request (6)", n)
	}
	if n := countLines(t, initFile); n < 1 {
		t.Errorf("--exp-step-ir-init wrote no init document")
	}
}

func TestExpFlags_StepIRIsRecordedAndChecked(t *testing.T) {
	dir := t.TempDir()
	initFile := filepath.Join(dir, "init.jsonl")
	if _, stderr, err := expRun(t, "--exp-step-ir-init", initFile); err != nil {
		t.Fatalf("init capture: %v\n%s", err, stderr)
	}
	var first struct {
		Init json.RawMessage `json:"init"`
	}
	if err := json.Unmarshal([]byte(firstLine(t, initFile)), &first); err != nil || len(first.Init) == 0 {
		t.Fatalf("init document: %v", err)
	}
	fixture := filepath.Join("..", "engines", "vllm", "vllmengine", "expstep", "testdata", "fixture_ir.json")
	raw, err := os.ReadFile(fixture)
	if err != nil {
		t.Fatal(err)
	}
	var ir map[string]json.RawMessage
	if err := json.Unmarshal(raw, &ir); err != nil {
		t.Fatal(err)
	}

	// E3: the fixture as lowered (a synthetic deployment) does not describe this run.
	_, stderr, err := expRun(t, "--exp-step-ir", fixture)
	if err == nil || !strings.Contains(stderr, "exp-step-ir") {
		t.Errorf("an IR for another deployment was not refused naming the flag (err %v):\n%s", err, stderr)
	}

	// E2: the same tables, stated for this run's deployment.
	ir["init"] = first.Init
	body, err := json.Marshal(ir)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "this.ir.json")
	if err := os.WriteFile(path, body, 0o644); err != nil {
		t.Fatal(err)
	}
	withIR, stderr, err := expRun(t, "--exp-step-ir", path)
	if err != nil {
		t.Fatalf("run with the IR: %v\n%s", err, stderr)
	}
	if !completedIs(withIR, 6) {
		t.Fatalf("the IR run did not complete its 6 requests:\n%s", withIR)
	}
	sum := sha256.Sum256(body)
	want := map[string]string{"exp.step_ir.file": "this.ir.json", "exp.step_ir.sha256": hex.EncodeToString(sum[:]), "exp.step_ir.version": "2"}
	got := expResolved(t, withIR)
	for f, v := range want {
		r, ok := got[f]
		if !ok {
			t.Errorf("input.resolved has no %s", f)
			continue
		}
		if r["value"] != v {
			t.Errorf("%s = %v, want %s", f, r["value"], v)
		}
		if src, _ := json.Marshal(r["source"]); !strings.Contains(string(src), `"exp-step-ir"`) {
			t.Errorf("%s source is %s, want the flag exp-step-ir", f, src)
		}
	}
	plain, _, err := expRun(t)
	if err != nil {
		t.Fatal(err)
	}
	if a, b := metricsOf(t, withIR), metricsOf(t, plain); a == "" || a == b {
		t.Errorf("the IR run's metrics equal the kernel run's (or is absent): the IR priced nothing")
	}
}

func metricsOf(t *testing.T, stdout string) string {
	t.Helper()
	var doc map[string]json.RawMessage
	if err := json.Unmarshal([]byte(stdout), &doc); err != nil {
		t.Fatal(err)
	}
	return string(doc["metrics"])
}

func countLines(t *testing.T, path string) int {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	n := 0
	for s := bufio.NewScanner(f); s.Scan(); {
		n++
	}
	return n
}

func firstLine(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	line, _, _ := strings.Cut(string(b), "\n")
	return line
}
