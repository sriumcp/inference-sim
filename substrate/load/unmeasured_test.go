package load

import (
	"os"
	"strings"
	"testing"
)

// A new model comes with its measurements of onboarding. testdata/unmeasured.txt lists the ones
// missing when the rule was made; it may only get shorter. The remedy for a model that shows up here is
// to measure it, not to add a line.
func TestNoNewModelIsLeftUnmeasured(t *testing.T) {
	raw, err := os.ReadFile("testdata/unmeasured.txt")
	if err != nil {
		t.Fatal(err)
	}
	known := map[string]bool{}
	for _, l := range strings.Split(string(raw), "\n") {
		if l != "" && !strings.HasPrefix(l, "#") {
			known[l] = true
		}
	}
	d, err := Embedded()
	if err != nil {
		t.Fatal(err)
	}
	for _, u := range d.Unmeasured() {
		if !known[u.String()] {
			t.Errorf("%s. Measure it (registry/experiments/invariance/e2e/cpu_measure/README.md)", u)
		}
		delete(known, u.String())
	}
	for l := range known {
		t.Errorf("no longer missing, so take this line out of testdata/unmeasured.txt: %s", l)
	}
}
