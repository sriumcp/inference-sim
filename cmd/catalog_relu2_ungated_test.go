package cmd

import (
	"os"
	"path/filepath"
	"testing"

	"gopkg.in/yaml.v3"
)

// A relu2 expert is two matrices (up and down), not three: Nemotron-H builds its routed FusedMoE
// without a gate (is_act_and_mul=False), so a graph that leaves `ungated` off prices every expert
// at half again its weight. For Nemotron-3-Ultra that is 1.67 TB in place of the model's 1.1 TB,
// and a layout SGLang fits is refused for memory. The law: every catalog graph of the NemotronH
// architecture states its routed-expert nodes ungated.
func TestCatalogNemotronHRoutedExpertsAreUngated(t *testing.T) {
	graphs, err := filepath.Glob("../substrate/catalog/models/*/graph.yaml")
	if err != nil || len(graphs) == 0 {
		t.Fatalf("no catalog graphs found: %v", err)
	}
	checked := 0
	for _, path := range graphs {
		body, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		var g struct {
			Global     struct{ Architecture string } `yaml:"global"`
			LayerKinds []struct {
				ID    string `yaml:"id"`
				Nodes []struct {
					Op      string `yaml:"op"`
					Role    string `yaml:"role"`
					Shared  bool   `yaml:"shared"`
					Ungated bool   `yaml:"ungated"`
				} `yaml:"nodes"`
			} `yaml:"layer_kinds"`
		}
		if err := yaml.Unmarshal(body, &g); err != nil {
			t.Fatalf("%s: %v", path, err)
		}
		if g.Global.Architecture != "NemotronHForCausalLM" {
			continue
		}
		for _, k := range g.LayerKinds {
			for _, n := range k.Nodes {
				if n.Op != "GroupedGEMM" || n.Shared || n.Role != "experts" {
					continue
				}
				checked++
				if !n.Ungated {
					t.Errorf("%s: layer kind %q routed experts are priced gated; Nemotron-H's relu2 experts hold no gate matrix", path, k.ID)
				}
			}
		}
	}
	if checked == 0 {
		t.Fatal("no NemotronH routed-expert node found; the test checks nothing")
	}
}
