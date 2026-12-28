package kernelmodel

import (
	"fmt"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/layeredtest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/contracts/kernel"
)

// The proofs of SUB-11 (substrate/contracts/engine/plan/testdata/priced_plan_fields.txt) for the
// plan fields only the layered core reads (DESIGN_R4 Layer 6): each test opens a real deployment,
// lowers its plan, changes one field in a copy, builds the layered core over the copy in the
// same Layer 1 environment and prices the same steps. Each states a law (a direction, an
// equality with another perturbation, or a refusal naming the layer that reads the field), not a
// value.

// clonePlan is a copy of p whose Forward, ForwardRows and EagerHost slices are its own.
func clonePlan(p *plan.PoolPlan) *plan.PoolPlan {
	q := *p
	q.Forward = append([]plan.LoweredLayer(nil), p.Forward...)
	for i := range q.Forward {
		q.Forward[i].EagerHost = new(append([]plan.HostTerm(nil), q.Forward[i].EagerHostTerms()...))
	}
	q.ForwardRows = append([]plan.KernelImpl(nil), p.ForwardRows...)
	return &q
}

// priceWith prices each step (Overlap, seconds) under the layered core over m's plan changed by
// mutate (nil: unchanged). A core that refuses the plan, or a layer that panics while pricing, is
// returned as the error.
func priceWith(t *testing.T, m *Model, mutate func(*plan.PoolPlan), steps ...[]ReqShape) (out []float64, err error) {
	t.Helper()
	if m.layered.theta == nil {
		t.Fatal("the model is not on the layered core")
	}
	low := m.Lowered()
	p := clonePlan(&low.Plan)
	if mutate != nil {
		mutate(p)
	}
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("%v", r)
		}
	}()
	c, err := m.layered.core(p)
	if err != nil {
		return nil, err
	}
	for _, s := range steps {
		out = append(out, c.StepTime(kernel.Batch{Reqs: s}).Overlap.Seconds())
	}
	return out, nil
}

func mustPrice(t *testing.T, m *Model, mutate func(*plan.PoolPlan), steps ...[]ReqShape) []float64 {
	t.Helper()
	out, err := priceWith(t, m, mutate, steps...)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func prefills(b, tokens int) []ReqShape {
	reqs := make([]ReqShape, b)
	for i := range reqs {
		reqs[i] = kernel.ReqShape{Scheduled: tokens, PromptLen: tokens}
	}
	return reqs
}

// eachEntry applies f to every Forward entry of role (all roles when role is "").
func eachEntry(p *plan.PoolPlan, role string, f func(l *plan.LoweredLayer)) int {
	n := 0
	for i := range p.Forward {
		if role == "" || p.Forward[i].Role == role {
			f(&p.Forward[i])
			n++
		}
	}
	return n
}

// GIVEN MiniMax-M2.5 TP4 on the layered core under cudagraph_mode PIECEWISE (host-bound small
// decodes, the A2 regime) and gpt-oss-120b TP1 under the default full graph
// WHEN one host-action count of the plan (plan.HostActions) is raised and the same steps priced
// THEN raising any count never lowers a price, and each raises a step it is paid in: the chain
// and update (per step and per request, the per-request terms by more at the larger batch); the
// pieces' replays and their glue, and the attention split ops' work, in piecewise steps only (a
// full-graph decode prices them not at all: metamorphic); each host class (ops, views, frames)
// by itself. A synchronous scheduler (Async false) runs the chain and the update in series with the
// device, so no step gets cheaper and a full-graph decode dearer; a plan with no host actions is refused.
func TestEachHostActionCountMovesTheLayeredPrice(t *testing.T) {
	t.Setenv("BLIS_CATALOG", layeredtest.UniformCatalog(t))
	t.Setenv("BLIS_REGISTRY", layeredtest.Round3Registry(t)) // a θ without the optional host terms
	pw := strings.Replace(minimaxScenarioDoc, "block_size: 64,", "block_size: 64, compilation_config: {cudagraph_mode: PIECEWISE},", 1)
	mm := openMiniMaxLayered(t, pw, nil)
	gpt := openDSV4(t, strings.ReplaceAll(layeredScenarioDoc, "TP", "1"))
	small, big := uniformDecodes(1, 1000), uniformDecodes(16, 1000)
	scale := func(h *plan.HostCount, f float64) { *h = h.Scale(f) }
	plus := func(h *plan.HostCount, ops, views, frames float64) {
		*h = h.Add(plan.HostCount{Ops: ops, Views: views, Frames: frames})
	}
	for _, c := range []struct {
		name string
		mut  func(a *plan.HostActions)
		// base, when set, is the plan the change is compared with (else the lowered one)
		base func(a *plan.HostActions)
		// graph: whether the change is paid in a full-graph decode step as well
		graph, perRequest bool
	}{
		{name: "Chain", mut: func(a *plan.HostActions) { scale(&a.Chain, 20) }, graph: true},
		{name: "ChainPerRequest", mut: func(a *plan.HostActions) { scale(&a.ChainPerRequest, 200) }, graph: true, perRequest: true},
		{name: "Update", mut: func(a *plan.HostActions) { scale(&a.Update, 400) }, graph: true},
		{name: "UpdatePerRequest", mut: func(a *plan.HostActions) { scale(&a.UpdatePerRequest, 3000) }, graph: true, perRequest: true},
		{name: "Pieces", mut: func(a *plan.HostActions) { a.Pieces *= 3 }},
		// The replays alone: one driver call per piece, with no glue to scale.
		{name: "Pieces replays", mut: func(a *plan.HostActions) { a.Pieces *= 20; a.PieceGlue = plan.HostCount{} }, base: func(a *plan.HostActions) { a.PieceGlue = plan.HostCount{} }},
		{name: "PieceGlue", mut: func(a *plan.HostActions) { scale(&a.PieceGlue, 5) }},
		{name: "EagerAttention", mut: func(a *plan.HostActions) { scale(&a.EagerAttention, 5) }},
		{name: "HostCount.Ops", mut: func(a *plan.HostActions) { plus(&a.PieceGlue, 20, 0, 0) }},
		{name: "HostCount.Views", mut: func(a *plan.HostActions) { plus(&a.PieceGlue, 0, 20, 0) }},
		{name: "HostCount.Frames", mut: func(a *plan.HostActions) { plus(&a.PieceGlue, 0, 0, 20) }},
	} {
		t.Run(c.name, func(t *testing.T) {
			mut := func(p *plan.PoolPlan) { c.mut(&p.HostActions) }
			var from func(p *plan.PoolPlan)
			if c.base != nil {
				from = func(p *plan.PoolPlan) { c.base(&p.HostActions) }
			}
			base, got := mustPrice(t, mm, from, small, big), mustPrice(t, mm, mut, small, big)
			for i := range base {
				if got[i] <= base[i] {
					t.Errorf("piecewise step %d: %.3f us raised to %.3f us; a larger count must cost more", i, base[i]*1e6, got[i]*1e6)
				}
			}
			if c.perRequest && got[1]-base[1] <= got[0]-base[0] {
				t.Errorf("a per-request count adds %.3f us at 16 requests, not more than %.3f us at 1", (got[1]-base[1])*1e6, (got[0]-base[0])*1e6)
			}
			gb, gg := mustPrice(t, gpt, from, small), mustPrice(t, gpt, mut, small)
			switch {
			case c.graph && gg[0] <= gb[0]:
				t.Errorf("full-graph decode: %.3f us, %.3f us raised; the count is paid in every step", gb[0]*1e6, gg[0]*1e6)
			case !c.graph && gg[0] != gb[0]:
				t.Errorf("full-graph decode: %.3f us moved to %.3f us; a full graph runs no piece and no split op", gb[0]*1e6, gg[0]*1e6)
			}
		})
	}
	t.Run("Async", func(t *testing.T) {
		sync := func(p *plan.PoolPlan) { p.HostActions.Async = false }
		for name, c := range map[string]struct {
			m      *Model
			strict bool
		}{"host-bound": {mm, false}, "full graph": {gpt, true}} {
			base, err := priceWith(t, c.m, func(*plan.PoolPlan) {}, small)
			if err != nil {
				t.Fatal(err)
			}
			got, err := priceWith(t, c.m, sync, small)
			if err != nil {
				t.Fatal(err)
			}
			if got[0] < base[0] || c.strict && got[0] <= base[0] {
				t.Errorf("%s: %.3f us asynchronous, %.3f us synchronous; the device waits for the scheduler", name, base[0]*1e6, got[0]*1e6)
			}
		}
		if _, err := priceWith(t, mm, func(p *plan.PoolPlan) { p.HostActions = plan.HostActions{} }, small); err == nil || !strings.Contains(err.Error(), "layer 5") {
			t.Errorf("zero HostActions: %v; Layer 5 refuses a plan that states none", err)
		}
	})
}

// GIVEN gpt-oss-120b TP2 on the layered core (full graph, every decode graphed)
// WHEN the plan's Forward entries are changed
// THEN dropping the experts entries lowers every step (Forward);
// a forward naming no run-time rows (ForwardRows empty) is refused by the role that chooses
// among them, naming Layer 5; moving the final norm to the rotary role changes the price, and an
// unknown role is refused by Layer 5 (Role); marking the KV write Eager adds the attention split
// ops' host work and takes the launch out of the graph, so the step never costs less and a
// host-bound decode costs more (Eager); launching the experts as dependents of the kernel before
// them, in steps of up to 64 tokens, lowers those steps and leaves a longer one alone (Linked); and rows built for another architecture are not priced
// with sm_90's dispatch rules (KernelImpl.Arch).
func TestEachForwardEntryFieldMovesTheLayeredPrice(t *testing.T) {
	t.Setenv("BLIS_CATALOG", layeredtest.UniformCatalog(t))
	t.Setenv("BLIS_REGISTRY", layeredtest.Round3Registry(t)) // a θ without the optional host terms
	m := openDSV4(t, strings.ReplaceAll(layeredScenarioDoc, "TP", "2"))
	steps := [][]ReqShape{uniformDecodes(1, 1000), uniformDecodes(64, 2000), prefills(2, 1024)}
	base := mustPrice(t, m, nil, steps...)

	t.Run("Forward", func(t *testing.T) {
		got := mustPrice(t, m, func(p *plan.PoolPlan) {
			kept := p.Forward[:0]
			for _, l := range p.Forward {
				if l.Role != plan.RoleExperts {
					kept = append(kept, l)
				}
			}
			p.Forward = kept
		}, steps...)
		for i := range base {
			if got[i] >= base[i] {
				t.Errorf("step %d: %.3f us without the experts, %.3f us with them", i, got[i]*1e6, base[i]*1e6)
			}
		}
	})
	t.Run("ForwardRows", func(t *testing.T) {
		if len(m.Lowered().Plan.ForwardRows) == 0 {
			t.Fatal("the plan states no run-time rows")
		}
		_, err := priceWith(t, m, func(p *plan.PoolPlan) { p.ForwardRows = nil }, steps...)
		if err == nil || !strings.Contains(err.Error(), "names no row") {
			t.Errorf("%v; a role choosing among the forward's rows must refuse a plan that states none", err)
		}
	})
	t.Run("Role", func(t *testing.T) {
		got := mustPrice(t, m, func(p *plan.PoolPlan) {
			if eachEntry(p, plan.RoleFinalNorm, func(l *plan.LoweredLayer) { l.Role = plan.RoleRotary; l.Shape.Heads, l.Shape.HeadDim = 64, 64 }) == 0 {
				t.Fatal("no final norm")
			}
		}, steps...)
		if got[2] == base[2] {
			t.Errorf("a final norm lowered as rotary priced the prefill %.3f us unchanged", got[2]*1e6)
		}
		_, err := priceWith(t, m, func(p *plan.PoolPlan) { p.Forward[0].Role = "no-such-role" }, steps[0])
		if err == nil || !strings.Contains(err.Error(), "layer 5") {
			t.Errorf("%v; an unknown role is refused by Layer 5", err)
		}
	})
	t.Run("Eager", func(t *testing.T) {
		got := mustPrice(t, m, func(p *plan.PoolPlan) {
			if eachEntry(p, plan.RoleKVWrite, func(l *plan.LoweredLayer) { l.Eager = true }) == 0 {
				t.Fatal("no KV write")
			}
		}, steps...)
		for i := range base {
			if got[i] < base[i] {
				t.Errorf("step %d: %.3f us eager, %.3f us graphed; leaving a graph never saves time", i, got[i]*1e6, base[i]*1e6)
			}
		}
		if got[0] <= base[0] {
			t.Errorf("single decode: %.3f us with the KV write eager, %.3f us graphed", got[0]*1e6, base[0]*1e6)
		}
	})
	t.Run("Linked", func(t *testing.T) {
		got := mustPrice(t, m, func(p *plan.PoolPlan) {
			if eachEntry(p, plan.RoleExperts, func(l *plan.LoweredLayer) { l.Linked = 64 }) == 0 {
				t.Fatal("no experts")
			}
		}, steps...)
		for i := range base[:2] {
			if got[i] >= base[i] {
				t.Errorf("step %d: %.3f us with the experts launched as dependents, %.3f us without", i, got[i]*1e6, base[i]*1e6)
			}
		}
		if got[2] != base[2] {
			t.Errorf("a prefill of 2,048 tokens: %.3f us, %.3f us without; only steps of up to 64 tokens launch dependents", got[2]*1e6, base[2]*1e6)
		}
	})
	t.Run("KernelImpl.Arch", func(t *testing.T) {
		_, err := priceWith(t, m, func(p *plan.PoolPlan) {
			eachEntry(p, "", func(l *plan.LoweredLayer) { l.KernelImpl.Arch = "sm_80" })
			for i := range p.ForwardRows {
				p.ForwardRows[i].Arch = "sm_80"
			}
		}, steps...)
		if err == nil || !strings.Contains(err.Error(), "sm_80") {
			t.Errorf("%v; sm_90's Layer 4 rules must not price sm_80 rows", err)
		}
	})
}

// GIVEN DeepSeek-V4-Pro TP8 on the layered core, whose layers overlap side streams with the
// default stream (event joins)
// WHEN a layer's stream structure is changed
// THEN clearing every Join merges each layer's regions, which never raises a step (a sum of
// per-region maxima is at least the maximum of the sums) and lowers a decode; putting every entry
// on the default stream (Stream 0) never lowers a step and raises a decode; and a StreamMaxTokens
// below a step's padded tokens prices the entry exactly as on the default stream, while one at
// or above them leaves it on its stream.
func TestTheLayerStreamStructureMovesTheLayeredPrice(t *testing.T) {
	m := openDSV4(t, dsv4ScenarioDoc)
	steps := [][]ReqShape{uniformDecodes(4, 2000), uniformDecodes(64, 2000)}
	base := mustPrice(t, m, nil, steps...)
	noJoin := mustPrice(t, m, func(p *plan.PoolPlan) { eachEntry(p, "", func(l *plan.LoweredLayer) { l.Join = false }) }, steps...)
	serial := mustPrice(t, m, func(p *plan.PoolPlan) { eachEntry(p, "", func(l *plan.LoweredLayer) { l.Stream = 0 }) }, steps...)
	for i := range base {
		if noJoin[i] > base[i]*(1+1e-12) {
			t.Errorf("step %d: %.3f us with the regions merged, above %.3f us", i, noJoin[i]*1e6, base[i]*1e6)
		}
		if serial[i] < base[i]*(1-1e-12) {
			t.Errorf("step %d: %.3f us all on the default stream, below %.3f us", i, serial[i]*1e6, base[i]*1e6)
		}
	}
	if noJoin[0] >= base[0] {
		t.Errorf("Join: a decode priced %.3f us merged and %.3f us joined; the joins must bind", noJoin[0]*1e6, base[0]*1e6)
	}
	if serial[0] <= base[0] {
		t.Errorf("Stream: a decode priced %.3f us serial and %.3f us on its streams", serial[0]*1e6, base[0]*1e6)
	}
	// StreamMaxTokens: 1 sends every streamed entry to the default stream at 4 padded tokens and
	// more; a bound at the largest capture size keeps them on their streams.
	capped := mustPrice(t, m, func(p *plan.PoolPlan) {
		eachEntry(p, "", func(l *plan.LoweredLayer) {
			if l.Stream > 0 {
				l.StreamMaxTokens = 1
			}
		})
	}, steps...)
	wide := mustPrice(t, m, func(p *plan.PoolPlan) {
		eachEntry(p, "", func(l *plan.LoweredLayer) {
			if l.Stream > 0 {
				l.StreamMaxTokens = 1 << 20
			}
		})
	}, steps...)
	for i := range base {
		if capped[i] != serial[i] {
			t.Errorf("StreamMaxTokens 1, step %d: %.6f us, on the default stream %.6f us", i, capped[i]*1e6, serial[i]*1e6)
		}
		if wide[i] > base[i]*(1+1e-12) || wide[i] >= serial[i] {
			t.Errorf("StreamMaxTokens unbounded, step %d: %.3f us; at most %.3f us (its bounds) and below %.3f us (serial)", i, wide[i]*1e6, base[i]*1e6, serial[i]*1e6)
		}
	}
}

// GIVEN DeepSeek-V4-Pro TP8 with compilation off (cudagraph_mode NONE: every step eager, its
// layers' Python host work priced from LoweredLayer.EagerHost)
// WHEN the eager host terms are changed
// THEN dropping them lowers every host-bound step (EagerHost); doubling their counts raises them
// (HostTerm.Count); a term held to steps with prefill rows is not paid by a decode step, and one
// held to decode rows not by a prefill step, so holding every term so prices those steps as with
// no terms (Prefill, Decode); a MinTokens above the step's padded tokens, or a MaxTokens below
// them, removes the term exactly (MinTokens, MaxTokens); and a smaller chunk pays the per-chunk
// term more often, raising a many-request prefill (PerChunk).
func TestEachEagerHostTermFieldMovesTheLayeredPrice(t *testing.T) {
	doc := strings.Replace(dsv4ScenarioDoc, "cudagraph_mode: FULL_DECODE_ONLY", "cudagraph_mode: NONE", 1)
	if doc == dsv4ScenarioDoc {
		t.Fatal("the NONE variant did not apply")
	}
	m := openDSV4(t, doc)
	dec, pre := uniformDecodes(4, 2000), prefills(8, 8)
	base := mustPrice(t, m, nil, dec, pre)
	none := mustPrice(t, m, func(p *plan.PoolPlan) {
		if eachEntry(p, plan.RoleEagerHost, func(l *plan.LoweredLayer) { l.EagerHost = nil }) == 0 {
			t.Fatal("no eager_host entry")
		}
	}, dec, pre)
	terms := func(f func(h *plan.HostTerm)) func(p *plan.PoolPlan) {
		return func(p *plan.PoolPlan) {
			eachEntry(p, plan.RoleEagerHost, func(l *plan.LoweredLayer) {
				for i := range l.EagerHostTerms() {
					f(&l.EagerHostTerms()[i])
				}
			})
		}
	}
	for i := range base {
		if none[i] >= base[i] {
			t.Fatalf("EagerHost: step %d %.3f us without the terms, %.3f us with them; the eager steps must be host-bound", i, none[i]*1e6, base[i]*1e6)
		}
	}
	twice := mustPrice(t, m, terms(func(h *plan.HostTerm) { h.Count = h.Count.Scale(2) }), dec, pre)
	for i := range base {
		if twice[i] <= base[i] {
			t.Errorf("Count: step %d %.3f us doubled, %.3f us", i, twice[i]*1e6, base[i]*1e6)
		}
	}
	for name, c := range map[string]struct {
		mut  func(h *plan.HostTerm)
		step int // the step the change empties (0 decode, 1 prefill)
	}{
		"Prefill":   {func(h *plan.HostTerm) { h.Prefill, h.Decode = true, false }, 0},
		"Decode":    {func(h *plan.HostTerm) { h.Prefill, h.Decode = false, true }, 1},
		"MinTokens": {func(h *plan.HostTerm) { h.MinTokens, h.MaxTokens = 1<<20, 0 }, -1},
		"MaxTokens": {func(h *plan.HostTerm) { h.MinTokens, h.MaxTokens = 0, 1 }, -1},
	} {
		got := mustPrice(t, m, terms(c.mut), dec, pre)
		for i := range got {
			if c.step >= 0 && i != c.step {
				continue
			}
			if got[i] != none[i] {
				t.Errorf("%s: step %d %.6f us, with no terms %.6f us", name, i, got[i]*1e6, none[i]*1e6)
			}
		}
	}
	// PerChunk: the plan's per-chunk term is paid once per 4 prefill requests; per request, it is
	// paid twice as often over 8 requests.
	var chunked bool
	low := m.Lowered()
	for _, l := range low.Plan.Forward {
		for _, h := range l.EagerHostTerms() {
			chunked = chunked || h.PerChunk > 1
		}
	}
	if !chunked {
		t.Fatal("no per-chunk term")
	}
	fine := mustPrice(t, m, terms(func(h *plan.HostTerm) {
		if h.PerChunk > 1 {
			h.PerChunk = 1
		}
	}), dec, pre)
	if fine[0] != base[0] || fine[1] <= base[1] {
		t.Errorf("PerChunk 1: decode %.3f us (was %.3f), 8-request prefill %.3f us (was %.3f); want the decode unchanged and the prefill higher",
			fine[0]*1e6, base[0]*1e6, fine[1]*1e6, base[1]*1e6)
	}
}

// GIVEN the substrate's list of priced plan fields (SUB-11), whose kernelmodel lines the substrate
// cannot check (it reads no engine file, X7)
// WHEN this package reads the list
// THEN every proof the list names in package kernelmodel is a test function of this package, and
// the list names at least the layered core's proofs.
func TestEveryLayeredPlanFieldProofExists(t *testing.T) {
	list, err := os.ReadFile("../../../../substrate/contracts/engine/plan/testdata/priced_plan_fields.txt")
	if err != nil {
		t.Fatal(err)
	}
	files, err := filepath.Glob("*_test.go")
	if err != nil || len(files) == 0 {
		t.Fatalf("no test files (%v)", err)
	}
	var src strings.Builder
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		src.Write(b)
	}
	n := 0
	for _, l := range strings.Split(string(list), "\n") {
		_, proof, ok := strings.Cut(l, " # ")
		pkg, name, ok2 := strings.Cut(strings.TrimSpace(proof), ": ")
		if strings.HasPrefix(strings.TrimSpace(l), "#") || !ok || !ok2 || pkg != "kernelmodel" {
			continue
		}
		n++
		if !strings.Contains(src.String(), "func "+name+"(t *testing.T)") {
			t.Errorf("%s: the proof kernelmodel: %s does not exist", strings.TrimSpace(l), name)
		}
	}
	if n < 20 {
		t.Errorf("the list names %d kernelmodel proofs; the layered core's plan fields are not reaching it", n)
	}
}
