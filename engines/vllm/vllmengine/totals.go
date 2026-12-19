// Original to blis-vllm.

package vllmengine

import (
	"github.com/inference-sim/inference-sim/substrate/contracts/engine"
	"github.com/inference-sim/inference-sim/substrate/contracts/kernel"
)

// DecodeBounds implements core/vllm.TotalsPricer. An experiment step IR (--exp-step-ir) prices
// whole batches only, so it declines totals: the engine then offers no deltas and the IR sees
// exactly the full batch it saw before (the RFC's no-op default).
func (k kernelPricer) DecodeBounds() ([]kernel.DecodeBound, bool) {
	if k.ir != nil {
		return nil, false
	}
	return k.m.DecodeBounds()
}

// DraftDecodeBounds implements core/vllm.DraftTotalsPricer; a step IR declines it as DecodeBounds.
func (k kernelPricer) DraftDecodeBounds() ([]kernel.DecodeBound, bool) {
	if k.ir != nil {
		return nil, false
	}
	return k.m.DraftDecodeBounds()
}

// DraftWidth implements core/vllm.DraftTotalsPricer.
func (k kernelPricer) DraftWidth() int { return k.m.DraftWidth() }

// StepTimeTotals implements core/vllm.TotalsPricer: StepTime of b's listed requests and the steady
// decoders d states.
func (k kernelPricer) StepTimeTotals(b engine.Batch, d *kernel.DecodeTotals) engine.Duration {
	in := pooledShapes(b)
	defer releaseShapes(in)
	return engine.Duration(k.m.StepTimeOfTotals(*in, d, b.SkipDrafts))
}

// StepTimeClassesTotals implements core/vllm.TotalsPricer.
func (k kernelPricer) StepTimeClassesTotals(b engine.Batch, d *kernel.DecodeTotals) (engine.Duration, map[string]int64) {
	in := pooledShapes(b)
	t, c := k.m.StepTimeClassesOfTotals(*in, d, b.SkipDrafts)
	releaseShapes(in)
	return engine.Duration(t), c
}

// StepClassNanosTotals implements core/vllm.TotalsPricer.
func (k kernelPricer) StepClassNanosTotals(b engine.Batch, d *kernel.DecodeTotals) map[string]int64 {
	in := pooledShapes(b)
	defer releaseShapes(in)
	return k.m.StepClassNanosOfTotals(*in, d, b.SkipDrafts)
}

// StepFLOPsTotals implements core/vllm.TotalsPricer.
func (k kernelPricer) StepFLOPsTotals(b engine.Batch, d *kernel.DecodeTotals) float64 {
	in := pooledShapes(b)
	defer releaseShapes(in)
	return k.m.StepFLOPsOfTotals(*in, d)
}
