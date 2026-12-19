package dataset

import (
	"os"
	"path/filepath"
	"testing"
)

// The layered core's θ namespace (DESIGN_R4 R10) is checked like every coefficient set and kept
// apart: a set under coefficients/layered/ lands in Registry.Layered and never in Sets, which
// is what a scenario's coefficient names and today's cost model read.
func TestLayeredSetsAreKeptApart(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "registry", "coefficients", "layered", "h200-r11a.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	r, problems := CheckRegistry(map[string][]byte{"coefficients/layered/h200-r11a.yaml": raw})
	if len(problems) > 0 {
		t.Fatalf("problems: %v", problems)
	}
	if len(r.Sets) != 0 || r.Layered["h200-r11a"] == nil {
		t.Fatalf("sets %v, layered %v", r.Sets, r.Layered)
	}
	bad := append([]byte(nil), raw...)
	bad = append(bad, []byte("  - lat2:\n      value: -1\n")...)
	if _, problems := CheckRegistry(map[string][]byte{"coefficients/layered/h200-r11a.yaml": bad}); len(problems) == 0 {
		t.Error("a malformed layered set was accepted")
	}
}
