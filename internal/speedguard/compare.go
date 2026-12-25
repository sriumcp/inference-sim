package speedguard

import (
	"fmt"
	"math"
	"slices"
)

// Timing is one case's comparison of two builds: the median processor time of each, in seconds,
// and the runs it rests on.
type Timing struct {
	Case       string
	Base, Head float64
	Runs       int
}

// Ratio is the changed build's time over the base build's.
func (t Timing) Ratio() float64 { return t.Head / t.Base }

func (t Timing) String() string {
	return fmt.Sprintf("%-46s %7.3f s  %7.3f s  x%.3f  (%d runs each)", t.Case, t.Base, t.Head, t.Ratio(), t.Runs)
}

// Clock runs a case once on one build and returns the processor time it took, in seconds.
type Clock func(c Case, head bool) (float64, error)

// rounds is how many times in a row, at separate moments, a case must be over the tolerance.
const rounds = 3

// Compare times every case on both builds and returns the timings, in case order, and the names of
// the cases whose changed build is slower by more than the tolerance. Within a round the two builds
// take turns, and swap who goes first, so a machine that slows down slows both. A shared machine
// still has bad moments longer than a round, so a case over the tolerance is timed afresh after all
// the others, three times as often, and is called slower only if it is over in every round.
func Compare(cases []Case, clock Clock, reps int, tolerance float64) (timings []Timing, slower []string, err error) {
	timings = make([]Timing, len(cases))
	open := make([]int, len(cases))
	for i := range cases {
		open[i] = i
	}
	for round := range rounds {
		runs := reps
		if round > 0 {
			runs = 3 * reps
		}
		var over []int
		for _, i := range open {
			t, err := turns(cases[i], clock, runs)
			if err != nil {
				return nil, nil, err
			}
			timings[i] = t
			if t.Ratio() > 1+tolerance {
				over = append(over, i)
			}
		}
		open = over
	}
	for _, i := range open {
		slower = append(slower, cases[i].Name)
	}
	return timings, slower, nil
}

// turns times one case runs times on each build, in turn.
func turns(c Case, clock Clock, runs int) (Timing, error) {
	var base, head []float64
	for i := range runs {
		for turn := range 2 {
			isHead := (i+turn)%2 == 1
			s, err := clock(c, isHead)
			if err != nil {
				return Timing{}, err
			}
			if isHead {
				head = append(head, s)
			} else {
				base = append(base, s)
			}
		}
	}
	return Timing{Case: c.Name, Base: median(base), Head: median(head), Runs: runs}, nil
}

// Together is the geometric mean of the timings' ratios: how much slower the changed build is over
// all the cases.
func Together(timings []Timing) float64 {
	logs := 0.0
	for _, t := range timings {
		logs += math.Log(t.Ratio())
	}
	return math.Exp(logs / float64(len(timings)))
}

func median(v []float64) float64 {
	s := slices.Sorted(slices.Values(v))
	n := len(s)
	return (s[(n-1)/2] + s[n/2]) / 2
}
