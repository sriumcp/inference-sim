package mamba

import (
	"testing"

	"github.com/inference-sim/inference-sim/substrate/kernel/layered/dispatch"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/facts"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif"
	mm2 "github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/mamba2"
)

func choose(k facts.KernelID, s motif.Shape) (facts.Instance, error) {
	s.Flags = mm2.Tag(k)
	c, err := rule(&dispatch.Query{Desc: dispatch.ProblemDesc{Kind: dispatch.ProblemScan, Shape: s}}, nil)
	if err != nil {
		return facts.Instance{}, err
	}
	return c.Instance(), nil
}

// GIVEN the tuned file's grid of effective batches (requests times the rank's heads)
// WHEN the state update runs requests between two entries
// THEN it takes the nearer one's parameters, by the product alone: the same requests over twice the heads run as twice the
// requests; and a state the file is not for is refused.
func TestTheStateUpdateTakesTheNearestTunedEntry(t *testing.T) {
	at := func(m, n int64) facts.Instance {
		in, err := choose(mm2.KernelSSU, motif.Shape{M: m, N: n, K: 1, Wide: [3]int64{64, 128}})
		if err != nil {
			t.Fatal(err)
		}
		return in
	}
	for _, c := range []struct {
		requests int64
		block    uint16
		warps    uint8
	}{{1, 4, 1}, {128, 4, 1}, {639, 4, 1}, {641, 8, 1}, {1024, 8, 1}, {1793, 4, 1}} {
		if in := at(c.requests, 16); in.Tile[0] != c.block || in.Warps != c.warps {
			t.Errorf("%d requests of 16 heads: %+v, want a block of %d on %d warps", c.requests, in, c.block, c.warps)
		}
		if at(c.requests, 32) != at(2*c.requests, 16) {
			t.Errorf("%d requests: the choice reads more than requests times heads", c.requests)
		}
	}
	if _, err := choose(mm2.KernelSSU, motif.Shape{M: 1, N: 16, K: 1, Wide: [3]int64{64, 64}}); err == nil {
		t.Error("a state of 64 took the tuned file of 128")
	}
	for _, k := range []facts.KernelID{mm2.KernelStateVarlen, mm2.KernelStateScatter, mm2.KernelGatedNorm} {
		if _, err := choose(k, motif.Shape{M: 1, N: 16}); err == nil {
			t.Errorf("kernel %d, which vLLM does not run here, has a choice", k)
		}
	}
}
