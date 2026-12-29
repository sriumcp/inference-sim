package engine

import (
	"fmt"
	"slices"
	"testing"
)

// GIVEN four ranks behind one client, whose published counts do not move while it places several requests
// WHEN the counts say every rank is empty, and when they say one rank is
// THEN up to v0.24 every request goes to the first rank of an equal four, from v0.25 to each in turn; and a lone empty rank takes
// them all up to v0.26, while from v0.27 the client counts its own and stops once that rank holds as many as the others.
func TestOlderClientsPlaceByThePublishedCounts(t *testing.T) {
	place := func(rule BalancingRule, counts [][3]float64) (ranks []int) {
		lb := NewLoadBalancers(4, 1)
		lb.Rule = rule
		for i := range 3 {
			lb.Publish(counts)
			ranks = append(ranks, lb.Choose(fmt.Sprint(i)))
		}
		return ranks
	}
	empty, two := [3]float64{}, [3]float64{0, 2, 0}
	for _, c := range []struct {
		release    string
		rule       BalancingRule
		equal, gap []int
	}{
		{"v0.24", BalancingRule{Snapshot: true, FixedStart: true}, []int{0, 0, 0}, []int{3, 3, 3}},
		{"v0.26", BalancingRule{Snapshot: true}, []int{0, 1, 2}, []int{3, 3, 3}},
		{"v0.27", BalancingRule{}, []int{0, 1, 2}, []int{3, 3, 2}},
	} {
		if got := place(c.rule, [][3]float64{empty, empty, empty, empty}); !slices.Equal(got, c.equal) {
			t.Errorf("%s: equal ranks take %v, want %v", c.release, got, c.equal)
		}
		if got := place(c.rule, [][3]float64{two, two, two, empty}); !slices.Equal(got, c.gap) {
			t.Errorf("%s: beside an empty rank they go to %v, want %v", c.release, got, c.gap)
		}
	}
}
