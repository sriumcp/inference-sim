package kernelmodel

import (
	"testing"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
)

// round3Host puts a plan's host counts back on round 3's (step/shared.py:309 EAGER_COUNTS, the recipe's
// HOST_COUNTS): two pieces per layer plus one, a piece's glue 1 op and 12 frames, and the FA pair for every
// attention backend. The pin's counts depart from round 3's there (attrib/host_counts_l6.json
// piecewise.pieces: a layer's KV update and attention are one split group, so one piece per layer plus one;
// piecewise.piece_glue: 10 frames; attn.forward_flashinfer_xqa), so the round-3 step parity tests compare
// the composition on round 3's counts.
func round3Host(p *plan.PoolPlan) {
	a := &p.HostActions
	if a.Pieces > 1 {
		a.Pieces = 2*(a.Pieces-1) + 1
	}
	a.PieceGlue = plan.HostCount{Ops: 1, Frames: 12}
	a.EagerAttention = plan.HostCount{Ops: 20, Frames: 21}
}

// StepTimeOnRound3Host prices one step of m's layered core on round 3's host counts (round3Host), for the
// round-3 parity tests of package kernelmodel_test.
func StepTimeOnRound3Host(t *testing.T, m *Model, reqs []ReqShape) float64 {
	return mustPrice(t, m, round3Host, reqs)[0]
}
