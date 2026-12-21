// Original to blis-vllm. EXPERIMENTAL: parity of the DeepSeek-V4 families (dsv4.go) on their fixture
// (testdata/dsv4_*, written by step/stepir_fam_dsv4.py: the deepseek-v4-pro catalog entry's attention shapes at
// small serve limits under vllm 0.25.1 and 0.21.0, theta = breadth/launch.py's prior medians, zero count tables).

package expstep

import (
	"bufio"
	"encoding/json"
	"math"
	"os"
	"strings"
	"testing"

	"github.com/inference-sim/inference-sim/engines/vllm/internal/testgz"
	"github.com/inference-sim/inference-sim/substrate/contracts/engine"
)

type dsv4Ref struct {
	B    [][2]int              `json:"b"`
	Mode string                `json:"mode"`
	Ops  map[string][2]float64 `json:"ops"`
}

func loadDSV4(t testing.TB) (*Model, []dsv4Ref) {
	t.Helper()
	m, err := Load("testdata/dsv4_ir.json")
	if err != nil {
		t.Fatal(err)
	}
	f, err := os.Open("testdata/dsv4_ref.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	var refs []dsv4Ref
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1<<20), 1<<24)
	for sc.Scan() {
		var r dsv4Ref
		if err := json.Unmarshal(sc.Bytes(), &r); err != nil {
			t.Fatal(err)
		}
		refs = append(refs, r)
	}
	return m, refs
}

// Every DSV4 op (attn_impl for C128 and C4 layers, sparse_mla, step_attn_metadata; v0.25.1 and v0.21.0)
// prices every fixture batch as stepmodel does, to 1e-12 relative in G and H, in FULL and EAGER mode, on
// decode, chunked-prefill and mixed batches. A step's ops are priced in a run of steps, so the launch
// memos are exercised across changing batches.
func TestDSV4ParityFixture(t *testing.T) {
	m, refs := loadDSV4(t)
	if len(m.ops) != 10 || len(refs) < 400 {
		t.Fatalf("%d ops, %d batches", len(m.ops), len(refs))
	}
	names := make([]string, len(m.ops))
	raw, _ := testgz.ReadFile("testdata/dsv4_ir.json")
	var f struct {
		Templates []TemplateHead `json:"templates"`
	}
	if err := json.Unmarshal(raw, &f); err != nil {
		t.Fatal(err)
	}
	for i, h := range f.Templates {
		names[i] = h.Name
	}
	worst, modes, prefill := 0.0, map[int]int{}, 0
	for _, r := range refs {
		reqs := reqsOf(r.B)
		g := m.geometry(reqs)
		modes[g.mode]++
		if g.Bp > 4 {
			prefill++
		}
		for i, o := range m.ops {
			want, ok := r.Ops[names[i]]
			if !ok {
				t.Fatalf("no reference for %s", names[i])
			}
			G, H := o.price(&m.e, &g, reqs)
			for k, got := range [2]float64{G, H} {
				d := math.Abs(got/want[k] - 1)
				if want[k] == 0 {
					d = math.Abs(got)
				}
				worst = math.Max(worst, d)
				if d > 1e-12 {
					t.Errorf("%s %v (%s): %c go %.17g python %.17g (rel %.2e)", names[i], r.B[:min(4, len(r.B))], r.Mode,
						"GH"[k], got, want[k], d)
				}
			}
		}
	}
	if modes[modeFull] == 0 || modes[modeEager] == 0 || prefill == 0 {
		t.Errorf("fixture coverage: modes %v, %d batches with more than one prefill chunk", modes, prefill)
	}
	t.Logf("%d batches x %d ops: max rel diff %.2e; modes %v", len(refs), len(m.ops), worst, modes)
}

// A clone prices as the model does while the model's memos hold another batch.
func TestDSV4Clone(t *testing.T) {
	m, refs := loadDSV4(t)
	c := m.Clone()
	for i := range refs[:100] {
		a, b := reqsOf(refs[i].B), reqsOf(refs[len(refs)-1-i].B)
		want := m.price(a)
		_ = c.price(b)
		if got := c.price(a); got != want {
			t.Fatalf("batch %d: clone %v model %v", i, got, want)
		}
	}
}

// A template whose constants are not the ported ones is refused at load.
func TestDSV4Refusals(t *testing.T) {
	raw, err := testgz.ReadFile("testdata/dsv4_ir.json")
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct{ from, to, want string }{
		{`"ns":16`, `"ns":8`, "lower_sparse constants"},
		{`"coff":2`, `"coff":1`, "bad constants"},
		{`"gemm_cols":["grid"`, `"gemm_cols":["occ"`, "gemm_cols"},
	} {
		if !strings.Contains(string(raw), c.from) {
			t.Fatalf("fixture has no %s", c.from)
		}
		p := t.TempDir() + "/ir.json"
		if err := os.WriteFile(p, []byte(strings.Replace(string(raw), c.from, c.to, 1)), 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := Load(p); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s -> %s: err %v", c.from, c.to, err)
		}
	}
}

func dsv4Bench(b *testing.B, reqs []engine.Scheduled, step func([]engine.Scheduled)) {
	m, _ := loadDSV4(b)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		step(reqs)
		_ = m.Seconds(reqs)
	}
}

// BenchmarkDSV4Decode: a 16-request decode batch whose contexts grow by one every step (FULL mode, every
// context-keyed op re-priced, memos hit as they would in a run). BenchmarkDSV4Mixed: 12 decodes and three
// prefill chunks whose prefixes move every step (EAGER mode, no prefill memo hit). Each prices all 10 ops.
func BenchmarkDSV4Decode(b *testing.B) {
	reqs := benchBatch(16, 1000)
	dsv4Bench(b, reqs, func(r []engine.Scheduled) {
		for i := range r {
			r[i].Computed++
		}
	})
}

func BenchmarkDSV4Mixed(b *testing.B) {
	reqs := append(benchBatch(12, 1000), engine.Scheduled{Tokens: 8, Computed: 512},
		engine.Scheduled{Tokens: 9, Computed: 700}, engine.Scheduled{Tokens: 7, Computed: 100})
	dsv4Bench(b, reqs, func(r []engine.Scheduled) {
		for i := range r {
			r[i].Computed++
		}
	})
}
