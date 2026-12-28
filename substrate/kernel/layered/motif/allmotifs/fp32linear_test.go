// Original to blis. EXPERIMENTAL (substrate/registry/experiments/invariance/DESIGN_R4.md §2, Layer 3).

package allmotifs_test

import (
	"math"
	"testing"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/facts"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/layeredtest"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/exceptions"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/gate"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/motifs"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/waves"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/theta"
	"github.com/inference-sim/inference-sim/substrate/load"
)

// GIVEN a router gate's F.linear over fp32 weights, on a Hopper and a Blackwell chip
// WHEN the tokens grow from 1 to 16384
// THEN in fp32 the time never falls, is flat (within a third) up to 64 tokens as the public timings of cuBLAS's
// SGEMM are, and from 4096 tokens to four times that grows with them; and TF32, at its best split, takes well under that time there.
func TestTheFP32GateIsFlatThenLinearAndTF32IsFasterForManyTokens(t *testing.T) {
	d, err := load.Embedded()
	if err != nil {
		t.Fatal(err)
	}
	for _, chip := range []string{"h200", "b200"} {
		c, err := d.Chip(chip)
		if err != nil {
			t.Fatal(err)
		}
		th, err := theta.Resolve(layeredtest.Theta(t), theta.Target{Chip: c})
		if err != nil {
			t.Fatal(err)
		}
		env, v := &motif.Env{Chip: c, SMs: c.SMCount}, th.Read()
		price := func(in facts.Instance, m, n, k int64) float64 {
			ws, err := motifs.Coster{}.CostAll(in, motif.Shape{M: m, N: n, K: k, In: plan.DtypeFP32, Out: plan.DtypeFP32, Flags: motifs.FlagGraph}, motif.Load{}, facts.KernelFacts{}, env, nil)
			if err != nil {
				t.Fatal(err)
			}
			s := 0.0
			for _, w := range ws {
				s += waves.Pricer{}.Price(w, env, &v).Device
			}
			return s
		}
		for _, sh := range [][2]int64{{256, 3072}, {128, 6144}, {128, 2048}, {256, 7168}} {
			if chip == "b200" && exceptions.SGEMMPieces.Covers(64, sh[0], sh[1]) {
				continue // there cuBLAS cuts 17 to 128 tokens into small tiles, which cost more than 256 tokens do
			}
			at, last := map[int64]float64{}, 0.0
			for m := int64(1); m <= 16384; m *= 2 {
				p := price(facts.Instance{Kernel: gate.KernelLinear}, m, sh[0], sh[1])
				if p < last {
					t.Errorf("%s %v: %d tokens cost %g, fewer cost %g", chip, sh, m, p, last)
				}
				at[m], last = p, p
			}
			tf := math.Inf(1)
			for _, split := range []uint16{1, 2, 4} {
				tf = min(tf, price(facts.Instance{Kernel: gate.KernelLinearTF32, Split: split}, 16384, sh[0], sh[1]))
			}
			if tf > 0.6*at[16384] {
				t.Errorf("%s %v at 16384 tokens: TF32 %g, fp32 %g", chip, sh, tf, at[16384])
			}
			if at[64] > 1.33*at[1] {
				t.Errorf("%s %v: 64 tokens cost %.2f times one", chip, sh, at[64]/at[1])
			}
			if r := at[16384] / at[4096]; r < 3 || r > 4.2 {
				t.Errorf("%s %v: four times the tokens cost %.2f times", chip, sh, r)
			}
		}
	}
}
