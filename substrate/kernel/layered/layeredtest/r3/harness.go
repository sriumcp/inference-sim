package r3

import (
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
// Facts are empty (the round-3 lowerings read no compiled fact).
type Harness struct {
	Rows    []facts.Row
	Chooser dispatch.Chooser
	Ctx     dispatch.Ctx
	th      *theta.Theta
	env     motif.Env
}

// NewHarness is a harness over rows and ch on the catalog's H200.
func NewHarness(t testing.TB, rows []facts.Row, ch dispatch.Chooser) *Harness {
	t.Helper()
	c := layeredtest.Chip(t)
	th, err := theta.Resolve(layeredtest.Theta(t), theta.Target{Chip: c})
	if err != nil {
		t.Fatal(err)
	}
	return &Harness{Rows: rows, Chooser: ch, th: th, env: motif.Env{Chip: c, SMs: c.SMCount}, Ctx: dispatch.Ctx{SMs: int32(c.SMCount)}}
}

type henv struct {
	h *Harness
	p *op.Problem
}

func (e *henv) Facts(facts.Instance) (facts.KernelFacts, error) { return facts.KernelFacts{}, nil }

func (e *henv) Price(inst facts.Instance) (motif.Priced, error) {
	G, H, err := e.h.cost(e.p, inst)
	return motif.Priced{Device: G, Host: H}, err
}

func (h *Harness) cost(p *op.Problem, inst facts.Instance) (G, H float64, err error) {
	ws, err := motifs.Coster{}.CostAll(inst, p.Desc.Shape, p.Load, facts.KernelFacts{}, &h.env, nil)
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
		g, hh, err := h.cost(p, ch.Instance())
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
