package waves_test

import (
	"github.com/inference-sim/inference-sim/substrate/contracts/spec/coefficient"
	"github.com/inference-sim/inference-sim/substrate/load"
	"math"
	"testing"

	"github.com/inference-sim/inference-sim/substrate/kernel/layered/layeredtest"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/layeredtest/r3"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/waves"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/theta"
)

func rel(a, b float64) float64 {
	if a == b {
		return 0
	}
	return math.Abs(a-b) / math.Max(math.Abs(a), math.Abs(b))
}

// GIVEN every launch round 3's pin recipe lowers for gpt-oss-120b at TP 1-8 (one alternative only)
// WHEN the waves Pricer prices each at round 3's θ of record (h200-r11a) and an op's launches are summed
// THEN the op's (G, H) equal the Python reference's (stepmodel _op_price) to 1e-12: the port of the
// form is exact (differential test; the reference is frozen in the fixture).
func TestPricerMatchesTheRound3WavesForm(t *testing.T) {
	fx := r3.Load(t)
	th, err := theta.Resolve(layeredtest.ThetaR11a(t), theta.Target{Chip: layeredtest.Chip(t)})
	if err != nil {
		t.Fatal(err)
	}
	env := &motif.Env{Chip: layeredtest.Chip(t), SMs: layeredtest.Chip(t).SMCount}
	n := 0
	for _, c := range fx.Configs {
		for _, s := range c.Steps {
			for name, op := range s.Ops {
				l := c.Find(name, op.Key)
				if l == nil {
					t.Fatalf("tp%d %s key %v: no lowering in the fixture", c.TP, name, op.Key)
				}
				multi := false
				for _, la := range l.Launches {
					multi = multi || la.Alt != 0
				}
				if multi {
					continue // alternatives: an argmin, checked at Layer 4
				}
				var G, H float64
				for _, la := range l.Launches {
					v := th.Read()
					p := waves.Pricer{}.Price(la.Work(), env, &v)
					G += p.Device
					H += p.Host
				}
				if rel(G, op.G) > 1e-12 || rel(H, op.H) > 1e-12 {
					t.Errorf("tp%d %s %v: G %.17g H %.17g, reference %.17g %.17g", c.TP, name, op.Key, G, H, op.G, op.H)
				}
				n++
			}
		}
	}
	if n < 500 {
		t.Fatalf("only %d op prices compared", n)
	}
}

// GIVEN a launch WHEN any one work term grows THEN its device price does not fall (monotone in work),
// and the zero Work prices to nothing.
func TestPriceIsMonotoneInWork(t *testing.T) {
	th, err := theta.Resolve(layeredtest.Theta(t), theta.Target{Chip: layeredtest.Chip(t)})
	if err != nil {
		t.Fatal(err)
	}
	env := &motif.Env{Chip: layeredtest.Chip(t), SMs: 132}
	base := motif.NewWork()
	base.Grid, base.Units, base.TCBF16, base.CC, base.HBM, base.L2 = 264, 264, 1e6, 1e5, 1e8, 1e8
	price := func(w motif.Work) motif.Priced { v := th.Read(); return waves.Pricer{}.Price(w, env, &v) }
	p0 := price(base)
	grow := []func(*motif.Work){
		func(w *motif.Work) { w.TCBF16 *= 2 }, func(w *motif.Work) { w.CC *= 4 }, func(w *motif.Work) { w.HBM *= 2 },
		func(w *motif.Work) { w.L2 *= 8 }, func(w *motif.Work) { w.Units *= 2 }, func(w *motif.Work) { w.Dep++ },
		func(w *motif.Work) { w.LinkBytes += 1e6 }, func(w *motif.Work) { w.UChain += 10 },
	}
	for i, g := range grow {
		w := base
		g(&w)
		if p := price(w); p.Device < p0.Device {
			t.Errorf("growth %d lowered the device price %g -> %g", i, p0.Device, p.Device)
		}
	}
	if p := price(motif.Work{}); p.Device != 0 || p.Host != 0 {
		t.Errorf("zero Work priced %+v", p)
	}
	w := motif.Work{HostOps: 3, Replays: 2}
	v := th.Read()
	if p := price(w); rel(p.Host, 3*v.At(theta.TPyop)+2*waves.Driver(&v)) > 1e-15 || p.Device != 0 {
		t.Errorf("host-only work priced %+v", p)
	}
}

// GIVEN θ without t_frame (V0) and with V1's t_frame overlay
// WHEN host work holding operations, views and frames is priced
// THEN V0 prices all three at t_pyop, bit for bit as one count (today's expression); V1 prices the
// frames at t_frame and the rest at t_pyop; work with no frames prices the same under both and
// does not read t_frame; and V1 with t_frame set to t_pyop reproduces V0 (metamorphic).
func TestFramesPriceAtTFrameOnlyWhenThetaHasIt(t *testing.T) {
	chip := layeredtest.Chip(t)
	env := &motif.Env{Chip: chip, SMs: chip.SMCount}
	d, err := load.Open(load.Options{RegistryOverlays: []string{"../../../../registry/experiments/invariance/theta/v1-tframe"}})
	if err != nil {
		t.Fatal(err)
	}
	v0, err := theta.Resolve(layeredtest.Theta(t), theta.Target{Chip: chip})
	if err != nil {
		t.Fatal(err)
	}
	v1, err := theta.Resolve(d.LayeredSets(), theta.Target{Chip: chip})
	if err != nil {
		t.Fatal(err)
	}
	if v0.Has(theta.TFrame) || !v1.Has(theta.TFrame) {
		t.Fatalf("t_frame: V0 %v, V1 %v", v0.Has(theta.TFrame), v1.Has(theta.TFrame))
	}
	r0, r1 := v0.Read(), v1.Read()
	py, fr := r0.At(theta.TPyop), r1.At(theta.TFrame)
	price := func(th *theta.Theta, w motif.Work) (float64, theta.Mask) {
		v := th.Read()
		p := waves.Pricer{}.Price(w, env, &v)
		return p.Host, v.Used()
	}
	for _, c := range [][3]float64{{80, 0, 12}, {20, 3, 21}, {0, 0, 7}, {1, 0, 0}, {13, 155, 279}} {
		w := motif.Work{HostOps: c[0], HostViews: c[1], HostFrames: c[2], HostChannel: motif.HostStep}
		h0, _ := price(v0, w)
		if want := (c[0] + c[1] + c[2]) * py; h0 != want {
			t.Errorf("V0 %v: host %.17g, want %.17g (t_pyop per action)", c, h0, want)
		}
		h1, used := price(v1, w)
		want := c[2] * fr
		if c[0]+c[1] != 0 {
			want += (c[0] + c[1]) * py
		}
		if math.Abs(h1-want) > 1e-18 {
			t.Errorf("V1 %v: host %.17g, want %.17g", c, h1, want)
		}
		if c[2] == 0 && (h1 != h0 || used.Has(theta.TFrame)) {
			t.Errorf("V1 %v without frames: host %.17g vs V0 %.17g, read t_frame %v", c, h1, h0, used.Has(theta.TFrame))
		}
		if c[2] > 0 && !(h1 < h0) {
			t.Errorf("V1 %v: frames at t_frame (%g) < t_pyop (%g) must lower the host price: %g vs %g", c, fr, py, h1, h0)
		}
	}
	// Metamorphic: V1's set with t_frame = t_pyop prices as V0 does (to rounding).
	var eq []*coefficient.Set
	for _, s := range d.LayeredSets() {
		if s.Name == "h200-tframe" {
			c := *s
			c.Coefficients = append([]coefficient.Entry(nil), s.Coefficients...)
			c.Coefficients[0].Value = py * 1e6
			s = &c
		}
		eq = append(eq, s)
	}
	veq, err := theta.Resolve(eq, theta.Target{Chip: chip})
	if err != nil {
		t.Fatal(err)
	}
	w := motif.Work{HostOps: 20, HostFrames: 21, HostChannel: motif.HostStep}
	a, _ := price(v0, w)
	b, _ := price(veq, w)
	if rel(a, b) > 1e-12 {
		t.Errorf("t_frame = t_pyop: %.17g vs V0 %.17g", b, a)
	}
}

// GIVEN launches of one shape on more or fewer CTAs WHEN priced THEN each launch's SM hold is its
// device time beyond the launch floor scaled by the share of the SMs its resident CTAs occupy: a
// launch filling every SM (grid >= occupancy x SMs) holds them for all of that time; a grid of
// half the SMs at occupancy 1, or of every SM at occupancy 2, holds half; the hold never exceeds
// the device time; and the zero Work holds nothing.
func TestSMHoldIsTheResidentShareOfTheDeviceTime(t *testing.T) {
	th, err := theta.Resolve(layeredtest.Theta(t), theta.Target{Chip: layeredtest.Chip(t)})
	if err != nil {
		t.Fatal(err)
	}
	env := &motif.Env{Chip: layeredtest.Chip(t), SMs: 132}
	price := func(w motif.Work) motif.Priced { v := th.Read(); return waves.Pricer{}.Price(w, env, &v) }
	v := th.Read()
	floor := v.At(theta.TLaunch)
	for _, tc := range []struct {
		grid, occ, share float64
	}{
		{264, 1, 1}, {132, 1, 1}, {66, 1, 0.5}, {132, 2, 0.5}, {33, 1, 0.25}, {1, 8, 1.0 / (8 * 132)},
	} {
		w := motif.NewWork()
		w.Grid, w.Units, w.Occ, w.HBM, w.L2, w.UChain = tc.grid, tc.grid, tc.occ, 4e7, 4e7, 3
		p := price(w)
		if want := (p.Device - floor) * tc.share; rel(p.SM, want) > 1e-12 {
			t.Errorf("grid %v occ %v: hold %g, want %g", tc.grid, tc.occ, p.SM, want)
		}
		if p.SM > p.Device || p.SM <= 0 {
			t.Errorf("grid %v occ %v: hold %g outside (0, device %g]", tc.grid, tc.occ, p.SM, p.Device)
		}
	}
	if p := price(motif.Work{}); p.SM != 0 {
		t.Errorf("zero Work holds %g", p.SM)
	}
}

// GIVEN a launch whose latency path binds (one wave, a long chain) and one whose throughput path
// binds by far (many waves of heavy tensor work at four resident units per SM, little traffic), each with memory traffic
// WHEN a growing share of its memory time is stated serial with each unit's own work (MemSerial)
// THEN the latency-bound price rises strictly with the share; the throughput-bound price does not
// move (the serial traffic hides under the throughput path); and a launch without traffic is
// priced the same at any share.
func TestSerialMemoryLiesOnTheLatencyPathOnly(t *testing.T) {
	th, err := theta.Resolve(layeredtest.Theta(t), theta.Target{Chip: layeredtest.Chip(t)})
	if err != nil {
		t.Fatal(err)
	}
	env := &motif.Env{Chip: layeredtest.Chip(t), SMs: 132}
	price := func(w motif.Work, f float64) float64 {
		w.MemSerial = f
		v := th.Read()
		return waves.Pricer{}.Price(w, env, &v).Device
	}
	lat := motif.NewWork()
	lat.Grid, lat.Units, lat.TCBF16, lat.UChain, lat.HBM, lat.L2 = 132, 132, 1e3, 200, 2e7, 2e7
	prev := price(lat, 0)
	for _, f := range []float64{0.25, 0.5, 1} {
		if p := price(lat, f); !(p > prev) {
			t.Errorf("latency-bound: share %v priced %v, not above %v", f, p, prev)
		} else {
			prev = p
		}
	}
	thr := motif.NewWork()
	thr.Grid, thr.Units, thr.Occ, thr.TCBF16, thr.HBM, thr.L2 = 132*64, 132*64, 4, 1e9, 1e5, 1e5
	if a, b := price(thr, 0), price(thr, 1); a != b {
		t.Errorf("throughput-bound: share 1 priced %v, share 0 %v", b, a)
	}
	none := lat
	none.HBM, none.L2 = 0, 0
	if a, b := price(none, 0), price(none, 1); a != b {
		t.Errorf("no traffic: share 1 priced %v, share 0 %v", b, a)
	}
}

// GIVEN a launch AND the same launch stating a lockstep serial path (PREREG3 amendment M)
// WHEN it is priced at one and at two resident CTAs per SM, and with the path doubled
// THEN the path adds waves x (barriers t_chain + trips lat + smem bytes / smem rate) to the device
// price at either occupancy — a second resident CTA does not hide it, unlike the per-unit chain —
// the addition is linear in the path, and a launch stating none prices as before, bit for bit.
func TestLockstepSerialPathIsNotHiddenByCoResidentCTAs(t *testing.T) {
	th, err := theta.Resolve(layeredtest.Theta(t), theta.Target{Chip: layeredtest.Chip(t)})
	if err != nil {
		t.Fatal(err)
	}
	env := &motif.Env{Chip: layeredtest.Chip(t), SMs: 132}
	price := func(w motif.Work) float64 { v := th.Read(); return waves.Pricer{}.Price(w, env, &v).Device }
	base := motif.NewWork()
	base.Grid, base.Units, base.TCBF16, base.CC, base.MMAV2 = 528, 528, 2e6, 2e5, 1 // no memory: the compute path alone
	v := th.Read()
	perWave := map[float64]float64{}
	for _, occ := range []float64{1, 2} {
		w := base
		w.Occ = occ
		p0 := price(w)
		waves := math.Ceil(w.Units / (occ * 132))
		bt := w
		bt.SerialChain, bt.SerialTrips = 40, 6
		if want := waves * (40*v.At(theta.TChain) + 6*v.At(theta.Lat)); rel(price(bt)-p0, want) > 1e-9 {
			t.Errorf("occ %v: barriers and trips added %g, want waves %v x path = %g", occ, price(bt)-p0, waves, want)
		}
		full := bt
		full.SerialSmem = 3e4
		perWave[occ] = (price(full) - p0) / waves
		dbl := full
		dbl.SerialChain, dbl.SerialTrips, dbl.SerialSmem = 80, 12, 6e4
		if rel(price(dbl)-p0, 2*(price(full)-p0)) > 1e-9 {
			t.Errorf("occ %v: the doubled path added %g, want %g", occ, price(dbl)-p0, 2*(price(full)-p0))
		}
		if occ == 2 {
			chained := w
			chained.UChain = 40 // the per-unit chain: the second CTA overlaps it
			if price(chained)-p0 >= price(bt)-p0 {
				t.Errorf("the per-unit chain (%g) is not hidden by a second CTA more than the lockstep path (%g)", price(chained)-p0, price(bt)-p0)
			}
		}
	}
	if rel(perWave[1], perWave[2]) > 1e-12 || perWave[1] <= 0 {
		t.Errorf("per-wave serial cost %g at one CTA per SM, %g at two: a co-resident CTA changed it", perWave[1], perWave[2])
	}
}

// GIVEN θ with t_view (theta/r14) and θ without it
// WHEN host work with operations, tensor bindings and Python frames is priced
// THEN r14 prices the bindings alone at t_view and reads it only when there are any.
func TestBindingsPriceAtTViewOnlyWhenThetaHasIt(t *testing.T) {
	chip := layeredtest.Chip(t)
	env := &motif.Env{Chip: chip, SMs: chip.SMCount}
	resolve := func(dir string) *theta.Theta {
		d, err := load.Open(load.Options{RegistryOverlays: []string{"../../../../registry/experiments/invariance/theta/" + dir}})
		if err != nil {
			t.Fatal(err)
		}
		th, err := theta.Resolve(d.LayeredSets(), theta.Target{Chip: chip})
		if err != nil {
			t.Fatal(err)
		}
		return th
	}
	without, with := resolve("r13"), resolve("r14")
	r := with.Read()
	saved := r.At(theta.TPyop) - r.At(theta.TView)
	if saved <= 0 {
		t.Fatalf("t_view %g is not below t_pyop %g", r.At(theta.TView), r.At(theta.TPyop))
	}
	for _, c := range [][3]float64{{3, 60, 61}, {0, 5, 0}, {80, 0, 12}} {
		w := motif.Work{HostOps: c[0], HostViews: c[1], HostFrames: c[2], HostChannel: motif.HostStep}
		a, b := without.Read(), with.Read()
		h0, h1 := waves.Pricer{}.Price(w, env, &a).Host, waves.Pricer{}.Price(w, env, &b).Host
		if math.Abs(h0-h1-c[1]*saved) > 1e-15 {
			t.Errorf("%v: host %g without t_view, %g with it; want %g less", c, h0, h1, c[1]*saved)
		}
		if used := b.Used(); used.Has(theta.TView) != (c[1] > 0) {
			t.Errorf("%v: read t_view %v", c, used.Has(theta.TView))
		}
	}
}
