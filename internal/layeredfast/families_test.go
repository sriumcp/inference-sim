package layeredfast

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"testing"

	"gopkg.in/yaml.v3"

	"github.com/inference-sim/inference-sim/engines/vllm/core/kernelmodel"
	latencykernel "github.com/inference-sim/inference-sim/substrate/kernel"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered"
)

// family is one catalog model on the vLLM engine, derived: every graph under
// substrate/catalog/models is tried on the layered core (not listed by hand). A family the core
// lowers carries the deployment that opened (doc); one it refuses carries its refusal.
type family struct {
	name, model, arch string
	doc               string // the deployment that lowered; empty when refused
	refusal           string // why the layered core refuses the model on every deployment tried
	typed             bool   // the refusal is the core's typed MissingLayerError or a layer-N lowering refusal
}

const catalogModels = "../../substrate/catalog/models"

// scenarioDoc is a one-node deployment of model on the layered core at tp on hardware's chips, with the engine
// block eng.
func scenarioDoc(model, hardware string, tp int, eng string) string {
	return fmt.Sprintf(`kind: Scenario
name: f
model: %s
engine: {kind: vllm}
cluster: {hardware: %s, nodes: 1, gpus_per_node: 8}
`+coeffs+`---
kind: Deployment
name: f
pricing: {core: layered}
pools:
  - role: colocated
    nodes: 1
    parallel: {tp: %d, pp: 1, dp: 1}
    engine: {%s}
`, model, hardware, tp, eng)
}

// ladder is the deployments tried, in order, for a catalog model with no fixture: one H200 node
// at tp 1, 2, 4, 8, each with the default cache and with an fp8 KV cache, then one B200 node at tp 4 and 8 (MiniMax-M3).
func ladder(model string) []string {
	const base = "max_num_seqs: 1024, max_num_batched_tokens: 8192, enable_prefix_caching: false, max_model_len: 131072"
	var out []string
	for _, tp := range []int{1, 2, 4, 8} {
		out = append(out, scenarioDoc(model, "h200", tp, base), scenarioDoc(model, "h200", tp, base+", kv_cache_dtype: fp8"))
	}
	for _, tp := range []int{4, 8} {
		out = append(out, scenarioDoc(model, "b200", tp, base+", kv_cache_dtype: fp8"))
	}
	return out
}

// repos is the embedded catalog and registry, opened once: opening checks every file, and no law here reads the report of
// selected entries a Data carries.
var repos = sync.OnceValue(kernelmodel.DefaultRepos)

// openDoc opens doc's deployment on the vLLM engine.
func openDoc(doc string) (*latencykernel.Layered, error) {
	dir, err := os.MkdirTemp("", "layeredfast")
	if err != nil {
		return nil, err
	}
	defer func() { _ = os.RemoveAll(dir) }()
	if err := os.WriteFile(filepath.Join(dir, "s.yaml"), []byte(doc), 0o644); err != nil {
		return nil, err
	}
	r := repos()
	r.Scenarios = dir
	m, err := kernelmodel.Open("s.yaml", r)
	if err != nil {
		return nil, err
	}
	k, ok := m.Kernel().(*latencykernel.Layered)
	if !ok {
		return nil, fmt.Errorf("the kernel is %T, not the layered core", m.Kernel())
	}
	return k, nil
}

var layerRefusal = regexp.MustCompile(`^layer [1-6] \(`)

// typedRefusal is whether err is a refusal the layered core states by layer: its MissingLayerError
// or a "layer N (...)" lowering refusal. Any other error is a deployment the ladder got wrong.
func typedRefusal(err error) bool {
	var m *layered.MissingLayerError
	return errors.As(err, &m) || layerRefusal.MatchString(err.Error())
}

var (
	derivedOnce sync.Once
	derived     []family
	derivedErr  error
)

// derive tries every catalog graph on the layered core. A model with a fixture is held on the
// fixture's deployment (and every other fixture of it); the rest on the first deployment of the
// ladder that lowers. Reading the catalog and opening are pure, so it is done once.
func derive(t *testing.T) []family {
	t.Helper()
	derivedOnce.Do(func() {
		ents, err := os.ReadDir(catalogModels)
		if err != nil {
			derivedErr = err
			return
		}
		byModel := map[string][]fixture{}
		for _, f := range fixtures {
			m := regexp.MustCompile(`(?m)^model: (\S+)$`).FindStringSubmatch(f.doc)[1]
			byModel[m] = append(byModel[m], f)
		}
		for _, e := range ents {
			if !e.IsDir() {
				continue
			}
			model := e.Name()
			var g struct {
				Global struct {
					Architecture string `yaml:"architecture"`
				} `yaml:"global"`
			}
			b, err := os.ReadFile(filepath.Join(catalogModels, model, "graph.yaml"))
			if err != nil {
				derivedErr = err
				return
			}
			if err := yaml.Unmarshal(b, &g); err != nil {
				derivedErr = fmt.Errorf("%s: %w", model, err)
				return
			}
			fam := family{name: model, model: model, arch: g.Global.Architecture}
			docs := ladder(model)
			for _, f := range byModel[model] {
				docs = []string{f.doc}
				break
			}
			var firstErr error
			for _, d := range docs {
				if _, err := openDoc(d); err != nil {
					if firstErr == nil || strings.Contains(err.Error(), "kv_cache_dtype") {
						firstErr = err
					}
					continue
				}
				fam.doc = d
				break
			}
			if fam.doc == "" {
				fam.refusal, fam.typed = firstErr.Error(), typedRefusal(firstErr)
			}
			derived = append(derived, fam)
			for i, f := range byModel[model] {
				if i == 0 {
					continue // the model's first fixture is its deployment above
				}
				derived = append(derived, family{name: f.name, model: model, arch: f.arch, doc: f.doc})
			}
		}
	})
	if derivedErr != nil {
		t.Fatal(derivedErr)
	}
	return derived
}

// lowerable are the derived families the layered core lowers.
func lowerable(t *testing.T) []family {
	t.Helper()
	var out []family
	for _, f := range derive(t) {
		if f.doc != "" {
			out = append(out, f)
		}
	}
	return out
}

// open is the layered kernel of f's deployment.
func open(t *testing.T, f family) *latencykernel.Layered {
	t.Helper()
	k, err := openDoc(f.doc)
	if err != nil {
		t.Fatalf("%s: %v", f.name, err)
	}
	return k
}

// GIVEN every graph of the catalog WHEN each is tried on the layered core THEN it lowers or is
// refused with a refusal the core states by layer (its typed MissingLayerError or a layer-N
// lowering refusal): none is skipped, none fails for a reason the ladder owes, and the table of
// refusals is logged by architecture. At least one family lowers.
func TestEveryCatalogGraphLowersOrIsRefusedWithAReason(t *testing.T) {
	refused := map[string][]string{}
	nLow := 0
	for _, f := range derive(t) {
		switch {
		case f.doc != "":
			nLow++
		case !f.typed:
			t.Errorf("%s (%s): refused with an error that is not a layer refusal: %s", f.name, f.arch, f.refusal)
		default:
			key := f.arch + ": " + f.refusal
			refused[key] = append(refused[key], f.name)
		}
	}
	var keys []string
	for k := range refused {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		t.Logf("refused: %s [%d models: %s]", k, len(refused[k]), strings.Join(refused[k], ", "))
	}
	if nLow == 0 {
		t.Fatalf("no catalog model lowers onto the layered core: the derivation is broken")
	}
	t.Logf("%d families lower, %d architectures refused", nLow, len(keys))
}

// GIVEN the architectures the engine lowers onto the layered core (read from lowerForward's
// source) WHEN the catalog's families are derived THEN each has at least one lowerable family: a
// newly lowered architecture is held by every law here as soon as a catalog model of it opens,
// and fails until one does.
func TestEveryLoweredArchitectureHasALowerableFamily(t *testing.T) {
	has := map[string]bool{}
	for _, f := range lowerable(t) {
		has[f.arch] = true
	}
	for _, a := range loweredArchs(t) {
		if !has[a] {
			t.Errorf("%s is lowered onto the layered core but no catalog model of it opens on it: no law holds it (DESIGN_R4 §2.9); add a fixture", a)
		}
	}
	for a := range has {
		if !contains(loweredArchs(t), a) {
			t.Errorf("%s lowers but is not in lowerForward's switch: the source scan is broken", a)
		}
	}
}

func contains(xs []string, x string) bool {
	for _, y := range xs {
		if y == x {
			return true
		}
	}
	return false
}

// GIVEN a lowerable family WHEN the laws enumerate cases THEN it is one: every family that opens
// is a case of every law below by construction (they range over lowerable), so a family with no
// case cannot exist; this holds the count to the derivation.
func TestEveryLowerableFamilyIsACase(t *testing.T) {
	seen := map[string]bool{}
	for _, f := range lowerable(t) {
		if seen[f.name] {
			t.Errorf("%s is two cases", f.name)
		}
		seen[f.name] = true
	}
	for _, f := range derive(t) {
		if f.doc != "" && !seen[f.name] {
			t.Errorf("%s lowers but is no case", f.name)
		}
	}
	docs := map[string]bool{}
	for _, f := range lowerable(t) {
		docs[f.doc] = true
	}
	for _, fx := range fixtures {
		if !docs[fx.doc] {
			t.Errorf("fixture %s is not a lowerable case: it no longer opens", fx.name)
		}
	}
}
