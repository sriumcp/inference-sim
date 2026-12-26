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

// boundedEnv prices as priceEnv does and refuses to where the price is over the limit; it hints and
// counts the prices it gives in full.
type boundedEnv struct {
	priceEnv
	hint facts.Instance
	full *int
}

func (e boundedEnv) Hint() facts.Instance { return e.hint }
func (e boundedEnv) PriceUnder(i facts.Instance, limit float64) (motif.Priced, bool, error) {
	p, err := e.Price(i)
	if err != nil || p.Device+p.Host > limit {
		return motif.Priced{}, false, err
	}
	*e.full++
	return p, true, nil
}
func (e boundedEnv) Contenders(Range, func(int64, []facts.Instance) []facts.Instance, RangeFunc) ([]facts.Instance, bool, error) {
	return nil, false, nil
}

// GIVEN the same candidates and prices, ties common WHEN one environment prices every candidate and
// another refuses those over the limit it is given, whatever instance it hints (a candidate or not)
// THEN the argmin chooses the same one, or refuses alike; and it prices fewer candidates in full.
func TestABoundedArgminChoosesAsAFullOne(t *testing.T) {
	r := stream("bounded argmin")
	full, all := 0, 0
	for trial := range 3000 {
		n := 1 + r.IntN(9)
		plain := priceEnv{price: make([]float64, n)}
		cands := make([]facts.Instance, n)
		for i := range cands {
			plain.price[i] = float64(1 + r.IntN(6))
			cands[i] = facts.Instance{Kernel: facts.KernelID(i)}
		}
		if r.IntN(20) == 0 {
			plain.price[r.IntN(n)] = math.NaN()
		}
		r.Shuffle(n, func(i, j int) { cands[i], cands[j] = cands[j], cands[i] })
		want, wantErr := Argmin(cands, plain)
		got, err := Argmin(cands, boundedEnv{plain, facts.Instance{Kernel: facts.KernelID(r.IntN(n + 1))}, &full})
		if (err != nil) != (wantErr != nil) {
			t.Fatalf("trial %d: bounded error %v, full %v", trial, err, wantErr)
		}
		if err == nil && got.Instance() != want.Instance() {
			t.Fatalf("trial %d: bounded chose %v, full %v of %v", trial, got.Instance(), want.Instance(), plain.price)
		}
		all += n
	}
	if full >= all*3/4 {
		t.Errorf("a bounded argmin priced %d of %d candidates in full: it bounds nothing", full, all)
	}
}

// GIVEN every M to 100,000 WHEN its range is asked THEN the range holds it, is the same for every M
// in it and shares its index with no other; and there are few of them.
func TestRangesPartitionM(t *testing.T) {
	seen := map[int]Range{}
	for m := int64(1); m <= 100_000; m++ {
		r := RangeOf(m)
		if m < r.Lo || m > r.Hi {
			t.Fatalf("M %d is outside its range %+v", m, r)
		}
		if p, ok := seen[r.Index]; ok && p != r {
			t.Fatalf("M %d: ranges %+v and %+v share an index", m, p, r)
		}
		seen[r.Index] = r
	}
	if len(seen) > 100 {
		t.Errorf("%d ranges to M 100,000", len(seen))
	}
}
