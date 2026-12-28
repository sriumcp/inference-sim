package waves_test

import (
	"github.com/inference-sim/inference-sim/substrate/contracts/spec/coefficient"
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

// GIVEN θ with a time of its own for a tensor binding (t_view) and for a Python frame (t_frame), and θ without one of them
// WHEN host work holding operations, bindings and frames is priced
// THEN each count is priced at its own time, a count whose time θ lacks at t_pyop, and a time is read only when its
// count is not zero.
func TestHostActionsPriceAtTheirOwnTimes(t *testing.T) {
	chip := layeredtest.Chip(t)
	env := &motif.Env{Chip: chip, SMs: chip.SMCount}
	resolve := func(sets []*coefficient.Set) *theta.Theta {
		th, err := theta.Resolve(sets, theta.Target{Chip: chip})
		if err != nil {
			t.Fatal(err)
		}
		return th
	}
	full := resolve(layeredtest.Theta(t))
	r := full.Read()
	py, view, frame := r.At(theta.TPyop), r.At(theta.TView), r.At(theta.TFrame)
	if !(view < py && frame < py) {
		t.Fatalf("t_view %g or t_frame %g is not below t_pyop %g", view, frame, py)
	}
	for _, c := range []struct {
		name        string
		th          *theta.Theta
		view, frame float64
	}{
		{"all", full, view, frame},
		{"no t_view", resolve(layeredtest.ThetaWithout(t, "t_view")), py, frame},
		{"no t_frame", resolve(layeredtest.ThetaWithout(t, "t_frame")), view, py},
	} {
		for _, n := range [][3]float64{{80, 0, 12}, {20, 3, 21}, {0, 0, 7}, {1, 0, 0}, {13, 155, 279}, {0, 5, 0}} {
			v := c.th.Read()
			h := waves.Pricer{}.Price(motif.Work{HostOps: n[0], HostViews: n[1], HostFrames: n[2], HostChannel: motif.HostStep}, env, &v).Host
			if want := n[0]*py + n[1]*c.view + n[2]*c.frame; math.Abs(h-want) > 1e-15 {
				t.Errorf("%s %v: host %g, want %g", c.name, n, h, want)
			}
			if used := v.Used(); used.Has(theta.TView) && n[1] == 0 || used.Has(theta.TFrame) && n[2] == 0 {
				t.Errorf("%s %v: read a time of an action it does not hold", c.name, n)
			}
		}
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

// GIVEN a launch bound by its arithmetic and one bound by the HBM, on a GPU that states its SM clock
// WHEN the clock rises THEN the first gets faster and the second does not, and no launch gets slower; stating the clock the
// datasheet peak implies changes nothing.
func TestTheSMClockSpeedsUpTheArithmeticAlone(t *testing.T) {
	th, err := theta.Resolve(layeredtest.Theta(t), theta.Target{Chip: layeredtest.Chip(t)})
	if err != nil {
		t.Fatal(err)
	}
	v := th.Read()
	at := func(mhz float64, w motif.Work) float64 {
		c := *layeredtest.Chip(t)
		c.SMClockMHz = mhz
		return waves.Pricer{}.Price(w, &motif.Env{Chip: &c, SMs: 132}, &v).Device
	}
	compute, memory := motif.NewWork(), motif.NewWork()
	compute.Grid, compute.Units, compute.TCBF16 = 1320, 1320, 1e10
	memory.Grid, memory.Units, memory.HBM = 1320, 1320, 1e10
	implied := layeredtest.Chip(t).FP32Peak * 1e6 / (132 * 256)
	for name, w := range map[string]motif.Work{"arithmetic": compute, "HBM": memory} {
		if unstated, same := at(0, w), at(implied, w); rel(unstated, same) > 1e-9 {
			t.Errorf("%s: %g at the implied clock, %g with none stated", name, same, unstated)
		}
	}
	if slow, fast := at(1500, compute), at(1800, compute); rel(slow/fast, 1.2) > 0.02 {
		t.Errorf("a clock 1.2 times as fast speeds arithmetic up %g times", slow/fast)
	}
	if slow, fast := at(1500, memory), at(1800, memory); fast > slow || rel(slow, fast) > 0.02 {
		t.Errorf("the clock moves an HBM-bound launch from %g to %g", slow, fast)
	}
}

// GIVEN a GPU that states the tensor operations a second it keeps up within its power limit
// WHEN a launch grows from a few operations to many THEN no launch runs them faster than that rate, an 8-bit one counted half;
// a short launch, or one that waits for memory, takes what it takes without a limit.
func TestNoLaunchOutrunsThePowerLimit(t *testing.T) {
	th, err := theta.Resolve(layeredtest.Theta(t), theta.Target{Chip: layeredtest.Chip(t)})
	if err != nil {
		t.Fatal(err)
	}
	env := &motif.Env{Chip: layeredtest.Chip(t), SMs: 132}
	price := func(w motif.Work, v theta.View) float64 { return waves.Pricer{}.Price(w, env, &v).Device }
	free := th.Read()
	limited := func(rate float64) theta.View {
		th, err := theta.Resolve(layeredtest.ThetaWith(t, "sfu_rate", "tensor_rate", rate/1e6), theta.Target{Chip: layeredtest.Chip(t)})
		if err != nil {
			t.Fatal(err)
		}
		return th.Read()
	}
	for _, fp8 := range []bool{false, true} {
		held := 0
		for _, ops := range []float64{1e8, 1e10, 1e12, 1e14} {
			w := motif.NewWork()
			w.Grid, w.Units = 1320, 1320
			sixteen := ops
			if w.TCBF16 = ops / w.Units; fp8 {
				w.TCBF16, w.TCFP8, sixteen = 0, ops/w.Units, ops/2
			}
			unlimited := price(w, free)
			for _, share := range []float64{0.5, 2} { // of the rate the launch reaches with no limit
				rate := share * sixteen / unlimited
				got := price(w, limited(rate))
				if got < unlimited || got < sixteen/rate*(1-1e-12) {
					t.Errorf("%g operations (8-bit %v) take %g s under %g a second, %g with no limit", ops, fp8, got, rate, unlimited)
				}
				if share > 1 && rel(got, unlimited) > 1e-12 {
					t.Errorf("%g operations (8-bit %v) under a limit they do not reach take %g s, %g without it", ops, fp8, got, unlimited)
				}
				if got > unlimited {
					held++
				}
			}
			w.HBM = 1e13
			if a, b := price(w, free), price(w, limited(sixteen/unlimited/2)); ops < 1e12 && a != b {
				t.Errorf("a launch that waits for memory takes %g s under a power limit, %g without", b, a)
			}
		}
		if held == 0 {
			t.Error("no launch reaches its limit: the law is vacuous")
		}
	}
}
