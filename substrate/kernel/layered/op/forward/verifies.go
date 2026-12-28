// Original to blis. EXPERIMENTAL (substrate/registry/experiments/invariance/DESIGN_R4.md §2, Layer 5).

package forward

import (
	"github.com/inference-sim/inference-sim/substrate/contracts/kernel"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/op"
)

// VerifiesOf counts the step's verifies: those stated by width totals and the listed requests verifying
// (more than one row on a finished, stated prompt, which only a speculative verify schedules), all of one width
// (a listed one of another width is left listed, so the step is refused).
func VerifiesOf(s *op.Shape) (n, w int64, listed int) {
	n, w = int64(s.Verifies.Count), int64(s.Verifies.RowWidth())
	if n == 0 {
		w = 0
	}
	for i := range s.Prefill {
		r := &s.Prefill[i]
		if !IsVerify(r) {
			continue
		}
		if w == 0 {
			w = int64(r.Scheduled)
		}
		if int64(r.Scheduled) == w {
			n++
			listed++
		}
	}
	return n, w, listed
}

// IsVerify is whether the listed request r verifies drafts.
func IsVerify(r *kernel.ReqShape) bool {
	return r.Scheduled > 1 && r.PromptLen > 0 && r.Computed >= r.PromptLen && r.CachedTokens == 0 && r.TailRows == 0
}

// ReplayRing is the committed and drafted rows SGLang's record of a request holds under --enable-linear-replayssm-spec
// (--linear-replayssm-cache-len's default, arg_groups/fields/exec_.py:703@c4af57ff).
const ReplayRing int64 = 16
