package waves_test

import (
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
// WHEN the waves Pricer prices each at the θ of record and an op's launches are summed
// THEN the op's (G, H) equal the Python reference's (stepmodel _op_price) to 1e-12: the port of the
// form is exact (differential test; the reference is frozen in the fixture).
func TestPricerMatchesTheRound3WavesForm(t *testing.T) {
	fx := r3.Load(t)
	th, err := theta.Resolve(layeredtest.Theta(t), theta.Target{Chip: layeredtest.Chip(t)})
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
