// Original to blis.

package theta_test

import (
	"math"
	"testing"

	"gopkg.in/yaml.v3"

	"github.com/inference-sim/inference-sim/substrate/contracts/spec/coefficient"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/layeredtest"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/theta"
)

// Raising every cost in turn touches every coefficient the core reads exactly once, so that no
// coefficient can be wrong without some cost answering for it, and no error is counted twice.
func TestEveryCoefficientBelongsToOneCost(t *testing.T) {
	for _, set := range layeredtest.Theta(t) {
		raised := map[string]int{}
		for _, c := range theta.Costs() {
			if r := theta.Raise(set, c, 1.1); r != nil {
				for _, e := range r.Coefficients {
					raised[e.Identity()]++
				}
			}
		}
		for _, e := range set.Coefficients {
			want := 1
			if _, known := theta.ByName(e.Name); !known || e.Name == "p" {
				want = 0 // read elsewhere, or a shape of the combination rather than a price
			}
			if n := raised[e.Identity()]; n != want {
				t.Errorf("%s: %s raised with %d costs, want %d", set.Name, e.Name, n, want)
			}
		}
	}
}

// Raising by f and then by 1/f gives the set back: the change is a pure factor on the price.
func TestRaiseIsUndoneByItsInverse(t *testing.T) {
	for _, set := range layeredtest.Theta(t) {
		was := map[string]float64{}
		for _, e := range set.Coefficients {
			was[e.Identity()] = e.Value
		}
		for _, c := range theta.Costs() {
			up := theta.Raise(set, c, 1.3)
			if up == nil {
				continue
			}
			for _, e := range theta.Raise(up, c, 1/1.3).Coefficients {
				if w := was[e.Identity()]; math.Abs(e.Value-w) > 1e-9*math.Abs(w) {
					t.Errorf("%s: %s is %v after raising and lowering, was %v", set.Name, e.Name, e.Value, w)
				}
			}
		}
	}
}

// A raised set survives being written and read as a registry file: an overlay prices what was
// asked for.
func TestRaisedSetSurvivesTheRegistryForm(t *testing.T) {
	for _, set := range layeredtest.Theta(t) {
		up := theta.Raise(set, theta.CostHost, 1.1)
		if up == nil {
			continue
		}
		b, err := yaml.Marshal(up)
		if err != nil {
			t.Fatal(err)
		}
		var back coefficient.Set
		if err := yaml.Unmarshal(b, &back); err != nil {
			t.Fatalf("%s: %v\n%s", set.Name, err, b)
		}
		if p := back.Validate(); !p.OK() {
			t.Fatalf("%s: %v", set.Name, p)
		}
		for i, e := range up.Coefficients {
			if g := back.Coefficients[i]; g.Identity() != e.Identity() || g.Value != e.Value {
				t.Errorf("%s: wrote %s=%v, read %s=%v", set.Name, e.Identity(), e.Value, g.Identity(), g.Value)
			}
		}
	}
}
