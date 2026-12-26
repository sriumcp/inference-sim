// Original to blis.

package theta

import "github.com/inference-sim/inference-sim/substrate/contracts/spec/coefficient"

// Raise is the part of a θ set that prices the cost c, with that cost higher by the factor f:
// times are multiplied by f, rates and efficiencies divided by it. It is nil when the set prices
// no such cost. Laid over the registry, it raises one kind of cost and leaves every other alone.
func Raise(set *coefficient.Set, c Cost, f float64) *coefficient.Set {
	out := &coefficient.Set{Kind: set.Kind, Name: set.Name}
	for _, e := range set.Coefficients {
		if t, ok := ByName(e.Name); ok && t.Cost() == c {
			out.Coefficients = append(out.Coefficients, e.Scaled(t.Slower(f)))
		}
	}
	if len(out.Coefficients) == 0 {
		return nil
	}
	return out
}
