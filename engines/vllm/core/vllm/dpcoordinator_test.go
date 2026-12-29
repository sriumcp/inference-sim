package vllm

import (
	"testing"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine"
)

// GIVEN two ranks of one request each, whose counts the clients know
// WHEN a request ends on the first rank and the clients read the counts some milliseconds later
// THEN they still hold it until 50 ms after the step, or 100 ms after the last publication where that is later, and a step that
// changes them meanwhile lets the ones before it out first.
func TestTheCoordinatorPublishesLate(t *testing.T) {
	const ms = 1000
	one, none := [3]float64{0, 1, 0}, [3]float64{}
	var seen [][3]float64
	c := newDPCoordinator(2, 100*ms)
	at := func(t engine.Time) [2]float64 {
		c.advance(t, func(p [][3]float64) { seen = p })
		return [2]float64{seen[0][1], seen[1][1]}
	}
	c.report(1000*ms, [][3]float64{one, one})
	if got := at(1050 * ms); got != [2]float64{1, 1} {
		t.Fatalf("50 ms after the first counts the clients see %v", got)
	}
	c.report(2000*ms, [][3]float64{none, one})
	if got := at(2012 * ms); got != [2]float64{1, 1} {
		t.Errorf("12 ms after the request ended the clients see %v", got)
	}
	if got := at(2050 * ms); got != [2]float64{0, 1} {
		t.Errorf("50 ms after it ended the clients see %v", got)
	}
	c.report(2060*ms, [][3]float64{one, one})
	if got := at(2149 * ms); got != [2]float64{0, 1} {
		t.Errorf("99 ms after the last publication the clients see %v", got)
	}
	if got := at(2150 * ms); got != [2]float64{1, 1} {
		t.Errorf("100 ms after the last publication the clients see %v", got)
	}
	c.report(3000*ms, [][3]float64{none, one})
	c.report(3020*ms, [][3]float64{none, none})
	if got := at(3021 * ms); got != [2]float64{0, 1} {
		t.Errorf("when the second step's counts came the clients see %v, not the first step's", got)
	}
	if got := at(3121 * ms); got != [2]float64{0, 0} {
		t.Errorf("and a publication later %v", got)
	}
}
