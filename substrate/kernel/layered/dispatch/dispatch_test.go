// Original to blis. EXPERIMENTAL: the closed-library rule's laws (DESIGN_R4 §2.4, W2 finding 7).

package dispatch

import (
	"errors"
	"hash/fnv"
	"math"
	"math/rand/v2"
	"testing"

	"github.com/inference-sim/inference-sim/substrate/kernel/layered/facts"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif"
)

// priceEnv prices instance i at price[i.Kernel].
type priceEnv struct{ price []float64 }

func (e priceEnv) Facts(facts.Instance) (facts.KernelFacts, error) { return facts.KernelFacts{}, nil }
func (e priceEnv) Price(i facts.Instance) (motif.Priced, error) {
	if int(i.Kernel) >= len(e.price) {
		return motif.Priced{}, errors.New("no price")
	}
	return motif.Priced{Device: e.price[i.Kernel], Host: e.price[i.Kernel] / 10}, nil
}

func stream(name string) *rand.Rand {
	h := fnv.New64a()
	_, _ = h.Write([]byte(name))
	return rand.New(rand.NewPCG(h.Sum64(), 0))
}

// GIVEN candidates and their prices at θ WHEN the argmin chooses THEN no candidate prices less
// than the choice, a tie goes to the earliest candidate, and the choice does not depend on how
// the candidates were listed except through ties; an unpriceable or NaN candidate, or none, is an
// error.
func TestArgminIsTheCheapestCandidate(t *testing.T) {
	r := stream("argmin")
	for trial := 0; trial < 500; trial++ {
		n := 1 + r.IntN(8)
		env := priceEnv{price: make([]float64, n)}
		cands := make([]facts.Instance, n)
		for i := range cands {
			env.price[i] = float64(1 + r.IntN(5)) // ties are common
			cands[i] = facts.Instance{Kernel: facts.KernelID(i)}
		}
		r.Shuffle(n, func(i, j int) { cands[i], cands[j] = cands[j], cands[i] })
		ch, err := Argmin(cands, env)
		if err != nil {
			t.Fatal(err)
		}
		got := env.price[ch.Instance().Kernel]
		first := -1
		for i, c := range cands {
			if env.price[c.Kernel] < got {
				t.Fatalf("trial %d: chose %v at %v; %v is cheaper", trial, ch.Instance(), got, c)
			}
			if env.price[c.Kernel] == got && first < 0 {
				first = i
			}
		}
		if cands[first] != ch.Instance() {
			t.Fatalf("trial %d: a tie went to %v, not the first, %v", trial, ch.Instance(), cands[first])
		}
	}
	if _, err := Argmin(nil, priceEnv{}); err == nil {
		t.Error("an argmin over nothing chose")
	}
	if _, err := Argmin([]facts.Instance{{Kernel: 9}}, priceEnv{}); err == nil {
		t.Error("an unpriceable candidate was chosen")
	}
	if _, err := Argmin([]facts.Instance{{Kernel: 0}}, priceEnv{price: []float64{math.NaN()}}); err == nil {
		t.Error("a NaN price was chosen")
	}
}
