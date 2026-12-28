// Original to blis. EXPERIMENTAL (substrate/registry/experiments/invariance/DESIGN_R4.md §2.3, Layer 3).

package waves

// This file is the waves form's declared dimensionless constants: the second file on the layered
// core's pricing path where a numeric constant may appear (the P1 test's allowlist,
// internal/repocheck/layered_rules_test.go), beside Layer 1's unit conversions. None is a
// time: each is a property of the form round 3 fitted θ under (breadth/launch.py at 88021c79a), so
// changing one is a θ change (amendment 8).
// They are variables, not constants, so a use site holds no constant (P1 checks constants by
// type); nothing assigns them.
var (
	// smaxFloor and smaxRatioFloor are launch.smax's clamps: the scale floor and the floor on each
	// ratio before the p-norm (launch.py smax), numerical guards with no physical meaning.
	smaxFloor      = 1e-30
	smaxRatioFloor = 1e-12
	// fp32FlopsPerClockPerSM is a compute-capability 9.0 SM's FP32 rate per clock, 128 FP32 lanes x
	// 2 (an FMA): launch.py derives the clock as the chip's FP32 peak over SMs x 256 (CUDA C++
	// Programming Guide, arithmetic instructions throughput per compute capability, 9.0: 128 results
	// per clock per SM for 32-bit floating-point add, multiply, multiply-add).
	fp32FlopsPerClockPerSM = 256.0
	fp8PerBF16             = 2.0 // the tensor cores' 8-bit operations in the time of one 16-bit one
	// driverFloor is the floor of a graph replay's driver share as a fraction of t_host
	// (shared.t_drv: t_drv = max(t_host - t_pyop, 0.05 t_host); COEFFICIENTS.md P3).
	driverFloor = 0.05
	// l2ActiveFactor is launch.py's L2 cap for a partly occupied chip: active SMs reach twice their
	// share of the chip's L2 bandwidth (l2 / min(l2bw, active * l2bw / S * 2)).
	l2ActiveFactor = 2.0
	// boundSlack is what a lower bound on a price is scaled by before it rules a candidate out
	// (PriceUnder): far more than the few rounding errors of the powers the bound leaves out, so no
	// price below the limit is ever ruled out. It changes no price.
	boundSlack = 1 - 1e-9
)
