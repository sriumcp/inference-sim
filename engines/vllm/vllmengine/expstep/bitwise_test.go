// Original to blis-vllm. EXPERIMENTAL: the round-3 step-IR evaluator is frozen until W4 deletes
// it (DESIGN_R4 §9). Every fixture step (testdata/*_ir.json, frozen/) and every launch of
// testdata/launch_fixture.json is priced and its float64 bits hashed; movedBitsSHA256 is that
// hash at commit 88021c79a, so any change in any bit of any price fails here. The layered core's
// composer is held to these prices by composer_parity_test.go.
package expstep

import (
	"bufio"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/inference-sim/inference-sim/engines/vllm/internal/testgz"
	"github.com/inference-sim/inference-sim/substrate/contracts/engine"
)

// movedBitsSHA256 is sha256 of the price bits listed by priceBits before the move (the parent of
// 91d8b44c), by architecture: Go fuses a multiply and an add on arm64 and not on amd64, so the last
// bits differ between the two and each evaluator is compared with the old one built the same way.
var movedBitsSHA256 = map[string]string{
	"amd64": "a68db46416170c16c0dd4ab4b021d1931b03ec2a80a1d01a0d66a5211a969e37",
	"arm64": "fa4a8293a589cb258170ed0fd92ef5568a941595193ada3a45559bc73b66503a",
}

func TestMovedEvaluatorIsBitwise(t *testing.T) {
	want, ok := movedBitsSHA256[runtime.GOARCH]
	if !ok {
		t.Skipf("the pre-move evaluator was not run on %s", runtime.GOARCH)
	}
	w := sha256.New()
	n := priceBits(t, w)
	if got := hex.EncodeToString(w.Sum(nil)); got != want {
		t.Fatalf("the %d fixture prices hash to %s, not the pre-move evaluator's %s: a bit of some price moved", n, got, want)
	}
	t.Logf("%d prices bitwise equal to the pre-move evaluator", n)
}

// priceBits writes "<file> <row> <bits>" for every fixture step and launch; it returns the count.
func priceBits(t *testing.T, w io.Writer) int {
	total := 0
	irs, err := testgz.Glob("testdata/*_ir.json")
	if err != nil {
		t.Fatal(err)
	}
	fr, err := testgz.Glob("testdata/frozen/*_ir.json")
	if err != nil {
		t.Fatal(err)
	}
	irs = append(irs, fr...)
	for _, ir := range irs {
		m, err := Load(ir)
		if err != nil {
			t.Fatal(err)
		}
		base := strings.TrimSuffix(ir, "_ir.json")
		sc := bufio.NewScanner(openRef(t, base+"_ref.jsonl.gz"))
		sc.Buffer(make([]byte, 1<<20), 1<<26)
		n := 0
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
			_, _ = fmt.Fprintf(w, "%s %d %016x\n", filepath.Base(ir), n, math.Float64bits(m.Clone().Seconds(reqs)))
			n++
			total++
		}
	}
	raw, err := os.ReadFile("testdata/launch_fixture.json")
	if err != nil {
		t.Fatal(err)
	}
	var f struct {
		Coef     map[string]float64 `json:"coef"`
		Chip     map[string]float64 `json:"chip"`
		Fields   []string           `json:"fields"`
		Launches [][]float64        `json:"launches"`
	}
	if err := json.Unmarshal(raw, &f); err != nil {
		t.Fatal(err)
	}
	e, err := coefsFrom(f.Coef, f.Chip)
	if err != nil {
		t.Fatal(err)
	}
	for i, v := range f.Launches {
		l := launch{}
		for j, name := range f.Fields {
			p, ok := launchField(&l, name)
			if !ok {
				t.Fatalf("no launch field %s", name)
			}
			*p = v[j]
		}
		_, _ = fmt.Fprintf(w, "launch %d %016x\n", i, math.Float64bits(e.time(&l)))
		total++
	}
	return total
}
