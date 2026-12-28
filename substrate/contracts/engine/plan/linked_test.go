package plan

import (
	"math"
	"math/rand"
	"testing"
)

// GIVEN random layers of entries, some in part of the steps, some on a second stream, some issued eagerly
// WHEN LinkLaunches states where each entry's first launch is a dependent one
// THEN at every number of tokens up to that limit the kernel that ran last before it on the default stream triggers, at the first
// number above it that kernel does not or the entry's own is no dependent launch, and an entry that is eager, runs aside or starts no dependent launch is never linked.
func TestALaunchIsLinkedExactlyWhileTheKernelBeforeItTriggers(t *testing.T) {
	const most = 40
	rng := rand.New(rand.NewSource(1))
	limits := map[string]int{}
	for range 3000 {
		ls := make([]LoweredLayer, 1+rng.Intn(6))
		ends := map[*LoweredLayer]LaunchEnds{}
		for i := range ls {
			l := &ls[i]
			ends[l] = LaunchEnds{First: rng.Intn(3) > 0, Last: rng.Intn(3) > 0}
			if e := ends[l]; rng.Intn(3) == 0 { // a kernel of few tokens at either end
				e.FirstUpTo, e.LastUpTo = rng.Intn(most), rng.Intn(most) // 0 is every step
				ends[l] = e
			}
			l.Eager = rng.Intn(8) == 0
			switch rng.Intn(6) {
			case 0:
				l.When.MaxTokens = 1 + rng.Intn(most)
			case 1:
				l.When.MinTokens = 1 + rng.Intn(most)
			case 2:
				l.Stream = 1
				l.StreamMaxTokens = rng.Intn(most) // 0 is every step
			}
		}
		// aside is whether l leaves the default stream in a step of n tokens.
		aside := func(l *LoweredLayer, n int) bool {
			return l.Stream > 0 && (l.StreamMaxTokens == 0 || n <= l.StreamMaxTokens)
		}
		LinkLaunches(ls, func(l *LoweredLayer) LaunchEnds { return ends[l] })
		for i := range ls {
			l := &ls[i]
			if l.Eager || l.Stream > 0 || !ends[l].First {
				if l.Linked != 0 {
					t.Fatalf("entry %d starts no dependent launch on the default stream but is linked up to %d tokens", i, l.Linked)
				}
				limits["never"]++
				continue
			}
			triggers := func(n int) bool {
				for j := i - 1; j >= 0; j-- {
					if b := &ls[j]; b.When.Holds(false, int64(n)) && !aside(b, n) {
						return !b.Eager && ends[b].Last && (ends[b].LastUpTo == 0 || n <= ends[b].LastUpTo)
					}
				}
				return false
			}
			want := math.MaxInt32
			for n := 1; n <= most+2; n++ {
				if up := ends[l].FirstUpTo; !triggers(n) || up > 0 && n > up {
					want = n - 1
					break
				}
			}
			if l.Linked != want {
				t.Fatalf("entry %d is linked up to %d tokens, want %d: %+v", i, l.Linked, want, ls)
			}
			switch want {
			case 0:
				limits["none"]++
			case math.MaxInt32:
				limits["always"]++
			default:
				limits["up to a limit"]++
			}
		}
	}
	for _, k := range []string{"never", "none", "always", "up to a limit"} {
		if limits[k] < 20 {
			t.Errorf("the random layers hold %d entries linked %q, too few to test it", limits[k], k)
		}
	}
}
