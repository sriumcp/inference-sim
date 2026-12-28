// Original to blis. EXPERIMENTAL (substrate/registry/experiments/invariance/DESIGN_R4.md §2.3, Layer 4).

package dispatch

// Above reports whether floor is above ceil by more than their rounding.
func Above(floor, ceil float64) bool { return floor*(1-1e-9) > ceil }
