// Original to blis-vllm. EXPERIMENTAL: differential test of the layered core's composer
// (substrate/kernel/layered/compose) against the round-3 evaluator's composition on every fixture
// step (testdata/*_ir.json and frozen/), DESIGN_R4 §2 and W2 review finding 23.
//
// Round 3 composes a step as max(G, H + chain, update), with G and H sums over its operators. The
// composer is given round 3's pieces in its own structure, not round 3's totals: one segment per
// operator (its device share on a lane), every host share on the step-wide host channel (round 3's
// launches run ahead of the device), the chain on the host channel and the update on the update
// channel. So the composer re-derives G as Σ over many segments, H + chain as the host channel and
// the max over channels itself. The two agree to within the rounding of a fused multiply-add: Go
// fuses price's H += a*b on arm64, which a sum of separately rounded terms does not reproduce,
// so the tolerance is a relative 1e-12 (a few ulps), not bitwise.
//
// The test can fail: TestComposerParityDiscriminates runs the same pieces with each operator's host
// share confined to its own segment (the composition the W2 review found, Σ max(dev, host)), and
// requires that form to disagree with round 3 on the fixtures.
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

	"github.com/inference-sim/inference-sim/engines/vllm/internal/testgz"
	"github.com/inference-sim/inference-sim/substrate/contracts/engine"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/compose"
)

// composeFixtures prices every fixture step with round 3 and with the composer, building the
// composer's program from the traced pieces with host placed by hostChan; it returns the steps
// and how many agree within the tolerance.
func composeFixtures(t *testing.T, perSegmentHost bool) (total, agree int, worst float64) {
	t.Helper()
	irs, err := testgz.Glob("testdata/*_ir.json")
	if err != nil {
		t.Fatal(err)
	}
	fr, err := testgz.Glob("testdata/frozen/*_ir.json")
	if err != nil {
		t.Fatal(err)
	}
	var p compose.Program
	var c compose.Composer
	for _, ir := range append(irs, fr...) {
		m, err := Load(ir)
		if err != nil {
			t.Fatal(err)
		}
		m.trace = func(lane int, x float64) {
			switch {
			case lane == 0:
				p.EndSegment()
				p.Add(compose.Term{Chan: compose.Device, Price: x})
			case lane == 1 && perSegmentHost:
				p.Add(compose.Term{Chan: compose.Device, Lane: 1, Price: x})
			case lane == 1:
				p.Add(compose.Term{Chan: compose.Host, Price: x})
			default:
				p.Add(compose.Term{Chan: compose.Update, Price: x})
			}
		}
		for _, reqs := range fixtureBatches(t, strings.TrimSuffix(ir, "_ir.json")) {
			p.Reset()
			want := m.price(reqs)
			got, _ := c.Seconds(&p)
			rel := math.Abs(got-want) / want
			worst = math.Max(worst, rel)
			if rel <= 1e-12 {
				agree++
			}
			total++
		}
	}
	return total, agree, worst
}

// GIVEN round 3's pieces of every fixture step, one segment per operator WHEN the composer composes
// them with the host channel step-wide THEN it equals round 3's max(G, H + chain, update) within
// a few ulps, on every step.
func TestComposerMatchesRound3OnEveryFixture(t *testing.T) {
	total, agree, worst := composeFixtures(t, false)
	if total < 20000 {
		t.Fatalf("only %d fixture steps", total)
	}
	if agree != total {
		t.Fatalf("%d of %d fixture steps agree; worst relative difference %g", agree, total, worst)
	}
	t.Logf("%d multi-segment fixture steps agree (worst relative difference %g)", total, worst)
}

// GIVEN the same pieces WHEN each operator's host share overlaps only its own segment THEN the
// composition disagrees with round 3 on the fixtures: the parity above is not a tautology.
func TestComposerParityDiscriminates(t *testing.T) {
	total, agree, _ := composeFixtures(t, true)
	if agree > total/2 {
		t.Fatalf("per-segment host agrees with round 3 on %d of %d steps; the parity test cannot tell the forms apart", agree, total)
	}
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
