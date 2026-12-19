// Original to blis-vllm.

package kernelmodel

import "github.com/inference-sim/inference-sim/substrate/contracts/kernel"

// The pricing of a batch whose one-token decoders are stated as totals (kernel.DecodeTotals; RFC
// "delta engine contract", H1 and H4): the same kernel and the same batch fields as the *OfStep
// methods, with the decoders the totals state priced from them instead of from rows.

// DecodeBounds is the kernel's declared decode bounds (kernel.DecodeTotaler), and false when the
// model cannot price decoders from totals: its kernel declares none, or the pool runs a
// decoder-side bounded replay, which reads every request's row.
func (m *Model) DecodeBounds() ([]kernel.DecodeBound, bool) {
	if m.replay != nil {
		return nil, false
	}
	t, ok := m.k.(kernel.DecodeTotaler)
	if !ok {
		return nil, false
	}
	return t.DecodeBounds()
}

// totalsBatch is the kernel batch of reqs and the decoders d states (none when d is nil).
func (m *Model) totalsBatch(reqs []ReqShape, d *kernel.DecodeTotals, skipDrafts bool) kernel.Batch {
	b := kernel.Batch{Reqs: reqs, DecodeThreshold: m.decodeThreshold, SMBudget: m.smBudget, SkipDrafts: skipDrafts}
	if d != nil {
		b.Decodes = *d
	}
	return b
}

// StepTimeOfTotals is StepTimeOfStep for a batch of reqs and the decoders d states.
func (m *Model) StepTimeOfTotals(reqs []ReqShape, d *kernel.DecodeTotals, skipDrafts bool) int64 {
	return max(1, ticks(m.k.StepTime(m.totalsBatch(reqs, d, skipDrafts)).NoOverlap))
}

// StepTimeClassesOfTotals is StepTimeClassesOfStep for a batch of reqs and the decoders d states.
func (m *Model) StepTimeClassesOfTotals(reqs []ReqShape, d *kernel.DecodeTotals, skipDrafts bool) (int64, map[string]int64) {
	e := m.k.StepTime(m.totalsBatch(reqs, d, skipDrafts))
	return max(1, ticks(e.NoOverlap)), ClassNanos(e)
}

// StepClassNanosOfTotals is StepClassNanosOfStep for a batch of reqs and the decoders d states.
func (m *Model) StepClassNanosOfTotals(reqs []ReqShape, d *kernel.DecodeTotals, skipDrafts bool) map[string]int64 {
	return ClassNanos(m.k.StepTime(m.totalsBatch(reqs, d, skipDrafts)))
}

// StepFLOPsOfTotals is StepFLOPsOfShapes for a batch of reqs and the decoders d states.
func (m *Model) StepFLOPsOfTotals(reqs []ReqShape, d *kernel.DecodeTotals) float64 {
	f, ok := m.k.(flopper)
	if !ok {
		return 0
	}
	return f.StepFLOPs(m.totalsBatch(reqs, d, false))
}
