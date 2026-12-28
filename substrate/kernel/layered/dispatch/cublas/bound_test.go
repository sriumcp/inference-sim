package cublas_test

import (
	"math"
	"math/rand/v2"
	"reflect"
	"testing"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/dispatch"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/dispatch/cublas"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/layeredtest"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/gemm"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/waves"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/theta"
)

// within fails unless every quantity of w is between lo's and hi's.
func within(t *testing.T, lo, w, hi motif.Work) {
	t.Helper()
	a, x, b := reflect.ValueOf(lo), reflect.ValueOf(w), reflect.ValueOf(hi)
	for i := range x.NumField() {
		if x.Field(i).Kind() != reflect.Float64 {
			continue
		}
		p, q := min(a.Field(i).Float(), b.Field(i).Float()), max(a.Field(i).Float(), b.Field(i).Float())
		if v := x.Field(i).Float(); v < p*(1-1e-12) || v > q*(1+1e-12) {
			t.Fatalf("%s %g is outside [%g, %g] of its range's ends", x.Type().Field(i).Name, v, p, q)
		}
	}
}

// GIVEN every configuration the closed-library rule offers at real weight shapes WHEN its price is
// bounded over a range of M THEN its price at any M in the range is between the bounds; WHEN it is
// asked for under a limit THEN it is given to the bit, or refused only where it is over the limit.
// These two contracts are what lets an argmin skip a candidate without changing a choice.
func TestPriceBoundsHoldAtEveryMOfARange(t *testing.T) {
	th, err := theta.Resolve(layeredtest.Theta(t), theta.Target{Chip: layeredtest.Chip(t)})
	if err != nil {
		t.Fatal(err)
	}
	v := th.Read()
	r := rand.New(rand.NewPCG(4, 4))
	p := waves.Pricer{}
	e := env{th: v, me: motif.Env{Chip: layeredtest.Chip(t), SMs: 132}}
	refused, given, tight := 0, 0, 0
	for _, nk := range [][2]int64{{201_088, 2880}, {65_536, 5120}, {2560, 5376}, {5376, 2560}, {16_384, 1024}, {27, 3072}, {248_320, 4096}} {
		for range 60 {
			rg := dispatch.RangeOf(1 + int64(math.Exp(r.Float64()*math.Log(9000))))
			s := motif.Shape{M: rg.Lo, N: nk[0], K: nk[1], In: plan.DtypeBF16, Out: plan.DtypeBF16}
			for _, inst := range cublas.Candidates(nk[1], nil) {
				los, his, err := gemm.CublasRange(inst, s, rg.Hi, &e.me, nil, nil)
				if err != nil {
					t.Fatal(err)
				}
				least, most := 0.0, 0.0
				for j := range los {
					a, b, ok := p.PriceRange(&los[j], &his[j], &e.me, &e.th, least, math.Inf(1))
					if !ok {
						t.Fatalf("no bound under no limit: %+v", inst)
					}
					least, most = least+a, most+b
				}
				for _, m := range []int64{rg.Lo, rg.Hi, rg.Lo + r.Int64N(rg.Hi-rg.Lo+1)} {
					e.s = motif.Shape{M: m, N: nk[0], K: nk[1], In: plan.DtypeBF16, Out: plan.DtypeBF16}
					ws, err := e.launches(inst)
					if err != nil {
						t.Fatal(err)
					}
					if len(ws) != len(los) {
						t.Fatalf("%+v: %d launches at M %d, %d bounded", inst, len(ws), m, len(los))
					}
					sum := 0.0
					for j, w := range ws {
						within(t, los[j], w, his[j])
						full := p.Price(w, &e.me, &e.th)
						x := full.Device + full.Host
						limit := (sum + x) * (0.5 + r.Float64())
						got, ok := p.PriceUnder(&w, &e.me, &e.th, sum, limit)
						switch {
						case ok && got != full:
							t.Fatalf("%+v M %d: %+v under a limit, %+v without", inst, m, got, full)
						case !ok && sum+x <= limit:
							t.Fatalf("%+v M %d: refused at %g under the limit %g", inst, m, sum+x, limit)
						case ok:
							given++
						default:
							refused++
						}
						sum += x
					}
					// The bounds are compared with the slack an argmin gives them for rounding.
					if sum < least*(1-1e-9) || sum > most*(1+1e-9) {
						t.Fatalf("%+v at M %d of [%d, %d], N %d K %d: price %g outside [%g, %g]", inst, m, rg.Lo, rg.Hi, nk[0], nk[1], sum, least, most)
					}
					if most < 2*least {
						tight++
					}
				}
			}
		}
	}
	if refused == 0 || given == 0 || tight == 0 {
		t.Errorf("%d refused, %d given, %d tight bounds: a law is vacuous", refused, given, tight)
	}
}

// GIVEN cuBLAS's recorded tiles on compute capability 10 at real weight shapes WHEN the candidates of an octave of M are listed
// and each one's floor is taken at the octave's start THEN at any M of the octave no candidate is cheaper than its floor, and the
// cheapest of the list is the cheapest of every tile. This is what lets an argmin leave a tile out without changing a choice.
func TestTheTilesOfAnOctaveHoldItsWinner(t *testing.T) {
	th, err := theta.Resolve(layeredtest.Theta(t), theta.Target{Chip: layeredtest.Chip(t)})
	if err != nil {
		t.Fatal(err)
	}
	r := rand.New(rand.NewPCG(5, 5))
	chip := *layeredtest.Chip(t)
	chip.SMClockMHz = 1980
	e := env{th: th.Read(), me: motif.Env{Chip: &chip, SMs: 132}}
	all, listed, floors := 0, 0, 0
	for _, nk := range [][2]int64{{8192, 40_960}, {7168, 16_384}, {2048, 8192}, {256, 4096}, {64, 512}} {
		for range 40 {
			m := 1 + int64(math.Exp(r.Float64()*math.Log(9000)))
			o := dispatch.RangeOf(m).Octave()
			if m < o.Lo || m > o.Hi {
				t.Fatalf("M %d is outside its octave [%d, %d]", m, o.Lo, o.Hi)
			}
			at := func(m int64) motif.Shape {
				return motif.Shape{M: m, N: nk[0], K: nk[1], In: plan.DtypeBF16, Out: plan.DtypeBF16}
			}
			lo := at(o.Lo)
			e.s = at(m)
			every, some := cublas.Tiled(&lo, math.MaxInt64, nil), cublas.Tiled(&lo, o.Hi, nil)
			all, listed = all+len(every), listed+len(some)
			for _, inst := range some {
				p, err := e.Price(inst)
				if err != nil {
					t.Fatal(err)
				}
				f := gemm.CublasFloor(inst, &lo, &e.me)
				if f > p.Device*(1+1e-9) {
					t.Fatalf("%+v at M %d takes %g, under its floor %g from M %d", inst, m, p.Device, f, o.Lo)
				}
				if f > 0 {
					floors++
				}
			}
			want, err := dispatch.Argmin(every, &e)
			if err != nil {
				t.Fatal(err)
			}
			if got, err := dispatch.Argmin(some, &e); err != nil || got != want {
				t.Errorf("M %d N %d K %d: chose %+v, %+v among every tile (%v)", m, nk[0], nk[1], got.Instance(), want.Instance(), err)
			}
		}
	}
	if listed == all || floors == 0 {
		t.Errorf("%d of %d candidates listed, %d floors: a law is vacuous", listed, all, floors)
	}
}
