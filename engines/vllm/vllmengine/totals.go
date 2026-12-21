// Original to blis-vllm.

package vllmengine

import (
	"github.com/inference-sim/inference-sim/engines/vllm/core/kernelmodel"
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

// dpShapes is each rank's listed shapes and the group's skip_drafts, every rank's.
func dpShapes(ranks []engine.Batch) ([][]kernelmodel.ReqShape, bool) {
	in := make([][]kernelmodel.ReqShape, len(ranks))
	for i, b := range ranks {
		in[i] = shapes(b)
	}
	skip := len(ranks) > 0
	for _, b := range ranks {
		skip = skip && b.SkipDrafts
	}
	return in, skip
}

// StepTimesAcrossDPTotals implements core/vllm.DPTotalsPricer: StepTimesAcrossDP of ranks whose
// steady decoders totals states (nil entries for none).
func (k kernelPricer) StepTimesAcrossDPTotals(ranks []engine.Batch, totals []*kernel.DecodeTotals) []engine.Duration {
	in, skip := dpShapes(ranks)
	got := k.m.StepTimesAcrossDPOfTotals(in, totals, skip)
	out := make([]engine.Duration, len(got))
	for i, d := range got {
		out[i] = engine.Duration(d)
	}
	return out
}

// StepTimesClassesAcrossDPTotals implements core/vllm.DPTotalsPricer.
func (k kernelPricer) StepTimesClassesAcrossDPTotals(ranks []engine.Batch, totals []*kernel.DecodeTotals) ([]engine.Duration, []map[string]int64) {
	in, skip := dpShapes(ranks)
	got, classes := k.m.StepTimesClassesAcrossDPOfTotals(in, totals, skip)
	out := make([]engine.Duration, len(got))
	for i, d := range got {
		out[i] = engine.Duration(d)
	}
	return out, classes
}

// StepClassNanosAcrossDPTotals implements core/vllm.DPTotalsPricer.
func (k kernelPricer) StepClassNanosAcrossDPTotals(ranks []engine.Batch, totals []*kernel.DecodeTotals) []map[string]int64 {
	in, skip := dpShapes(ranks)
	return k.m.StepClassNanosAcrossDPOfTotals(in, totals, skip)
}

// StageTimesTotals implements core/vllm.StageTotalsPricer: StageTimes of b's listed requests and
// the steady decoders d states.
func (k kernelPricer) StageTimesTotals(b engine.Batch, d *kernel.DecodeTotals) []engine.Duration {
	in := pooledShapes(b)
	got := k.m.StageTimesOfTotals(*in, d, b.SkipDrafts)
	releaseShapes(in)
	out := make([]engine.Duration, len(got))
	for i, t := range got {
		out[i] = engine.Duration(t)
	}
	return out
}
