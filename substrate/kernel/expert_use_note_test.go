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
					nodes[j].RoutingSpread, nodes[j].RoutingGrowth = spread, 0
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

// GIVEN a routed expert's stated use: none, the typical, every expert alike, or a measurement
// WHEN the layered core asks what to price
// THEN none is the typical, "every expert alike" is uniform (0), a measurement is itself, and the typical lies among the
// catalog's own measurements, as many base models below it as above.
func TestAnUncountedModelIsPricedWithTheTypicalExpertUse(t *testing.T) {
	for stated, want := range map[float64]float64{0: model.TypicalSpread, model.TypicalSpread: model.TypicalSpread, model.UniformSpread: 0, 0.33: 0.33} {
		if got := model.SpreadUsed(stated); got != want {
			t.Errorf("stated %v: priced with %v, want %v", stated, got, want)
		}
	}
	d, err := load.Embedded()
	if err != nil {
		t.Fatal(err)
	}
	below, above := map[float64]bool{}, map[float64]bool{} // the quantizations of one model state one value
	for _, name := range d.Models() {
		m, err := d.Model(name)
		if err != nil {
			t.Fatal(err)
		}
		for _, kind := range m.LayerKinds {
			for i := range kind.Nodes {
				switch s := kind.Nodes[i].RoutingSpread; {
				case s > model.TypicalSpread:
					above[s] = true
				case s > 0 && s < model.TypicalSpread:
					below[s] = true
				}
			}
		}
	}
	if len(below) != len(above) {
		t.Errorf("%d measured values lie below the typical %v and %d above: take their median again", len(below), model.TypicalSpread, len(above))
	}
}
