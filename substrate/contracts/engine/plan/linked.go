package plan

import (
	"math"
	"slices"
)

// LaunchEnds is how an entry's launches meet the ones around them: whether the first is launched with CUDA's programmatic stream
// serialization, and whether the last calls cudaTriggerProgrammaticLaunchCompletion. Between a kernel that triggers and one
// launched so, the front end prepares the second while the first runs. FirstUpTo and LastUpTo are the most tokens at which each
// holds, where the kernel changes with them; 0 is every step.
type LaunchEnds struct {
	First, Last         bool
	FirstUpTo, LastUpTo int
}

// LinkLaunches states up to how many tokens of a captured step each entry's first launch is a dependent one
// (LoweredLayer.Linked): the kernel before it on the default stream is the last of the nearest entry the step runs there.
func LinkLaunches(ls []LoweredLayer, ends func(*LoweredLayer) LaunchEnds) {
	of := make([]LaunchEnds, len(ls))
	for i := range ls {
		of[i] = ends(&ls[i])
	}
	for i := range ls {
		l := &ls[i]
		if e := of[i]; asideUpTo(l) == 0 && !l.Eager && e.First {
			l.Linked = linkedUpTo(ls[:i], of)
			if e.FirstUpTo > 0 {
				l.Linked = min(l.Linked, e.FirstUpTo)
			}
		}
	}
}

// linkedUpTo is the most tokens at which every captured step up to it runs, last on the default stream, an entry of before that
// triggers; 0 where none does.
func linkedUpTo(before []LoweredLayer, ends []LaunchEnds) int {
	at := []int{1}
	for i := len(before) - 1; i >= 0; i-- {
		w, aside := before[i].When, asideUpTo(&before[i])
		if w == (StepWhen{}) && aside == 0 {
			at = append(at, ends[i].LastUpTo+1)
			break // every step runs it, so none looks further back
		}
		at = append(at, w.MinTokens, w.MaxTokens+1, min(aside, math.MaxInt32-1)+1, ends[i].LastUpTo+1)
	}
	slices.Sort(at)
	for _, tokens := range slices.Compact(at) {
		if tokens > 0 && !triggersAt(before, tokens, ends) {
			return tokens - 1
		}
	}
	return math.MaxInt32
}

// triggersAt is whether the last kernel of before on the default stream triggers in a captured step of tokens tokens.
func triggersAt(before []LoweredLayer, tokens int, ends []LaunchEnds) bool {
	for i := len(before) - 1; i >= 0; i-- {
		l := &before[i]
		if l.When.Holds(false, int64(tokens)) && tokens > asideUpTo(l) {
			e := ends[i]
			return !l.Eager && e.Last && (e.LastUpTo == 0 || tokens <= e.LastUpTo)
		}
	}
	return false
}

// asideUpTo is the most tokens at which the entry leaves the default stream: an auxiliary stream's, or a shared expert's beside
// the routed ones.
func asideUpTo(l *LoweredLayer) int {
	switch {
	case l.Stream > 0 && l.StreamMaxTokens == 0:
		return math.MaxInt32
	case l.Stream > 0:
		return l.StreamMaxTokens
	case l.Role == RoleGatedMLP:
		return l.Shape.M
	}
	return 0
}
