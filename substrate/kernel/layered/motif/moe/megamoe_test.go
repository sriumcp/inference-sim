package moe_test

import (
	"testing"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/facts"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/moe"
)

// GIVEN DeepSeek-V4-Pro's experts over 8 ranks and 8,192 tokens in the group (DeepGEMM's MegaMoE)
// WHEN one rank reads all of them (a prompt beside decoding ranks), against each reading an eighth
// THEN that rank's link carries eight times the rows, the products stay the same, and a rank that reads none is still
// charged the rows its own experts take in.
func TestMegaMoEMovesTheRowsOfTheRankThatReadsThem(t *testing.T) {
	const T, ep = 8192, 8
	price := func(own int64) (link, products float64) {
		s := motif.Shape{M: T, N: 3072, K: 7168, Batch: 6, Groups: 384, Own: own, In: plan.DtypeMXFP4, Out: plan.DtypeFP8,
			Flags: moe.FlagMegaMoE | moe.EPFlags(ep)}
		ws, err := moe.TRTLLM(facts.Instance{Tile: [3]uint16{128, 8, 256}}, s, motif.Load{}, facts.KernelFacts{}, &motif.Env{SMs: 148}, nil)
		if err != nil {
			t.Fatal(err)
		}
		for _, w := range ws {
			link, products = link+w.LinkBytes, products+w.Products
		}
		return link, products
	}
	even, work := price(T / ep)
	if unstated, _ := price(0); rel(unstated, even) > 1e-9 {
		t.Errorf("an even share stated moves %.0f bytes, unstated %.0f", even, unstated)
	}
	all, same := price(T)
	if rel(all, ep*even) > 1e-9 || same != work {
		t.Errorf("the rank that reads every token moves %.0f bytes, %.0f where each reads an eighth; products %.0f and %.0f", all, even, same, work)
	}
	if few, _ := price(8); rel(few, even) > 1e-9 {
		t.Errorf("a decoding rank moves %.0f bytes, its experts take in %.0f", few, even)
	}
}
