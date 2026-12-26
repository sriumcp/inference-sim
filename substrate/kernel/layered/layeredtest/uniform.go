package layeredtest

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"testing"

	"github.com/inference-sim/inference-sim/substrate/contracts/spec/model"
)

var (
	spreadLine = regexp.MustCompile(`(?m)^( *routing_spread: ).*$`)
)

// UniformCatalog is a catalog directory for a differential test against a round-3 reference: the checkout's catalog with
// every expert of the measured models equally used, as round 3 priced it. A test points BLIS_CATALOG at it.
func UniformCatalog(t testing.TB) string {
	t.Helper()
	_, here, _, _ := runtime.Caller(0)
	src, dst := filepath.Join(filepath.Dir(here), "..", "..", "..", "catalog"), t.TempDir()
	changed := 0
	err := filepath.WalkDir(src, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, p)
		if err != nil {
			return err
		}
		if d.IsDir() {
			return os.MkdirAll(filepath.Join(dst, rel), 0o755)
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		if d.Name() == "graph.yaml" || d.Name() == "model.yaml" { // the catalog check holds the two to one value
			changed += len(spreadLine.FindAll(b, -1))
			b = spreadLine.ReplaceAll(b, fmt.Appendf(nil, "${1}%d", model.UniformSpread))
		}
		return os.WriteFile(filepath.Join(dst, rel), b, 0o644)
	})
	if err != nil {
		t.Fatal(err)
	}
	if changed == 0 {
		t.Fatal("no catalog graph states routing_spread: the uniform catalog is the catalog")
	}
	return dst
}
