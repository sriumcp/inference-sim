// Original to blis. EXPERIMENTAL (substrate/registry/experiments/invariance/DESIGN_R4.md §2).

package layered

import (
	"time"

	"github.com/inference-sim/inference-sim/substrate/kernel/layered/theta"
)

// Admission is a request's admission host work at θ: the plan's per-token counts
// (plan.HostActions.Admission, Layer 6) times the HostCPU terms that price them (Layer 1). Encode
// is the tokenizer encode a render worker does with the interpreter lock released (t_tok per
// encoded token), Serial the interpreter-held passes over the token list (t_pyelem per pass and
// token). ok is false, and both are zero, when the plan states no encode or θ lacks either term:
// then the caller keeps today's admission price, as R10 requires of a θ without them.
func (c *Core) Admission(promptTokens int) (encode, serial time.Duration, ok bool) {
	if c.in.Plan == nil || promptTokens <= 0 {
		return 0, 0, false
	}
	a := c.in.Plan.HostActions.Admission
	if a.Encode <= 0 || !c.theta.Has(theta.TTok) || !c.theta.Has(theta.TPyElem) {
		return 0, 0, false
	}
	v := c.theta.Read()
	n := float64(promptTokens)
	return theta.Duration(a.Encode * n * v.At(theta.TTok)), theta.Duration(a.Serial * n * v.At(theta.TPyElem)), true
}

// AdmissionDelay is a request's fixed admission time at θ (t_admit). ok is false where θ lacks it: the caller keeps
// today's. It is the time of the server and its client, so every engine on the server type reads the same value.
func (c *Core) AdmissionDelay() (time.Duration, bool) {
	if c.in.Plan == nil || !c.theta.Has(theta.TAdmit) {
		return 0, false
	}
	v := c.theta.Read()
	return theta.Duration(v.At(theta.TAdmit)), true
}

// EagerIssue is θ's host time to issue one uncaptured kernel: of a prefill (multimodal: of a multimodal model) and
// of a decode past the captured batch sizes. ok is false where θ lacks t_issue: the caller keeps today's.
func (c *Core) EagerIssue(multimodal bool) (prefill, decode time.Duration, ok bool) {
	if !c.theta.Has(theta.TIssue) {
		return 0, 0, false
	}
	v := c.theta.Read()
	decode = theta.Duration(v.At(theta.TIssue))
	if multimodal && c.theta.Has(theta.TIssueMultimodal) {
		return theta.Duration(v.At(theta.TIssueMultimodal)), decode, true
	}
	return decode, decode, true
}
