package dataset

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/inference-sim/inference-sim/substrate/contracts/spec/acceptance"
	"github.com/inference-sim/inference-sim/substrate/contracts/spec/model"
)

// onboarded is a catalog of one mixture-of-experts model with a draft layer of its own and a
// separate drafter, both measured, and the registry that measures them.
func onboarded(spread float64) (*Catalog, *Registry) {
	yes := true
	graph := func() *model.Graph {
		g := &model.Graph{Speculator: &model.Speculator{}}
		g.LayerKinds = []model.LayerKind{{Nodes: []model.Node{
			{Op: model.OpGroupedGEMM, Experts: 64, TopK: 4, RoutingSpread: spread},
			{Op: model.OpGroupedGEMM, Experts: 1, TopK: 1, Shared: &yes},
		}}}
		return g
	}
	var use *model.ExpertUse
	if spread > 0 {
		use = &model.ExpertUse{RoutingSpread: spread}
	}
	c := &Catalog{
		Identities: map[string]*model.Identity{
			"moe":     {Name: "moe", ExpertUse: use, Drafters: []string{model.InGraphSpeculator, "drafter"}},
			"drafter": {Name: "drafter", Targets: []string{"moe"}},
			"dense":   {Name: "dense"},
		},
		Models: map[string]*model.Graph{"moe": graph(), "drafter": {}, "dense": {}},
	}
	r := &Registry{Acceptance: map[string]*acceptance.ProfileSet{"measured": {Profiles: []acceptance.Profile{
		{Model: "moe", NumSpecTokens: 3}, {Model: "moe", Drafter: "drafter", NumSpecTokens: 1},
	}}}}
	return c, r
}

func lines(us []Unmeasured) string {
	var out []string
	for _, u := range us {
		out = append(out, fmt.Sprintf("%s|%s|%s", u.Model, u.Quantity, u.Drafter))
	}
	return strings.Join(out, " ")
}

// A model is named exactly for what it lacks, and measuring that one thing takes the line away.
func TestEveryMissingMeasurementIsNamedAndNothingElse(t *testing.T) {
	c, r := onboarded(.5)
	if got := FindUnmeasured(c, r); len(got) != 0 {
		t.Fatalf("a measured model is listed: %v", got)
	}
	all := r.Acceptance["measured"].Profiles
	for _, x := range []struct {
		name   string
		spread float64
		keep   []int
		want   string
	}{
		{"no expert use", 0, []int{0, 1}, "moe|expert use|"},
		{"no rate for its own layer", .5, []int{1}, "moe|accept rate|"},
		{"no rate for the separate drafter", .5, []int{0}, "moe|accept rate|drafter"},
		{"nothing measured", 0, nil, "moe|expert use| moe|accept rate| moe|accept rate|drafter"},
	} {
		c, r := onboarded(x.spread)
		var kept []acceptance.Profile
		for _, i := range x.keep {
			kept = append(kept, all[i])
		}
		r.Acceptance["measured"].Profiles = kept
		if got := lines(FindUnmeasured(c, r)); got != x.want {
			t.Errorf("%s: listed %q, want %q", x.name, got, x.want)
		}
	}
}

// Another model's measurement never stands for this one.
func TestAMeasurementOfAnotherModelDoesNotCount(t *testing.T) {
	c, r := onboarded(.5)
	for i := range r.Acceptance["measured"].Profiles {
		r.Acceptance["measured"].Profiles[i].Model = "dense"
	}
	if got := lines(FindUnmeasured(c, r)); got != "moe|accept rate| moe|accept rate|drafter" {
		t.Errorf("listed %q", got)
	}
}

// The graph repeats model.yaml's measured expert use; a value changed in one place only is refused.
func TestTheGraphMustRepeatTheMeasuredExpertUse(t *testing.T) {
	for _, spread := range []float64{0, .5} {
		c, _ := onboarded(spread)
		if got := checkExpertUse(c); len(got) != 0 {
			t.Fatalf("spread %v in both places is refused: %v", spread, got)
		}
		c.Models["moe"].LayerKinds[0].Nodes[0].RoutingSpread = .7
		if got := checkExpertUse(c); len(got) != 1 || !strings.Contains(got[0].Message, "derive the graph again") {
			t.Errorf("a graph that states 0.7 against %v in model.yaml: %v", spread, got)
		}
	}
	c, _ := onboarded(0)
	c.Identities["dense"].ExpertUse = &model.ExpertUse{RoutingSpread: .5}
	if got := checkExpertUse(c); !slices.ContainsFunc(got, func(p Problem) bool { return strings.Contains(p.Message, "routes no experts") }) {
		t.Errorf("expert use of a model without experts is accepted: %v", got)
	}
}
