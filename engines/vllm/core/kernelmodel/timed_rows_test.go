package kernelmodel

// The experts of a server against public timings: each row of BLIS_TIMED_ROWS is one shape AISimulate timed, priced alone as the
// first experts entry of the server its "doc" names (a scenario's text in BLIS_TIMED_DOCS), its launches' device seconds summed.
// Off unless both files are named; it writes BLIS_TIMED_OUT and gates nothing.

import (
	"encoding/json"
	"os"
	"strconv"
	"strings"
	"testing"

	"github.com/inference-sim/inference-sim/engines/vllm/kernels/moe"
	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/contracts/spec/coefficient"
)

// timedTerm is sets with the constant that term names ("eps_cc=1.08") multiplied.
func timedTerm(t *testing.T, sets []*coefficient.Set, term string) []*coefficient.Set {
	name, by, _ := strings.Cut(term, "=")
	f, err := strconv.ParseFloat(by, 64)
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range sets {
		for _, c := range s.Coefficients {
			if c.Name == name {
				return withTerm(sets, name, c.Value*f)
			}
		}
	}
	return sets
}

func TestTimedRowsHarness(t *testing.T) {
	in := os.Getenv("BLIS_TIMED_ROWS")
	if in == "" {
		t.Skip("BLIS_TIMED_ROWS unset")
	}
	read := func(path string, v any) {
		b, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(b, v); err != nil {
			t.Fatal(err)
		}
	}
	docs, models, out, errs := map[string]string{}, map[string]*Model{}, map[string]float64{}, map[string]string{}
	kernels := map[string]string{}
	var rows []struct {
		marlinRow
		Doc string
	}
	read(os.Getenv("BLIS_TIMED_DOCS"), &docs)
	read(in, &rows)
	moe.HummingAsMarlin = os.Getenv("BLIS_TIMED_MARLIN") != ""
	defer func() { moe.HummingAsMarlin = false }()
	for _, r := range rows {
		if models[r.Doc] == nil {
			models[r.Doc] = marlinRowModel(t, docs[r.Doc])
			for _, l := range models[r.Doc].lowered.Plan.Forward {
				if l.Role == plan.RoleExperts && kernels[r.Doc] == "" {
					kernels[r.Doc] = l.KernelImpl.Library + " " + l.KernelImpl.Variant
				}
			}
		}
		m := models[r.Doc]
		sets := m.layered.theta
		if term := os.Getenv("BLIS_TIMED_TERM"); term != "" {
			sets = timedTerm(t, sets, term)
		}
		v, err := marlinRowPrice(m, r.marlinRow, sets)
		if err != nil {
			errs[r.ID] = err.Error()
			continue
		}
		out[r.ID] = v
	}
	enc, err := json.Marshal(map[string]any{"pred": out, "err": errs, "kernels": kernels})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(os.Getenv("BLIS_TIMED_OUT"), enc, 0o644); err != nil {
		t.Fatal(err)
	}
}
