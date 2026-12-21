package waves_test

import (
	"math/rand"
	"testing"

	"github.com/inference-sim/inference-sim/substrate/kernel/layered/layeredtest"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/waves"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/theta"
)

// GIVEN random memory-bound launches (HBM bytes, grid, occupancy) at the θ of record
// WHEN each is priced with no in-flight limit, with a limit too large to bind, and with limits
// that bind (Work.InFlight, DECODE_GAP §18)
// THEN no limit and a non-binding limit price identically to the bit; a binding limit never prices
// below no limit; more bytes in flight, or more resident CTAs, never price higher; CTAs beyond the
// resident ones (grid over occupancy x SMs) add no rate; and where the limit binds and the HBM term
// dominates, halving the bytes in flight raises the device time (Little's law: rate =
// resident x InFlight / lat).
func TestInFlightIsLittlesLawOnTheHBMRate(t *testing.T) {
	c := layeredtest.Chip(t)
	th, err := theta.Resolve(layeredtest.Theta(t), theta.Target{Chip: c})
	if err != nil {
		t.Fatal(err)
	}
	env := &motif.Env{Chip: c, SMs: c.SMCount}
	S := float64(c.SMCount)
	price := func(w motif.Work) float64 {
		v := th.Read()
		return waves.Pricer{}.Price(w, env, &v).Device
	}
	r := rand.New(rand.NewSource(18))
	for i := 0; i < 5000; i++ {
		w := motif.NewWork()
		w.Grid = float64(1 + r.Intn(600))
		w.Units = w.Grid
		w.Occ = float64(1 + r.Intn(4))
		w.HBM = float64(1+r.Intn(400)) * 1e5
		w.L2 = w.HBM
		w.TCBF16 = float64(r.Intn(3)) * 1e5
		base := price(w)
		big := w
		big.InFlight = 1e15
		if got := price(big); got != base {
			t.Fatalf("%+v: a limit that cannot bind moved the price %v -> %v", w, base, got)
		}
		lo := w
		lo.InFlight = float64(1+r.Intn(64)) * 1024
		pl := price(lo)
		if pl < base {
			t.Fatalf("%+v: a binding limit lowered the price %v -> %v", lo, base, pl)
		}
		more := lo
		more.InFlight *= 2
		if price(more) > pl {
			t.Fatalf("%+v: twice the bytes in flight priced higher", lo)
		}
		wider := lo
		wider.Grid++
		wider.Units++
		if wider.Grid <= wider.Occ*S && price(wider) > pl*(1+1e-12)*(wider.Units/lo.Units) {
			t.Fatalf("%+v: one more resident CTA lowered the rate", lo)
		}
	}
	// One launch where the limit binds: 64 resident CTAs x 4 KiB over lat is far below the HBM cap.
	w := motif.NewWork()
	w.Grid, w.Units, w.HBM, w.L2 = 64, 64, 64e6, 64e6
	w.InFlight = 4096
	a := price(w)
	w.InFlight = 2048
	v := th.Read()
	lat := v.At(theta.Lat)
	// The HBM term is HBM x lat / (64 x InFlight); halving InFlight adds that term once more.
	if b, want := price(w)-a, w.HBM*lat/(64*4096); rel(b, want) > 0.02 {
		t.Fatalf("halving the bytes in flight of an HBM-bound launch added %v s, want %v (Little's law)", b, want)
	}
	// Resident CTAs cap the rate: a grid of 4 waves holds no more bytes in flight than one wave.
	w.InFlight = 4096
	w.Grid, w.Units, w.Occ = S, S, 1
	one := price(w)
	w.Grid, w.Units = 4*S, 4*S
	if four := price(w); four < one {
		t.Fatalf("four waves priced below one wave of the same bytes: %v < %v", four, one)
	}
}
