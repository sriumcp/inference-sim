// Original to blis. EXPERIMENTAL (substrate/registry/experiments/invariance/DESIGN_R4.md §2.3).

package theta

// This file is the layered core's one allowlisted units file (the P1 test in
// internal/repocheck/layered_rules_test.go): the only place on the pricing path where a
// numeric constant may meet a price, and only as a declared unit conversion. Every other float
// constant on the pricing path is refused.

import (
	"fmt"
	"time"

	"github.com/inference-sim/inference-sim/substrate/contracts/units"
	"github.com/inference-sim/inference-sim/substrate/contracts/vocab"
)

// The declared unit conversions: an entry's unit to the SI unit the core computes in.
const (
	perMicro = 1e6  // a rate per microsecond, per second
	micro    = 1e-6 // microseconds, in seconds
)

// toSI is the factor from an entry's unit to the SI unit the layered core computes in: seconds
// for a time, per second for a rate, 1 for a ratio.
func toSI(u vocab.Unit) float64 {
	switch u {
	case vocab.UnitDimensionless:
		return 1
	case vocab.UnitBytesPerMicrosecond, vocab.UnitOperationsPerMicrosecond:
		return perMicro
	case vocab.UnitMicrosecondsPerDependency, vocab.UnitMicrosecondsPerWave, vocab.UnitMicrosecondsPerLaunch,
		vocab.UnitMicrosecondsPerHop, vocab.UnitMicrosecondsPerHostOp, vocab.UnitMicrosecondsPerToken, vocab.UnitMicrosecondsPerRequest,
		vocab.UnitMicrosecondsPerStep:
		return micro
	}
	panic(fmt.Sprintf("theta: no SI factor for unit %q", u))
}

// Duration is a price in seconds as a time.Duration, rounded to the nanosecond: the layered
// core's one conversion out of seconds.
func Duration(seconds float64) time.Duration { return units.Seconds(seconds).Duration() }

// FromMega is a rate in mega-units per second (a chip's SMClockMHz) in per-second units.
func FromMega(x float64) float64 { return x * 1e6 }

// FromGiga is a rate in giga-units per second (a chip's IntraNodeBwGBps) in per-second units.
func FromGiga(x float64) float64 { return x * 1e9 }

// tera is the catalog's TFLOP/s and TB/s prefix.
const tera = 1e12

// FromTera is a catalog rate in tera-units per second (TFlopsPeak, BwPeakTBs) in per-second units.
func FromTera(x float64) float64 { return x * tera }
