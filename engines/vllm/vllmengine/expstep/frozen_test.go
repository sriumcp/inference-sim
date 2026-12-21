// Original to blis-vllm. EXPERIMENTAL: the frozen end-to-end reference of the step IR.
//
// testdata/frozen/<cell>_ref.jsonl.gz holds every distinct batch one diagnostic e2e cell
// (substrate/registry/experiments/invariance/e2e/diagnostic/cells_dev_kvpin.yaml) priced through the
// retired BLIS_EXP_STEPCOST_CMD pipe (step/stepmodel.py --serve) with the seconds it answered, in
// first-seen order; <cell>_ir.json is the step IR step/stepir.py lowered for the same deployment. The
// Result of a run is byte-identical between the two pricers iff every step rounds to the same
// microsecond, so this test keeps that identity checkable without the pipe. Regenerate the reference
// with step/stepir_ref.py --batches (the same batches) --synth 0 and the IR with step/stepir.py when
// the evaluator digest or the IR version changes.

package expstep

import (
	"bufio"
	"compress/gzip"
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/inference-sim/inference-sim/engines/vllm/internal/testgz"
	"github.com/inference-sim/inference-sim/substrate/contracts/engine"
)

func TestFrozenPipeReference(t *testing.T) {
	irs, err := testgz.Glob("testdata/frozen/*_ir.json")
	if err != nil || len(irs) == 0 {
		t.Fatalf("no frozen references (%v)", err)
	}
	for _, ir := range irs {
		name := strings.TrimSuffix(filepath.Base(ir), "_ir.json")
		t.Run(name, func(t *testing.T) {
			m, err := Load(ir)
			if err != nil {
				t.Fatal(err)
			}
			f, err := os.Open(strings.TrimSuffix(ir, "_ir.json") + "_ref.jsonl.gz")
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = f.Close() }()
			z, err := gzip.NewReader(f)
			if err != nil {
				t.Fatal(err)
			}
			sc := bufio.NewScanner(z)
			sc.Buffer(make([]byte, 1<<20), 1<<24)
			n, worst := 0, 0.0
			var reqs []engine.Scheduled
			for sc.Scan() {
				var row struct {
					B [][2]int `json:"b"`
					T float64  `json:"t"`
				}
				if err := json.Unmarshal(sc.Bytes(), &row); err != nil {
					t.Fatal(err)
				}
				reqs = reqs[:0]
				for _, r := range row.B {
					reqs = append(reqs, engine.Scheduled{Tokens: r[0], Computed: r[1]})
				}
				got := m.Duration(engine.Batch{Reqs: reqs})
				want := max(engine.Duration(math.Round(row.T*1e6)), 1)
				if got != want {
					t.Errorf("batch %v: IR %d us, pipe %d us (%.17g s)", row.B, got, want, row.T)
				}
				worst = max(worst, math.Abs(m.Seconds(reqs)/row.T-1))
				n++
			}
			if err := sc.Err(); err != nil {
				t.Fatal(err)
			}
			if n == 0 {
				t.Fatal("empty reference")
			}
			t.Logf("%d batches, every one the pipe's microsecond; max relative difference %.1e", n, worst)
		})
	}
}
