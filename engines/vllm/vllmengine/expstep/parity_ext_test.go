// Original to blis-vllm. EXPERIMENTAL: parity of the Go evaluator against stepmodel.py on an
// externally generated IR and reference batches (step/stepir.py --check-out). Skipped unless
// EXPSTEP_PARITY_IR and EXPSTEP_PARITY_REF name the files; the checked-in parity test is
// TestParityFixture.

package expstep

import (
	"bufio"
	"encoding/json"
	"math"
	"os"
	"testing"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine"
)

func TestParityExternal(t *testing.T) {
	irPath, refPath := os.Getenv("EXPSTEP_PARITY_IR"), os.Getenv("EXPSTEP_PARITY_REF")
	if irPath == "" || refPath == "" {
		t.Skip("EXPSTEP_PARITY_IR / EXPSTEP_PARITY_REF unset")
	}
	m, err := Load(irPath)
	if err != nil {
		t.Fatal(err)
	}
	f, err := os.Open(refPath)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1<<20), 1<<26)
	n, flips := 0, 0
	worst, worstAt := 0.0, ""
	for sc.Scan() {
		var r struct {
			B [][2]int `json:"b"`
			T float64  `json:"t"`
		}
		if err := json.Unmarshal(sc.Bytes(), &r); err != nil || r.B == nil {
			continue
		}
		reqs := make([]engine.Scheduled, len(r.B))
		for i, x := range r.B {
			reqs[i] = engine.Scheduled{Tokens: x[0], Computed: x[1]}
		}
		got := m.price(reqs)
		d := math.Abs(got/r.T - 1)
		if d > worst {
			worst, worstAt = d, string(sc.Bytes()[:min(200, len(sc.Bytes()))])
		}
		if math.Round(got*1e6) != math.Round(r.T*1e6) {
			flips++
			t.Logf("µs flip: go %.17g py %.17g batch %s", got, r.T, string(sc.Bytes()[:min(200, len(sc.Bytes()))]))
		}
		n++
	}
	t.Logf("%d batches: max rel diff %.3e (%s); %d µs-rounding flips", n, worst, worstAt, flips)
	if worst > 1e-12 {
		t.Errorf("max rel diff %.3e > 1e-12", worst)
	}
}
