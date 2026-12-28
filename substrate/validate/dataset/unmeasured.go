package dataset

import (
	"fmt"

	"github.com/inference-sim/inference-sim/substrate/contracts/spec/model"
)

// Quantity is something a model's weights decide and no configuration file states, so it is
// measured once, when the model is onboarded.
type Quantity string

const (
	// ExpertUse is how unevenly the model picks its routed experts (model.Identity.ExpertUse).
	ExpertUse Quantity = "expert use"
	// AcceptRate is how many drafted tokens the model accepts, per target and drafter
	// (acceptance.Profile).
	AcceptRate Quantity = "accept rate"
)

// Unmeasured is a model of the catalog that lacks one of these measurements.
type Unmeasured struct {
	Model    string
	Quantity Quantity
	// Drafter is the drafter an accept rate is missing for: "" for the model's own draft layer.
	Drafter string
}

func (u Unmeasured) String() string {
	if u.Quantity == ExpertUse {
		return fmt.Sprintf("%s: %s is not measured, so the layered core takes the median of the models measured", u.Model, u.Quantity)
	}
	with := "its own draft layer"
	if u.Drafter != "" {
		with = u.Drafter
	}
	return fmt.Sprintf("%s: %s with %s is not measured, so a run borrows one and records it, or states its own", u.Model, u.Quantity, with)
}

// FindUnmeasured lists, by model name, every measurement of onboarding that is missing: expert use
// for a model with routed experts, and an accept rate for every drafter a model lists. An accept
// rate counts when a profile is keyed to that model and drafter, whatever its draft length and
// traffic. A separate drafter's own entry is not a model to onboard; its targets are.
func FindUnmeasured(c *Catalog, r *Registry) []Unmeasured {
	type pair struct{ model, drafter string }
	accepted := map[pair]bool{}
	for _, set := range r.Acceptance {
		for _, p := range set.Profiles {
			accepted[pair{p.Model, p.Drafter}] = true
		}
	}
	var out []Unmeasured
	for _, name := range sortedKeys(c.Identities) {
		id, g := c.Identities[name], c.Models[name]
		if len(id.Targets) > 0 || g == nil {
			continue
		}
		if id.ExpertUse == nil && routesExperts(g) {
			out = append(out, Unmeasured{Model: name, Quantity: ExpertUse})
		}
		for _, d := range id.Drafters {
			if d == model.InGraphSpeculator {
				d = ""
			}
			if !accepted[pair{name, d}] {
				out = append(out, Unmeasured{Model: name, Quantity: AcceptRate, Drafter: d})
			}
		}
	}
	return out
}

func routed(n model.Node) bool { return n.Op == model.OpGroupedGEMM && !n.IsSharedExpert() }

func routesExperts(g *model.Graph) bool {
	found := false
	g.EachNode(func(_ string, n model.Node) { found = found || routed(n) })
	return found
}

// checkExpertUse holds each graph to its model.yaml: a routed node states the measured spread, and
// none where model.yaml states none. The deriver copies the value; a graph edited by hand, or not
// derived again after a measurement, fails here.
func checkExpertUse(c *Catalog) []Problem {
	var out []Problem
	for _, name := range sortedKeys(c.Identities) {
		id, g := c.Identities[name], c.Models[name]
		if g == nil {
			continue
		}
		var want, growth float64
		if id.ExpertUse != nil {
			want, growth = id.ExpertUse.RoutingSpread, id.ExpertUse.RoutingGrowth
			if !routesExperts(g) {
				out = append(out, Problem{"models/" + name + "/model.yaml", "states expert_use, but its graph routes no experts"})
			}
		}
		g.EachNode(func(at string, n model.Node) {
			if routed(n) && (n.RoutingSpread != want || n.RoutingGrowth != growth) {
				out = append(out, Problem{"models/" + name + "/graph.yaml", fmt.Sprintf("%s: routing_spread is %v and routing_growth %v, but expert_use in model.yaml gives %v and %v; derive the graph again",
					at, n.RoutingSpread, n.RoutingGrowth, want, growth)})
			}
		})
	}
	return out
}
