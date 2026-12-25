package latencykernel

import (
	"fmt"
	"strings"
	"testing"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/contracts/spec/model"
	"github.com/inference-sim/inference-sim/substrate/load"
)

// This core prices uniform expert use whatever the catalog measures (inference-sim#3205): the
// measured value moves no price, and a pool whose catalog holds one says that it is left out.
func TestAMeasuredExpertUseMovesNoPriceAndIsSaid(t *testing.T) {
	d, err := load.Embedded()
	if err != nil {
		t.Fatal(err)
	}
	pool := func(spread float64) (*Kernel, string) {
		in := planCase(t, d, "minimax-m2.5", "b200", 1, "tp: 4, pp: 1, dp: 1", func(*plan.Lowered) {})
		g := *in.Model
		g.LayerKinds = append([]model.LayerKind(nil), g.LayerKinds...)
		for i := range g.LayerKinds {
			nodes := append([]model.Node(nil), g.LayerKinds[i].Nodes...)
			for j := range nodes {
				if nodes[j].Op == model.OpGroupedGEMM && !nodes[j].IsSharedExpert() {
					nodes[j].RoutingSpread = spread
				}
			}
			g.LayerKinds[i].Nodes = nodes
		}
		in.Model = &g
		k := newKernel(t, in)
		said := ""
		for _, a := range k.assumptions {
			if a.Name == "expert_use" {
				said += a.Scope
			}
		}
		return k, said
	}
	plain, said := pool(0)
	if said != "" {
		t.Errorf("a model with no measured expert use says %q", said)
	}
	want := pricesOf(plain)
	for _, spread := range []float64{0.05, 0.47} {
		k, said := pool(spread)
		if pricesOf(k) != want {
			t.Errorf("spread %v moves a price of the standard core", spread)
		}
		if !strings.Contains(said, fmt.Sprintf("(routing_spread %v) is not used", spread)) {
			t.Errorf("spread %v: the pool says %q", spread, said)
		}
	}
}
