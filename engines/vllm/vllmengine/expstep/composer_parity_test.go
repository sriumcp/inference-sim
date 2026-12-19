// Original to blis-vllm. EXPERIMENTAL: parity of the layered core's composer
// (substrate/kernel/layered/compose) with the round-3 evaluator's composition on every fixture
// step (testdata/*_ir.json and frozen/), DESIGN_R4 §2 and §10 finding 19.
//
// Round 3 composes a step as max(G, H + chain, update): three lanes (device, host, update) that
// overlap across the whole step. That is the composer's one-stage, one-segment case, so the two
// agree bitwise on every fixture: the composer is given the lanes' pieces (G; H, then chain;
// update), sums each lane and takes the max over lanes. The pieces are traced as price
// accumulated them rather than term by term, because Go contracts price's H += a*b into a fused
// multiply-add on arm64, which a sum of separately rounded terms does not reproduce (one ulp).
// They differ where a step has more than one segment (a layer whose dominant lane differs from
// another's): the composer then charges Σ over segments of max over lanes, which is at least
// round 3's max over lanes of Σ; compose.TestSumOfMaxNotMaxOfSum shows the case. The round-3
// IR carries no per-layer segmentation, so no fixture exercises it.
package expstep

import (
	"bufio"
	"compress/gzip"
	"encoding/json"
	"io"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine"
	"github.com/inference-sim/inference-sim/substrate/contracts/kernel"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/compose"
)

func TestComposerMatchesRound3OnEveryFixture(t *testing.T) {
	irs, err := filepath.Glob("testdata/*_ir.json")
	if err != nil {
		t.Fatal(err)
	}
	fr, err := filepath.Glob("testdata/frozen/*_ir.json")
	if err != nil {
		t.Fatal(err)
	}
	var p compose.Program
	var c compose.Composer
	total := 0
	for _, ir := range append(irs, fr...) {
		m, err := Load(ir)
		if err != nil {
			t.Fatal(err)
		}
		m.trace = func(lane int, x float64) {
			p.Add(compose.Term{Lane: uint8(lane), Resource: kernel.ResourceSM, Class: kernel.ClassDenseGEMM, Price: x})
		}
		for i, reqs := range fixtureBatches(t, strings.TrimSuffix(ir, "_ir.json")) {
			p.Reset()
			want := m.price(reqs)
			got, _ := c.Seconds(&p)
			if math.Float64bits(got) != math.Float64bits(want) {
				t.Fatalf("%s step %d: composer %v, round 3 %v", filepath.Base(ir), i, got, want)
			}
			total++
		}
	}
	if total < 20000 {
		t.Fatalf("only %d fixture steps", total)
	}
	t.Logf("%d fixture steps bitwise equal", total)
}

// fixtureBatches reads base_ref.jsonl (or .jsonl.gz): each row's batch.
func fixtureBatches(t *testing.T, base string) [][]engine.Scheduled {
	t.Helper()
	var r io.Reader
	if f, err := os.Open(base + "_ref.jsonl"); err == nil {
		defer func() { _ = f.Close() }()
		r = f
	} else {
		f, err := os.Open(base + "_ref.jsonl.gz")
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = f.Close() }()
		if r, err = gzip.NewReader(f); err != nil {
			t.Fatal(err)
		}
	}
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 1<<20), 1<<26)
	var out [][]engine.Scheduled
	for sc.Scan() {
		var row struct {
			B [][2]int `json:"b"`
		}
		if err := json.Unmarshal(sc.Bytes(), &row); err != nil {
			t.Fatal(err)
		}
		reqs := make([]engine.Scheduled, len(row.B))
		for i, x := range row.B {
			reqs[i] = engine.Scheduled{Tokens: x[0], Computed: x[1]}
		}
		out = append(out, reqs)
	}
	return out
}
