// Original to blis-vllm.

package lowering

import (
	"regexp"
	"testing"

	"github.com/inference-sim/inference-sim/substrate/contracts/spec/kernelimpls"
	"github.com/inference-sim/inference-sim/substrate/contracts/spec/model"
)

// The layered coverage table (engines/vllm/kernel_impls_layered.json) answers the catalog: every
// primitive a catalog model's graph holds, and every attention backend the engine selects for a
// catalog shape on H200 and B200 (the oracle's attention_backends.json.gz), has a row.

const layeredTablePath = "../../kernel_impls_layered.json"

// primitivesOfOp is the lowered primitive each graph operation launches.
var primitivesOfOp = map[model.Op][]string{
	model.OpGEMM:            {"gemm"},
	model.OpGroupedGEMM:     {"moe.grouped_gemm"},
	model.OpAttention:       {"attention.prefill", "attention.decode"},
	model.OpRecurrentUpdate: {"recurrent.update"},
	model.OpElementwise:     {"elementwise"},
	model.OpGather:          {"gather"},
	model.OpAllReduce:       {"all_reduce"},
	model.OpAllGather:       {"all_gather"},
	model.OpReduceScatter:   {"reduce_scatter"},
	model.OpAll2All:         {"all2all"},
}

var layeredArchs = []string{"sm_90a", "sm_100a"}

func TestEveryCatalogOperationHasALayeredRowOnH200AndB200(t *testing.T) {
	tab, err := kernelimpls.Load(layeredTablePath)
	if err != nil {
		t.Fatal(err)
	}
	have := map[[2]string]bool{}
	for _, r := range tab.Implementations {
		have[[2]string{r.Primitive, r.TargetArch}] = true
	}
	seen := map[model.Op]bool{}
	for _, name := range data.Models() {
		g, err := data.Model(name)
		if err != nil {
			t.Fatal(err)
		}
		var nodes []model.Node
		for _, lk := range g.LayerKinds {
			nodes = append(nodes, lk.Nodes...)
		}
		nodes = append(nodes, g.Head...)
		nodes = append(nodes, g.Embedding...)
		if sp := g.Speculator; sp != nil {
			nodes = append(nodes, sp.Embedding...)
			nodes = append(nodes, sp.Head...)
			nodes = append(nodes, sp.SequentialHead...)
		}
		for _, n := range nodes {
			prims, ok := primitivesOfOp[n.Op]
			if !ok {
				t.Errorf("%s: node %q is operation %q, which launches no known primitive", name, n.Role, n.Op)
				continue
			}
			seen[n.Op] = true
			for _, p := range prims {
				for _, a := range layeredArchs {
					if !have[[2]string{p, a}] {
						t.Errorf("%s: %s %q lowers to %s, which has no layered row for %s", name, n.Op, n.Role, p, a)
					}
				}
			}
		}
	}
	if len(seen) < 5 {
		t.Fatalf("the catalog's graphs hold only %d operations; the walk is not reading them", len(seen))
	}
}

var backendWord = regexp.MustCompile(`\b[A-Z][A-Z0-9_]{2,}\b`)

// Every backend the engine selects for a catalog attention shape on capability 9.0 or 10.0 is
// named by a layered attention row's selection for that architecture: the coverage of attention follows the engine's
// own choices, not a hand-picked list.
func TestEveryAttentionBackendTheEngineSelectsHasALayeredRow(t *testing.T) {
	tab, err := kernelimpls.Load(layeredTablePath)
	if err != nil {
		t.Fatal(err)
	}
	named := map[[2]string]bool{} // (architecture, backend)
	for _, r := range tab.Implementations {
		if r.Primitive == "attention.decode" || r.Primitive == "attention.prefill" {
			for _, w := range backendWord.FindAllString(r.Selection, -1) {
				named[[2]string{r.TargetArch, w}] = true
			}
		}
	}
	archOf := map[string]string{"9.0": "sm_90a", "10.0": "sm_100a"}
	_, qs := attentionQueryDomain(t)
	rows, err := attentionBackends()
	if err != nil {
		t.Fatal(err)
	}
	selected := map[[2]string]bool{}
	for _, q := range qs {
		arch, ok := archOf[q.Capability]
		if !ok {
			continue
		}
		if a := rows[q.key()]; a.Selected != "" {
			selected[[2]string{arch, a.Selected}] = true
		}
	}
	if len(selected) == 0 {
		t.Fatal("the engine selects no attention backend for any catalog shape on 9.0 or 10.0")
	}
	for b := range selected {
		if !named[b] {
			t.Errorf("the engine selects attention backend %s on %s for a catalog shape; no layered attention row for %s names it", b[1], b[0], b[0])
		}
	}
}
