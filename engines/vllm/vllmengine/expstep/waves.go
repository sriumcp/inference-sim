// Original to blis-vllm. EXPERIMENTAL (substrate/registry/experiments/invariance/step/IR.md): the
// breadth pass's per-launch "waves" evaluator (breadth/launch.py _launch, legacy tm = -1 pricing).
// The evaluator itself moved to the layered model (substrate/kernel/v2: price.Seconds, Layer 1's
// hw.Hardware, Layer 3's motif.Work, compose.Seq); this file binds the step-IR families to it, so
// the IR fixtures pin the moved code bitwise. Not a supported surface.

package expstep

import (
	"github.com/inference-sim/inference-sim/substrate/kernel/v2/compose"
	"github.com/inference-sim/inference-sim/substrate/kernel/v2/hw"
	"github.com/inference-sim/inference-sim/substrate/kernel/v2/motif"
	"github.com/inference-sim/inference-sim/substrate/kernel/v2/price"
)

// coefs are the theta coefficients, already exponentiated (the IR stores exp(theta) as Python
// computed it, so no exp is re-evaluated here), and the chip: Layer 1 of the layered model.
type coefs struct{ hw.Hardware }

// launch is one launch's work vector (breadth/SCHEMA.md fields): Layer 3's motif.Work.
type launch = motif.Work

func newLaunch() launch { return motif.NewWork() }

// fmax and fmin are math.Max and math.Min for the finite, non-negative values a price is made of.
func fmax(a, b float64) float64 { return price.Max(a, b) }
func fmin(a, b float64) float64 { return price.Min(a, b) }

// time is launch_time(form="waves") of one launch.
func (e *coefs) time(l *launch) float64 { return price.Seconds(&e.Hardware, l) }

// one is a launch's device and host shares: (t - h, h).
func (e *coefs) one(l *launch) (float64, float64) { return price.Shares(&e.Hardware, l) }

// seq prices launches that run in series on one stream as one alternative.
func (e *coefs) seq(ls []launch) (G, H float64) { return compose.Seq(&e.Hardware, ls) }
