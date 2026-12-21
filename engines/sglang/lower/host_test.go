// Original to blis-sglang.

package lower

import (
	"encoding/json"
	"os"
	"testing"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"

	"github.com/inference-sim/inference-sim/engines/sglang/config"
)

// GIVEN the host actions counted from SGLang's scheduler source (attrib/host_counts_l6_sglang.json)
// WHEN the lowering states a Kimi step's host actions, with and without the overlap scheduler
// THEN Chain is the decode chain plus the serial result processing and Update is zero (one thread
// runs both), the pieces are the layers plus one, the glue and eager-attention counts are the
// counted ones, and Async follows the overlap switch alone.
func TestHostActionsAreTheCountedOnes(t *testing.T) {
	raw, err := os.ReadFile("../../../substrate/registry/experiments/invariance/attrib/host_counts_l6_sglang.json")
	if err != nil {
		t.Fatal(err)
	}
	type hc struct{ Ops, Views, Frames float64 }
	var d struct {
		Plan struct {
			Split struct {
				Decode struct {
					Chain            hc `json:"chain"`
					ChainPerRequest  hc `json:"chain_per_request"`
					Update           hc `json:"update"`
					UpdatePerRequest hc `json:"update_per_request"`
				} `json:"decode"`
			} `json:"split"`
			Pieces         int `json:"pieces"`
			PieceGlue      hc  `json:"piece_glue"`
			EagerAttention hc  `json:"eager_attention"`
		} `json:"plan"`
	}
	if err := json.Unmarshal(raw, &d); err != nil {
		t.Fatal(err)
	}
	c := func(h hc) plan.HostCount { return plan.HostCount{Ops: h.Ops, Views: h.Views, Frames: h.Frames} }
	dec := d.Plan.Split.Decode
	for _, off := range []bool{false, true} {
		h := hostActions(&config.ServerArgs{DisableOverlapSchedule: off}, d.Plan.Pieces-1)
		if h.Async == off {
			t.Errorf("overlap off %v: Async %v", off, h.Async)
		}
		if want := c(dec.Chain).Add(c(dec.Update)); h.Chain != want {
			t.Errorf("Chain %+v, want the decode chain plus the update %+v", h.Chain, want)
		}
		if want := c(dec.ChainPerRequest).Add(c(dec.UpdatePerRequest)); h.ChainPerRequest != want {
			t.Errorf("ChainPerRequest %+v, want %+v", h.ChainPerRequest, want)
		}
		if h.Update != (plan.HostCount{}) || h.UpdatePerRequest != (plan.HostCount{}) {
			t.Errorf("Update %+v / %+v, want zero (run in series on the scheduler thread)", h.Update, h.UpdatePerRequest)
		}
		if h.Pieces != d.Plan.Pieces || h.PieceGlue != c(d.Plan.PieceGlue) || h.EagerAttention != c(d.Plan.EagerAttention) {
			t.Errorf("pieces %d glue %+v eager %+v, want %d %+v %+v", h.Pieces, h.PieceGlue, h.EagerAttention,
				d.Plan.Pieces, d.Plan.PieceGlue, d.Plan.EagerAttention)
		}
	}
}
