package theta_test

import (
	"testing"

	"github.com/inference-sim/inference-sim/substrate/kernel/layered/theta"
	"github.com/inference-sim/inference-sim/substrate/load"
)

// unmeasured is every optional term a GPU's embedded set may lack, with the reason. The layered core prices the work of a
// missing optional term at nothing, so an entry here is an open gap that somebody has looked at.
var unmeasured = map[theta.Term]map[string]string{
	theta.TFetch: {
		"h100": "dense products of few rows already price at or above the public tables without it",
		"h200": "dense products of few rows already price at or above the public tables without it",
	},
	theta.TensorRate: {
		"h100": "no public timing separates a power limit from the tensor cores' own speed",
		"h200": "no public timing separates a power limit from the tensor cores' own speed",
	},
}

// Work a GPU's set has no cost for is never priced at nothing by accident: the set holds every term, or the gap has a reason.
func TestEveryGPUHoldsEveryCostOrAReason(t *testing.T) {
	d, err := load.Embedded()
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"h100", "h200", "b200", "b300", "gb200-nvl72", "gb300"} {
		chip, err := d.Chip(name)
		if err != nil {
			t.Fatal(err)
		}
		th, err := theta.Resolve(d.LayeredSets(), theta.Target{Chip: chip})
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		for _, term := range theta.Terms() {
			reason := unmeasured[term][name]
			switch {
			case term.Scope() == theta.ScopeFabric:
			case !th.Has(term) && reason == "":
				t.Errorf("%s has no %s: its work would be priced at nothing", name, term.Name())
			case th.Has(term) && reason != "":
				t.Errorf("%s holds %s, which is listed as unmeasured", name, term.Name())
			}
		}
	}
}
