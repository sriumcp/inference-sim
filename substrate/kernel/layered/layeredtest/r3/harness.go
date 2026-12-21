package r3

import (
	"github.com/inference-sim/inference-sim/substrate/contracts/spec/coefficient"
	"testing"

	"github.com/inference-sim/inference-sim/substrate/kernel/layered/dispatch"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/facts"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/layeredtest"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/motifs"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/waves"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/op"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/theta"
)

// Harness prices problems the way the layered core does (Layer 4 choice with an argmin env, Layer 3
// motifs, the waves Pricer at the θ of record), without the core: the parity tests' common path.
// Facts are empty unless Source is set (the round-3 lowerings read no compiled fact; Marlin reads
// its register count from the engine's Layer 2 source).
type Harness struct {
	Source  facts.Source
	Rows    []facts.Row
	Chooser dispatch.Chooser
	Ctx     dispatch.Ctx
	th      *theta.Theta
	env     motif.Env
}

// NewHarness is a harness over rows and ch on the catalog's H200, at round 3's θ of record
// (h200-r11a): the θ a comparison with a round-3 reference prices at.
func NewHarness(t testing.TB, rows []facts.Row, ch dispatch.Chooser) *Harness {
	t.Helper()
	return NewHarnessAt(t, rows, ch, layeredtest.ThetaR11a(t))
}

// NewHarnessAt is NewHarness at the θ sets given (a model's own, to compare with its core).
func NewHarnessAt(t testing.TB, rows []facts.Row, ch dispatch.Chooser, sets []*coefficient.Set) *Harness {
	t.Helper()
	c := layeredtest.Chip(t)
	th, err := theta.Resolve(sets, theta.Target{Chip: c})
	if err != nil {
		t.Fatal(err)
	}
	return &Harness{Rows: rows, Chooser: ch, th: th, env: motif.Env{Chip: c, SMs: c.SMCount}, Ctx: dispatch.Ctx{SMs: int32(c.SMCount)}}
}

type henv struct {
	h *Harness
	p *op.Problem
}

func (e *henv) Facts(inst facts.Instance) (facts.KernelFacts, error) {
	if e.h.Source == nil {
		return facts.KernelFacts{}, nil
	}
	return e.h.Source.Facts(facts.KeyOf(e.h.Rows[e.p.Row], inst))
}

func (e *henv) Price(inst facts.Instance) (motif.Priced, error) {
	f, err := e.Facts(inst)
	if err != nil {
		return motif.Priced{}, err
	}
	G, H, err := e.h.cost(e.p, inst, f)
	return motif.Priced{Device: G, Host: H}, err
}

func (h *Harness) cost(p *op.Problem, inst facts.Instance, f facts.KernelFacts) (G, H float64, err error) {
	ws, err := motifs.Coster{}.CostAll(inst, p.Desc.Shape, p.Load, f, &h.env, nil)
	if err != nil {
		return 0, 0, err
	}
	for _, w := range ws {
		if w == (motif.Work{}) {
			continue
		}
		v := h.th.Read()
		pr := waves.Pricer{}.Price(w, &h.env, &v)
		G += pr.Device
		H += pr.Host
	}
	return G, H, nil
}

// Price is the summed (device, host) price of probs.
func (h *Harness) Price(t testing.TB, probs []op.Problem) (G, H float64) {
	t.Helper()
	for i := range probs {
		p := &probs[i]
		q := dispatch.Query{Row: h.Rows[p.Row], Desc: p.Desc, Ctx: h.Ctx}
		ch, err := h.Chooser.Choose(&q, &henv{h: h, p: p})
		if err != nil {
			t.Fatal(err)
		}
		f, err := (&henv{h: h, p: p}).Facts(ch.Instance())
		if err != nil {
			t.Fatal(err)
		}
		g, hh, err := h.cost(p, ch.Instance(), f)
		if err != nil {
			t.Fatal(err)
		}
		G += g
		H += hh
	}
	return G, H
}

// View is a fresh read of the harness's θ (for tests that check a term directly).
func (h *Harness) View() theta.View { return h.th.Read() }

// Priced is one work vector of a problem with its price (diagnostics).
type Priced struct {
	Instance facts.Instance
	Work     motif.Work
	Price    motif.Priced
}

// Detail is every work vector of probs with its price, in launch order.
func (h *Harness) Detail(t testing.TB, probs []op.Problem) []Priced {
	t.Helper()
	var out []Priced
	for i := range probs {
		p := &probs[i]
		q := dispatch.Query{Row: h.Rows[p.Row], Desc: p.Desc, Ctx: h.Ctx}
		e := &henv{h: h, p: p}
		ch, err := h.Chooser.Choose(&q, e)
		if err != nil {
			t.Fatal(err)
		}
		f, err := e.Facts(ch.Instance())
		if err != nil {
			t.Fatal(err)
		}
		ws, err := motifs.Coster{}.CostAll(ch.Instance(), p.Desc.Shape, p.Load, f, &h.env, nil)
		if err != nil {
			t.Fatal(err)
		}
		for _, w := range ws {
			if w == (motif.Work{}) {
				continue
			}
			v := h.th.Read()
			out = append(out, Priced{Instance: ch.Instance(), Work: w, Price: waves.Pricer{}.Price(w, &h.env, &v)})
		}
	}
	return out
}

// PriceWork is one work vector's price at the harness's θ (a round-3 launch's, through Launch.Work).
func (h *Harness) PriceWork(w motif.Work) motif.Priced {
	v := h.th.Read()
	return waves.Pricer{}.Price(w, &h.env, &v)
}
