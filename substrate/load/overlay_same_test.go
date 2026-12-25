package load

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// GIVEN overlays that add, change, break and orphan entries of the catalog and the registry WHEN each is
// opened over the checked snapshot and over the files parsed anew THEN the two answer every lookup
// alike, or refuse in the same words: reusing what an overlay leaves alone is not seen.
func TestAnOverlayReadsTheSameOverTheSnapshotAsOverTheFiles(t *testing.T) {
	read := func(rel string) string {
		b, err := os.ReadFile(filepath.Join(repoDir, filepath.FromSlash(rel)))
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	first := func(dir string) string {
		m, _ := filepath.Glob(filepath.Join(repoDir, filepath.FromSlash(dir), "*.yaml"))
		if len(m) == 0 {
			t.Fatalf("no file in %s", dir)
		}
		return filepath.Base(m[0])
	}
	graph, identity := read("catalog/models/qwen3-14b/graph.yaml"), read("catalog/models/qwen3-14b/model.yaml")
	chip, router := first("catalog/hardware"), first("catalog/routers")
	set := "coefficients/cost-model-host-overheads.yaml"
	for name, c := range map[string]struct {
		catalog, registry map[string]string
		refused           bool
	}{
		"the same bytes":      {catalog: map[string]string{"models/qwen3-14b/graph.yaml": graph, "models/qwen3-14b/model.yaml": identity}},
		"a changed graph":     {catalog: map[string]string{"models/qwen3-14b/graph.yaml": strings.Replace(graph, "vocab_size: 151936", "vocab_size: 151808", 1), "models/qwen3-14b/model.yaml": identity}},
		"a broken graph":      {catalog: map[string]string{"models/qwen3-14b/graph.yaml": graph + "\nunknown_key: 1\n", "models/qwen3-14b/model.yaml": identity}, refused: true},
		"a graph alone":       {catalog: map[string]string{"models/qwen3-14b/graph.yaml": graph}, refused: true},
		"a chip":              {catalog: map[string]string{"hardware/" + chip: read("catalog/hardware/" + chip)}},
		"a broken router":     {catalog: map[string]string{"routers/" + router: "name: other\n"}, refused: true},
		"a router twice":      {catalog: map[string]string{"routers/zz.yaml": read("catalog/routers/" + router)}, refused: true},
		"a coefficient set":   {registry: map[string]string{set: read("registry/" + set)}},
		"a broken set":        {registry: map[string]string{set: "coefficients: 3\n"}, refused: true},
		"a chip and two sets": {catalog: map[string]string{"hardware/" + chip: read("catalog/hardware/" + chip)}, registry: map[string]string{set: read("registry/" + set)}},
	} {
		var o Options
		put := func(files map[string]string) []string {
			if files == nil {
				return nil
			}
			dir := t.TempDir()
			for rel, body := range files {
				write(t, filepath.Join(dir, filepath.FromSlash(rel)), body)
			}
			return []string{dir}
		}
		o.CatalogOverlays, o.RegistryOverlays = put(c.catalog), put(c.registry)
		got, err := Open(o)
		saved := embeddedSnapshot
		embeddedSnapshot = nil
		want, wantErr := Open(o)
		embeddedSnapshot = saved
		if (wantErr != nil) != c.refused {
			t.Errorf("%s: refused %v, want %v", name, wantErr, c.refused)
		}
		if err != nil || wantErr != nil {
			if err == nil || wantErr == nil || err.Error() != wantErr.Error() {
				t.Errorf("%s: over the snapshot %v, over the files %v", name, err, wantErr)
			}
			continue
		}
		if !reflect.DeepEqual(got.Catalog, want.Catalog) || !reflect.DeepEqual(got.Registry, want.Registry) {
			t.Errorf("%s: provenance %+v %+v, over the files %+v %+v", name, got.Catalog, got.Registry, want.Catalog, want.Registry)
		}
		same := func(what string, a, b any) {
			if !reflect.DeepEqual(a, b) {
				t.Errorf("%s: %s differs over the snapshot", name, what)
			}
		}
		same("the model list", got.Models(), want.Models())
		for _, m := range want.Models() {
			a, _ := got.Model(m)
			b, _ := want.Model(m)
			same("model "+m, a, b)
			x, _ := got.ModelIdentity(m)
			y, _ := want.ModelIdentity(m)
			same("identity "+m, x, y)
		}
		same("the chip list", got.Chips(), want.Chips())
		for _, m := range want.Chips() {
			a, _ := got.Chip(m)
			b, _ := want.Chip(m)
			same("chip "+m, a, b)
		}
		same("the routers", got.Routers(), want.Routers())
		same("the devices", got.StorageDevices(), want.StorageDevices())
		same("the acceptance sets", got.AcceptanceSets(), want.AcceptanceSets())
		same("the layered sets", got.LayeredSets(), want.LayeredSets())
		a, _ := got.CoefficientSet("cost-model-host-overheads")
		b, _ := want.CoefficientSet("cost-model-host-overheads")
		same("the coefficient set", a, b)
	}
}
