package load

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/inference-sim/inference-sim/substrate/contracts/spec/acceptance"
	"github.com/inference-sim/inference-sim/substrate/contracts/spec/coefficient"
)

const fabricOverlay = `kind: CoefficientSet
name: cost-model-fabric
coefficients:
  - fabric_bandwidth_efficiency:
      value: 0.9
      units: dimensionless
      method: assumed
      fitted: false
      scope: {fabric: [ethernet-100gbe]}
      rationale: an overlay's replacement
  - fabric_bandwidth_efficiency:
      value: 0.7
      units: dimensionless
      method: assumed
      fitted: false
      scope: {fabric: [ethernet-100gbe], model: [qwen3-14b]}
      rationale: an overlay's addition
`

// A registry overlay entry with the identity of an existing one (set, name, scope, method)
// replaces it; any other is added. The hashes record the overlay, and the combined data
// are checked in full.
func TestARegistryOverlayReplacesByIdentityAndAdds(t *testing.T) {
	ov := t.TempDir()
	write(t, filepath.Join(ov, "coefficients", "cost-model-fabric.yaml"), fabricOverlay)
	base, err := Embedded()
	if err != nil {
		t.Fatal(err)
	}
	d, err := Open(Options{RegistryOverlays: []string{ov}})
	if err != nil {
		t.Fatal(err)
	}
	baseSet, _ := base.CoefficientSet("cost-model-fabric")
	set, _ := d.CoefficientSet("cost-model-fabric")
	if len(set.Coefficients) != len(baseSet.Coefficients)+1 {
		t.Fatalf("the overlay should add one entry: %d entries, the base has %d",
			len(set.Coefficients), len(baseSet.Coefficients))
	}
	if set.Coefficients[0].Value != 0.9 || set.Coefficients[0].Rationale != "an overlay's replacement" {
		t.Errorf("the same-identity entry was not replaced in place: %+v", set.Coefficients[0])
	}
	if baseSet.Coefficients[0].Value == 0.9 {
		t.Error("the overlay changed the base data")
	}
	if d.Registry.Source != SourceEmbedded || d.Registry.Hash != base.Registry.Hash ||
		len(d.Registry.Overlays) != 1 || d.Registry.Overlays[0].Path != ov ||
		d.Registry.CombinedHash == d.Registry.Hash || base.Registry.CombinedHash != base.Registry.Hash {
		t.Errorf("provenance: %+v (base %+v)", d.Registry, base.Registry)
	}
	if d.Registry.Overlays[0].Hash != Hash(map[string][]byte{"coefficients/cost-model-fabric.yaml": []byte(fabricOverlay)}) {
		t.Error("the overlay's hash is not the content hash of its files")
	}

	// An overlay entry the precedence cannot order against an existing one is refused once
	// combined (VAL-4): same name and method rank, and chip lists that overlap without being
	// the same, which no dimension of the precedence decides.
	bad := strings.Replace(fabricOverlay, "      scope: {fabric: [ethernet-100gbe], model: [qwen3-14b]}\n      rationale: an overlay's addition",
		"      scope: {fabric: [ethernet-100gbe], hardware: [h100, h200]}\n      rationale: an overlay's addition", 1)
	bad = strings.Replace(bad, "      scope: {fabric: [ethernet-100gbe]}\n      rationale: an overlay's replacement",
		"      scope: {fabric: [ethernet-100gbe], hardware: [h200, b200]}\n      rationale: an overlay's replacement", 1)
	write(t, filepath.Join(ov, "coefficients", "cost-model-fabric.yaml"), bad)
	if _, err := Open(Options{RegistryOverlays: []string{ov}}); err == nil || !strings.Contains(err.Error(), "VAL-4") {
		t.Errorf("an unordered pair made by an overlay was not refused: %v", err)
	}
}

// A catalog overlay replaces a whole model directory, adds a new model, and may not hold
// ledger files. A registry that no longer fits the combined catalog is refused.
func TestACatalogOverlay(t *testing.T) {
	base, err := Embedded()
	if err != nil {
		t.Fatal(err)
	}
	ov := t.TempDir()
	for _, f := range []string{"graph.yaml", "model.yaml"} {
		b, err := os.ReadFile(filepath.Join(repoDir, "catalog", "models", "qwen3-14b", f))
		if err != nil {
			t.Fatal(err)
		}
		body := strings.ReplaceAll(string(b), "qwen3-14b", "private-model")
		write(t, filepath.Join(ov, "models", "private-model", f), body)
	}
	d, err := Open(Options{CatalogOverlays: []string{ov}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.Model("private-model"); err != nil {
		t.Error(err)
	}
	if _, err := base.Model("private-model"); err == nil {
		t.Error("the base data gained the overlay's model")
	}
	if len(d.Models()) != len(base.Models())+1 {
		t.Errorf("models: %d, base %d", len(d.Models()), len(base.Models()))
	}

	// A model directory is replaced whole: an overlay's qwen3-14b with only a graph.yaml
	// leaves no model.yaml, and the combined catalog is refused.
	ov2 := t.TempDir()
	b, _ := os.ReadFile(filepath.Join(repoDir, "catalog", "models", "qwen3-14b", "graph.yaml"))
	write(t, filepath.Join(ov2, "models", "qwen3-14b", "graph.yaml"), string(b))
	if _, err := Open(Options{CatalogOverlays: []string{ov2}}); err == nil ||
		!strings.Contains(err.Error(), "models/qwen3-14b/: has a graph.yaml but no model.yaml") {
		t.Errorf("a model directory was not replaced whole: %v", err)
	}

	ov3 := t.TempDir()
	write(t, filepath.Join(ov3, "ledger", "published", "fit.yaml"), "units: []\n")
	if _, err := Open(Options{CatalogOverlays: []string{ov3}}); err == nil ||
		!strings.Contains(err.Error(), "ledger/published/fit.yaml: an overlay may not contain ledger files") {
		t.Errorf("an overlay holding ledger files was not refused: %v", err)
	}
	ov4 := t.TempDir()
	write(t, filepath.Join(ov4, "ledger", "x.yaml"), "x\n")
	if _, err := Open(Options{RegistryOverlays: []string{ov4}}); err == nil ||
		!strings.Contains(err.Error(), "an overlay may not contain ledger files") {
		t.Errorf("a registry overlay holding ledger files was not refused: %v", err)
	}
}

// The selected-entry report lists what lookups returned, by kind, and every registry file
// no reader loaded, for every reader: coefficients, acceptance and routing.
func TestTheSelectedEntryReport(t *testing.T) {
	d, err := Embedded()
	if err != nil {
		t.Fatal(err)
	}
	r := d.Report()
	if len(r.Selected) != 0 || len(r.Unloaded) != 14 {
		t.Fatalf("a fresh load selects nothing and has loaded no file: %+v", r)
	}
	// Every acceptance set is among the files no reader has loaded yet.
	fresh := strings.Join(r.Unloaded, " ")
	for _, f := range []string{"acceptance/inferencex-golden-al.yaml", "acceptance/internal-deployment-measurements.yaml",
		"acceptance/reflection-beam-dflash2.yaml"} {
		if !strings.Contains(fresh, f) {
			t.Errorf("%s is missing from the unloaded files of a fresh load", f)
		}
	}
	d.RecordCoefficient("cost-model-fabric", "fabric_bandwidth_efficiency", coefficient.Scope{Fabric: []string{"ib-400g"}}, "literature")
	acc := d.AcceptanceSets()
	// The acceptance sets are InferenceX's golden curves, the internal deployment measurements, the
	// published Beam DFlash2 values and the curves measured on a CPU at onboarding. The acceptance
	// reader loads every set it returns, so all of them leave the list.
	names := []string{}
	for _, a := range acc {
		names = append(names, a.Name)
	}
	if want := []string{"cpu-replay", "inferencex-golden-al", "internal-deployment-measurements", "reflection-beam-dflash2"}; !slices.Equal(names, want) {
		t.Fatalf("acceptance sets: %v, want %v", names, want)
	}
	p := acc[1].Profiles[0]
	d.RecordAcceptance(&acceptance.Resolution{Set: acc[0].Name, Profile: &p})
	d.RecordAcceptance(nil)
	r = d.Report()
	if len(r.Selected) != 2 || r.Selected[0].Kind != KindAcceptance || r.Selected[1].Kind != KindCoefficient ||
		r.Selected[1].File != "coefficients/cost-model-fabric.yaml" || r.Selected[0].Entry != p.Key().String() {
		t.Errorf("selected: %+v", r.Selected)
	}
	for _, f := range r.Unloaded {
		if f == "coefficients/cost-model-fabric.yaml" || f == "acceptance/inferencex-golden-al.yaml" {
			t.Errorf("%s was read and is reported unloaded", f)
		}
	}
	for _, f := range r.Unloaded {
		if f == "acceptance/internal-deployment-measurements.yaml" || f == "acceptance/reflection-beam-dflash2.yaml" {
			t.Errorf("%s was read by the acceptance reader and is reported unloaded", f)
		}
	}
	if len(r.Unloaded) != 9 || r.Unloaded[len(r.Unloaded)-1] != "routing/servingstudio-dsv41-flash.yaml" {
		t.Errorf("unloaded: %v", r.Unloaded)
	}
}

// An overlay file whose path differs from a base path only in letter case would leave the
// base entry in force while the hash says the overlay applied: it is refused, naming both.
func TestAnOverlayPathThatDiffersOnlyInCaseIsRefused(t *testing.T) {
	b, err := os.ReadFile(filepath.Join(repoDir, "catalog", "hardware", "h100.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	ov := t.TempDir()
	write(t, filepath.Join(ov, "hardware", "H100.yaml"), strings.Replace(string(b), "MemoryGiB: 79.1895752", "MemoryGiB: 200", 1))
	_, err = Open(Options{CatalogOverlays: []string{ov}})
	if err == nil || !strings.Contains(err.Error(), "hardware/H100.yaml") || !strings.Contains(err.Error(), "hardware/h100.yaml") ||
		!strings.Contains(err.Error(), "letter case") {
		t.Errorf("a case-only collision with a base hardware file was not refused: %v", err)
	}
	// A file at the exact path still replaces.
	ov2 := t.TempDir()
	write(t, filepath.Join(ov2, "hardware", "h100.yaml"), strings.Replace(string(b), "MemoryGiB: 79.1895752", "MemoryGiB: 200", 1))
	d, err := Open(Options{CatalogOverlays: []string{ov2}})
	if err != nil {
		t.Fatal(err)
	}
	if c, err := d.Chip("h100"); err != nil || c.MemoryGiB != 200 {
		t.Errorf("an exact-path overlay did not replace: %v %v", c, err)
	}
	// Networks and workloads are merged by path too.
	for _, kind := range []string{"networks", "workloads"} {
		entries, err := os.ReadDir(filepath.Join(repoDir, "catalog", kind))
		if err != nil || len(entries) == 0 {
			t.Fatalf("%s: %v", kind, err)
		}
		name := entries[0].Name()
		body, err := os.ReadFile(filepath.Join(repoDir, "catalog", kind, name))
		if err != nil {
			t.Fatal(err)
		}
		o := t.TempDir()
		write(t, filepath.Join(o, kind, strings.ToUpper(strings.TrimSuffix(name, ".yaml"))+".yaml"), string(body))
		if _, err := Open(Options{CatalogOverlays: []string{o}}); err == nil || !strings.Contains(err.Error(), "letter case") {
			t.Errorf("%s: a case-only collision was not refused: %v", kind, err)
		}
	}
}

// An overlay that changes a set's role or caveats, which the merge cannot apply, is refused
// naming the field; one that repeats them loads.
func TestARegistryOverlayThatChangesSetLevelFieldsIsRefused(t *testing.T) {
	base, err := os.ReadFile(filepath.Join(repoDir, "registry", "routing", "servingstudio-dsv41-flash.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	src := string(base)
	if !strings.Contains(src, "role: sensitivity\n") {
		t.Fatal("the routing set no longer has role: sensitivity")
	}
	open := func(body string) error {
		ov := t.TempDir()
		write(t, filepath.Join(ov, "routing", "servingstudio-dsv41-flash.yaml"), body)
		_, err := Open(Options{RegistryOverlays: []string{ov}})
		return err
	}
	if err := open(src); err != nil {
		t.Fatalf("an overlay that repeats the set's role and caveats is refused: %v", err)
	}
	err = open(strings.Replace(src, "role: sensitivity\n", "role: default\n", 1))
	if err == nil || !strings.Contains(err.Error(), "role") {
		t.Errorf("an overlay that changes role was not refused: %v", err)
	}
	err = open(strings.Replace(src, "caveats:\n", "caveats:\n- an added caveat\n", 1))
	if err == nil || !strings.Contains(err.Error(), "caveats") {
		t.Errorf("an overlay that changes caveats was not refused: %v", err)
	}
}

const fabricMethodOverlay = `kind: CoefficientSet
name: cost-model-fabric
coefficients:
  - fabric_bandwidth_efficiency:
      value: 0.95
      units: dimensionless
      method: literature
      fitted: false
      scope: {fabric: [ethernet-100gbe]}
      rationale: a published figure
      sources:
        - {kind: publication, cite: "an overlay's citation", role: primary}
`

// The same name and scope under a different method is a different coefficient (design
// §3.3), so an overlay may add it; the same name, scope and method replaces, as above. The
// cost model refuses a lookup that finds both methods, since ranking them is M2.
func TestAnOverlayMayAddTheSameNameAndScopeAtAnotherMethod(t *testing.T) {
	ov := t.TempDir()
	write(t, filepath.Join(ov, "coefficients", "cost-model-fabric.yaml"), fabricMethodOverlay)
	base, err := Embedded()
	if err != nil {
		t.Fatal(err)
	}
	d, err := Open(Options{RegistryOverlays: []string{ov}})
	if err != nil {
		t.Fatalf("the same name and scope at another method was refused: %v", err)
	}
	baseSet, _ := base.CoefficientSet("cost-model-fabric")
	set, _ := d.CoefficientSet("cost-model-fabric")
	if len(set.Coefficients) != len(baseSet.Coefficients)+1 {
		t.Errorf("the overlay should add one entry: %d, base %d", len(set.Coefficients), len(baseSet.Coefficients))
	}
}

// Overlays compose in the order given (design 3.3): a later overlay's entry with the identity of
// an earlier one replaces it. This is how a calibration's deviation overlay (an image or a month)
// is layered on its model's overlay: listed second, its values are the ones a run reads; listed
// first, the model's replace them.
func TestRegistryOverlaysComposeInOrderALaterEntryReplacesAnEarlierOne(t *testing.T) {
	model, deviation := t.TempDir(), t.TempDir()
	write(t, filepath.Join(model, "coefficients", "cost-model-fabric.yaml"), fabricOverlay)
	write(t, filepath.Join(deviation, "coefficients", "cost-model-fabric.yaml"),
		strings.Replace(fabricOverlay, "value: 0.7", "value: 0.6", 1))
	read := func(dirs ...string) float64 {
		d, err := Open(Options{RegistryOverlays: dirs})
		if err != nil {
			t.Fatal(err)
		}
		set, _ := d.CoefficientSet("cost-model-fabric")
		for _, e := range set.Coefficients {
			if e.Rationale == "an overlay's addition" {
				return e.Value
			}
		}
		t.Fatal("the overlay's entry is missing")
		return 0
	}
	if got := read(model, deviation); got != 0.6 {
		t.Errorf("model then deviation: %v, want the deviation's 0.6", got)
	}
	if got := read(deviation, model); got != 0.7 {
		t.Errorf("deviation then model: %v, want the model's 0.7", got)
	}
}

// A registry overlay reaches the layered core's namespace (coefficients/layered/) by the same
// rule as the other sets: a new layered set is added whole, an entry with the identity of one in
// an existing layered set replaces it in place (PREREG3 amendment 4 selects θ variant V1 this
// way). Before, an overlay's layered sets were parsed and silently dropped.
func TestARegistryOverlayReachesTheLayeredSets(t *testing.T) {
	base, err := Embedded()
	if err != nil {
		t.Fatal(err)
	}
	var r12m *coefficient.Set
	for _, s := range base.LayeredSets() {
		if s.Name == "h200-r12m" {
			r12m = s
		}
	}
	if r12m == nil {
		t.Fatal("no embedded h200-r12m")
	}
	e := r12m.Coefficients[0]
	repl := "kind: CoefficientSet\nname: h200-r12m\ncoefficients:\n  - " + e.Name + ":\n      value: 0.5\n      units: " + string(e.Units) +
		"\n      method: assumed\n      fitted: false\n      scope: {hardware: [h200]}\n      rationale: an overlay's replacement\n"
	ov := t.TempDir()
	write(t, filepath.Join(ov, "coefficients", "layered", "h200-tframe.yaml"), `kind: CoefficientSet
name: h200-tframe
coefficients:
  - t_frame:
      value: 0.75
      units: us_per_host_op
      method: assumed
      fitted: false
      scope: {hardware: [h200], host_cpu: [x86]}
      rationale: an overlay's new layered set
`)
	write(t, filepath.Join(ov, "coefficients", "layered", "h200-r12m.yaml"), repl)
	d, err := Open(Options{RegistryOverlays: []string{ov}})
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]*coefficient.Set{}
	for _, s := range d.LayeredSets() {
		got[s.Name] = s
	}
	if len(got) != len(base.LayeredSets())+1 || got["h200-tframe"] == nil || got["h200-tframe"].Coefficients[0].Value != 0.75 {
		t.Fatalf("the overlay's new layered set did not arrive: %d sets", len(got))
	}
	m := got["h200-r12m"]
	if m == nil || len(m.Coefficients) != len(r12m.Coefficients)+1 {
		t.Fatalf("the layered set should gain one entry (another method is another identity)")
	}
	if r12m.Coefficients[0].Value == 0.5 {
		t.Error("the overlay changed the base data")
	}
	// Same identity (name, scope, method): replaced in place.
	same := strings.Replace(repl, "method: assumed\n      fitted: false", "method: "+string(e.Method)+"\n      fitted: true", 1)
	same = strings.Replace(same, "      rationale:", "      sources:\n        - {kind: measured_case, cite: test, role: primary}\n      rationale:", 1)
	write(t, filepath.Join(ov, "coefficients", "layered", "h200-r12m.yaml"), same)
	d, err = Open(Options{RegistryOverlays: []string{ov}})
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range d.LayeredSets() {
		if s.Name == "h200-r12m" && (len(s.Coefficients) != len(r12m.Coefficients) || s.Coefficients[0].Value != 0.5) {
			t.Errorf("a same-identity layered entry was not replaced in place: %d entries, first %v", len(s.Coefficients), s.Coefficients[0].Value)
		}
	}
}
