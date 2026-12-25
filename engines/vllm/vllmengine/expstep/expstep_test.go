// Original to blis-vllm. EXPERIMENTAL: tests of the step-IR evaluator on the synthetic fixture
// (testdata/, written by substrate/registry/experiments/invariance/step/stepir_fixture.py: theta
// = the breadth pass's prior medians, made-up tables and head geometry; no third-party data).

package expstep

import (
	"bufio"
	"compress/gzip"
	"encoding/json"
	"io"
	"math"
	"os"
	"strings"
	"testing"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine"
)

type refStep struct {
	B [][2]int `json:"b"`
	T float64  `json:"t"`
}

// openRef opens a gzipped reference file for reading.
func openRef(t testing.TB, path string) io.Reader {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = f.Close() })
	r, err := gzip.NewReader(f)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func readRefs(t testing.TB, path string) []refStep {
	t.Helper()
	var out []refStep
	sc := bufio.NewScanner(openRef(t, path))
	sc.Buffer(make([]byte, 1<<20), 1<<24)
	for sc.Scan() {
		var r refStep
		if err := json.Unmarshal(sc.Bytes(), &r); err != nil {
			t.Fatal(err)
		}
		out = append(out, r)
	}
	return out
}

func reqsOf(b [][2]int) []engine.Scheduled {
	out := make([]engine.Scheduled, len(b))
	for i, x := range b {
		out[i] = engine.Scheduled{Tokens: x[0], Computed: x[1]}
	}
	return out
}

func loadFixture(t testing.TB) *Model {
	t.Helper()
	m, err := Load("testdata/fixture_ir.json")
	if err != nil {
		t.Fatal(err)
	}
	return m
}

// The Go evaluator prices every fixture step as the Python lowering and composition do, to 1e-12
// relative (ulp-level: the attention closed forms keep the Python operation order), in every mode
// (FULL, PIECEWISE, EAGER), with decode, prefill and mixed batches, both FA3 ops (bf16 KV with a
// window, fp8 KV) and the prepare_inputs template.
func TestParityFixture(t *testing.T) {
	m := loadFixture(t)
	refs := readRefs(t, "testdata/fixture_ref.jsonl.gz")
	if len(refs) < 300 {
		t.Fatalf("%d fixture steps", len(refs))
	}
	modes := map[int]int{}
	worst := 0.0
	for _, r := range refs {
		reqs := reqsOf(r.B)
		modes[m.geometry(reqs).mode]++
		got := m.Seconds(reqs)
		if d := math.Abs(got/r.T - 1); d > worst {
			worst = d
		}
		if d := math.Abs(got/r.T - 1); d > 1e-12 {
			t.Errorf("batch %v: go %.17g python %.17g (rel %.2e)", r.B[:min(4, len(r.B))], got, r.T, d)
		}
	}
	for mode := modeFull; mode <= modeEager; mode++ {
		if modes[mode] == 0 {
			t.Errorf("no fixture step in mode %d", mode)
		}
	}
	t.Logf("%d steps, max rel diff %.2e, modes %v", len(refs), worst, modes)
}

// The memo of the last batch returns the same price, and a clone prices independently of the
// model it was cloned from.
func TestMemoAndClone(t *testing.T) {
	m := loadFixture(t)
	refs := readRefs(t, "testdata/fixture_ref.jsonl.gz")
	c := m.Clone()
	for i, r := range refs[:50] {
		a := m.Seconds(reqsOf(r.B))
		if b := m.Seconds(reqsOf(r.B)); a != b {
			t.Fatalf("step %d: repeat %v != %v", i, b, a)
		}
		other := refs[(i+7)%len(refs)]
		if got, want := c.Seconds(reqsOf(other.B)), m.price(reqsOf(other.B)); got != want {
			t.Fatalf("clone: %v != %v", got, want)
		}
		if b := m.Seconds(reqsOf(r.B)); a != b {
			t.Fatalf("step %d: after the clone priced another batch, %v != %v", i, b, a)
		}
	}
}

// An IR lowered for another deployment is refused; the host fields are not compared.
func TestCheckInit(t *testing.T) {
	m := loadFixture(t)
	ok := map[string]any{"model": "synthetic", "tp": 1, "version": "0.0.0",
		"settings": map[string]any{"hardware": "h200", "host_cpu": "x", "host_key": "y"}}
	if err := m.CheckInit(ok); err != nil {
		t.Fatalf("same deployment refused: %v", err)
	}
	bad := map[string]any{"model": "synthetic", "tp": 2, "version": "0.0.0", "settings": map[string]any{"hardware": "h200"}}
	if err := m.CheckInit(bad); err == nil || !strings.Contains(err.Error(), "lowered for init") {
		t.Fatalf("tp 2 accepted (err %v)", err)
	}
}

// A file that is not a version-1 step IR is refused with a message naming the version.
func TestLoadRefusesOtherVersions(t *testing.T) {
	raw, err := os.ReadFile("testdata/fixture_ir.json")
	if err != nil {
		t.Fatal(err)
	}
	p := t.TempDir() + "/v2.json"
	if err := os.WriteFile(p, []byte(strings.Replace(string(raw), `"version":2,`, `"version":3,`, 1)), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(p); err == nil || !strings.Contains(err.Error(), "version 2") {
		t.Fatalf("version 2 loaded (err %v)", err)
	}
}

// A batch outside the IR's limits is a panic naming them, never a silent price.
func TestOutsideIRPanics(t *testing.T) {
	m := loadFixture(t)
	defer func() {
		r := recover()
		if r == nil || !strings.Contains(r.(error).Error(), "outside the IR") {
			t.Fatalf("recover() = %v", r)
		}
	}()
	m.Seconds([]engine.Scheduled{{Tokens: 5000, Computed: 0}})
}

func benchBatch(n, ctx int) []engine.Scheduled {
	b := make([]engine.Scheduled, n)
	for i := range b {
		b[i] = engine.Scheduled{Tokens: 1, Computed: ctx + 37*i}
	}
	return b
}

// BenchmarkStepDecode prices a 32-request uniform decode step whose contexts move every step (no
// memo hit), BenchmarkStepMixed a 128-request decode batch with one prefill chunk.
func BenchmarkStepDecode(b *testing.B) {
	m := loadFixture(b)
	reqs := benchBatch(32, 1000)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		reqs[0].Computed++
		_ = m.Seconds(reqs)
	}
}

func BenchmarkStepMixed(b *testing.B) {
	m := loadFixture(b)
	reqs := append(benchBatch(127, 1000), engine.Scheduled{Tokens: 900, Computed: 512})
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		reqs[0].Computed++
		_ = m.Seconds(reqs)
	}
}
