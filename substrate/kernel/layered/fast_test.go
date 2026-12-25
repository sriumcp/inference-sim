// Original to blis. EXPERIMENTAL: the layered core is fast by construction (DESIGN_R4 §2.9). Each
// test states its GIVEN/WHEN/THEN contract; inputs come from named seeded streams. The laws on the
// engine's lowered families (gpt-oss, MiniMax) are in internal/layeredfast, which may import the
// engine; these hold the core itself on the stand-in layers.

package layered

import (
	"errors"
	"go/ast"
	"go/token"
	"path"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/inference-sim/inference-sim/substrate/contracts/kernel"
	lt "github.com/inference-sim/inference-sim/substrate/kernel/layered/layeredtest"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/memo"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/op/forward"
)

// lowerers are every type of the layered packages that declares DecodeBounds (an op.Lowerer or
// a stand-in for one), each with a value of it to ask. A new type with the method fails
// TestEveryLowererPricesDecodersFromTotals until it is listed here and answers ok.
var lowerers = map[string]func() ([]kernel.DecodeBound, bool){
	"op/forward.Lowerer": func() ([]kernel.DecodeBound, bool) { return (&forward.Lowerer{}).DecodeBounds() },
	"layeredtest.Ops":    func() ([]kernel.DecodeBound, bool) { return lt.NewOps(lt.Model(4, 1), lt.All).DecodeBounds() },
	// The core itself re-states its operators' answer (Core.DecodeBounds).
	".Core": func() ([]kernel.DecodeBound, bool) { return nil, true },
}

// GIVEN every type in substrate/kernel/layered that declares DecodeBounds (found by reading the
// source, so a new operator set cannot slip in) WHEN each is asked THEN it declares that it prices
// decoders from their totals (ok): a Lowerer that cannot is a design violation (DESIGN_R4 §2.9),
// not a fallback.
func TestEveryLowererPricesDecodersFromTotals(t *testing.T) {
	root := repoRoot(t)
	found := map[string]bool{}
	goFiles(t, root, "substrate/kernel/layered", func(rel string, file *ast.File, _ *token.FileSet) {
		if strings.HasSuffix(rel, "_test.go") {
			return
		}
		for _, d := range file.Decls {
			fn, ok := d.(*ast.FuncDecl)
			if !ok || fn.Recv == nil || fn.Name.Name != "DecodeBounds" {
				continue
			}
			typ := fn.Recv.List[0].Type
			if s, ok := typ.(*ast.StarExpr); ok {
				typ = s.X
			}
			id, _ := typ.(*ast.Ident)
			if id == nil {
				t.Errorf("%s: DecodeBounds on a receiver this test cannot name", rel)
				continue
			}
			dir := strings.TrimPrefix(path.Dir(rel), "substrate/kernel/layered")
			found[strings.TrimPrefix(dir, "/")+"."+id.Name] = true
		}
	})
	var names []string
	for n := range found {
		names = append(names, n)
	}
	sort.Strings(names)
	if len(names) < 2 {
		t.Fatalf("found only %v: the scan is broken", names)
	}
	for _, n := range names {
		ask, ok := lowerers[n]
		if !ok {
			t.Errorf("%s declares DecodeBounds but is not listed in lowerers: list it and hold it to ok", n)
			continue
		}
		if _, ok := ask(); !ok {
			t.Errorf("%s.DecodeBounds declares it cannot price decoders from totals (DESIGN_R4 §2.9)", n)
		}
	}
	for n := range lowerers {
		if !found[n] {
			t.Errorf("lowerers lists %s, which declares no DecodeBounds any more", n)
		}
	}
}

// totalsRefused is operators that declare they cannot price decoders from totals.
type totalsRefused struct{ *lt.Ops }

func (totalsRefused) DecodeBounds() ([]kernel.DecodeBound, bool) { return nil, false }

// GIVEN operators that declare they cannot price decoders from totals WHEN the core is built THEN
// it is refused naming Layer 5: there is no per-request path to fall back to (DESIGN_R4 §2.9).
func TestOperatorsThatCannotPriceTotalsAreRefused(t *testing.T) {
	in := inputsFor(t, lt.Model(4, 1))
	in.Layers.Ops = totalsRefused{lt.NewOps(in.Plan, lt.All)}
	_, err := New(in)
	var m *MissingLayerError
	if !errors.As(err, &m) || m.Layer != 5 {
		t.Fatalf("operators that cannot price totals: %v, want a Layer 5 refusal", err)
	}
}

// growing is steps of n steady decoders, every decoder one token further each step, from ctx.
func growing(c *Core, n, ctx, steps int) []kernel.Batch {
	out := make([]kernel.Batch, steps)
	for s := range out {
		out[s] = kernel.Batch{Decodes: decodes(c, n, ctx+s)}
	}
	return out
}

// GIVEN a run of steady decode steps whose decoders' contexts grow every step WHEN the core prices
// them THEN the step's token-count terms are built once and found every later step (the counts,
// their key, carry no context), and no step allocates (DESIGN_R4 §2.9: steps are memoized and
// allocation-free).
func TestSteadyStepsAreMemoizedAndAllocationFree(t *testing.T) {
	if !memo.On {
		t.Skip("memos off recompute every step")
	}
	c := coreFor(t, lt.Model(16, 2))
	bs := growing(c, 256, 4000, 500)
	var e kernel.StepEstimate
	for _, b := range bs {
		c.StepEstimateInto(b, &e)
	}
	if n := c.Work().TokenBuilds; n != 1 {
		t.Errorf("%d token-count builds over 500 steps of one batch shape, want 1", n)
	}
	i := 0
	if n := testing.AllocsPerRun(400, func() { c.StepEstimateInto(bs[i%len(bs)], &e); i++ }); n != 0 {
		t.Errorf("%v allocations per steady step with growing contexts", n)
	}
}

// flatBound is the most a steady step's pricing time may grow, as a ratio, when its decoders grow
// 100-fold and their contexts 100-fold: the cost is O(#operators + #bounds), so the ratio is 1
// up to timing noise.
const flatBound = 1.5

// flatTimes prices each step list in turn, interleaved over rounds so that a slow spell of the
// machine hits both alike, and returns each list's least time per step in ns and its allocations
// per step. The least of many short rounds is the timing least disturbed by other work.
func flatTimes(price func(kernel.Batch), lists ...[]kernel.Batch) (ns []float64, allocs []float64) {
	const rounds, steps = 25, 2000
	ns = make([]float64, len(lists))
	allocs = make([]float64, len(lists))
	for r := 0; r < rounds; r++ {
		for k, bs := range lists {
			t0 := time.Now()
			for i := 0; i < steps; i++ {
				price(bs[i%len(bs)])
			}
			d := float64(time.Since(t0).Nanoseconds()) / steps
			if ns[k] == 0 || d < ns[k] {
				ns[k] = d
			}
		}
	}
	for k, bs := range lists {
		i := 0
		allocs[k] = testing.AllocsPerRun(200, func() { price(bs[i%len(bs)]); i++ })
	}
	return ns, allocs
}

// GIVEN a 64-layer model (attention, a GEMM and MoE with its all-to-all per layer) WHEN steady
// decode steps of 8 decoders at 1k context and of 800 decoders at 100k context are priced, with
// fixed and with growing contexts THEN the time per step grows by at most flatBound and neither
// allocates: pricing reads the decoders' totals only, never a row per decoder or a loop per
// token (DESIGN_R4 §2.9).
func TestSteadyStepCostIsFlatInDecodersAndContext(t *testing.T) {
	if testing.Short() || !memo.On {
		t.Skip("times pricing; memos on only")
	}
	c := coreFor(t, lt.Model(64, 1))
	var e kernel.StepEstimate
	price := func(b kernel.Batch) { c.StepEstimateInto(b, &e) }
	for _, form := range []string{"fixed", "growing"} {
		steps := 1
		if form == "growing" {
			steps = 2000
		}
		small, large := growing(c, 8, 1000, steps), growing(c, 800, 100_000, steps)
		for _, b := range append(small[:1], large[:1]...) {
			price(b)
		}
		ns, allocs := flatTimes(price, small, large)
		ns0, ns1 := ns[0], ns[1]
		t.Logf("%s: %.0f ns/step at 8 x 1k, %.0f at 800 x 100k (ratio %.2f)", form, ns0, ns1, ns1/ns0)
		if ns1 > flatBound*ns0 {
			t.Errorf("%s: a steady step costs %.2fx at 100x the decoders and 100x the context (bound %.1fx)", form, ns1/ns0, flatBound)
		}
		if allocs[0] != 0 || allocs[1] != 0 {
			t.Errorf("%s: %v allocations per steady step", form, allocs)
		}
	}
}

// mixed is a step of n decoders at ctx beside one prompt chunk of scheduled tokens.
func mixed(c *Core, n, ctx, scheduled int) kernel.Batch {
	return kernel.Batch{Decodes: decodes(c, n, ctx), Reqs: []kernel.ReqShape{{Scheduled: scheduled, PromptLen: 9000}}}
}

// GIVEN mixed steps, every one of a new token count WHEN they are priced for 10 times the decoders
// THEN a step does the same work: what a mixed step costs is the plan's, not the batch's (DESIGN_R4
// §2.9). The chunk's own tokens change every step, so no step's price is remembered whole.
func TestMixedStepWorkIsFlatInDecoders(t *testing.T) {
	work := func(n int) Work {
		c := coreFor(t, lt.Model(16, 2))
		for s := range 100 {
			c.StepTime(mixed(c, n, 2000, 300+s))
		}
		return c.Work()
	}
	few, many := work(50), work(500)
	if few.TokenBuilds < 100 && memo.On {
		t.Fatalf("%d token-count builds over 100 mixed steps of new counts: the law is vacuous", few.TokenBuilds)
	}
	if few.TokenLowered != many.TokenLowered || few.TokenProblems != many.TokenProblems || few.ContextLowered != many.ContextLowered || few.ContextProblems != many.ContextProblems {
		t.Errorf("100 mixed steps: %+v at 50 decoders, %+v at 500", few, many)
	}
}

// GIVEN a step just priced WHEN it is asked again THEN it answers the same and does no work, and a
// step that differs in one figure, or that the caller writes over the first one's slices, is priced
// as a core that never saw the first prices it.
func TestAStepAskedAgainCostsNothingAndNeverAnswersForAnother(t *testing.T) {
	c := coreFor(t, lt.Model(6, 2))
	reqs := []kernel.ReqShape{{Scheduled: 512, PromptLen: 4000, Computed: 700}, {Scheduled: 90, PromptLen: 300}}
	base := func() kernel.Batch {
		return kernel.Batch{Reqs: append([]kernel.ReqShape(nil), reqs...), Decodes: decodes(c, 40, 3000), DecodeThreshold: 1}
	}
	first := c.StepTime(base())
	before := c.Work()
	again := c.StepTime(base())
	after := c.Work()
	if !reflect.DeepEqual(first, again) {
		t.Errorf("asked again: %+v, first %+v", again, first)
	}
	if before.Steps++; memo.On && after != before {
		t.Errorf("asking a step again did work: %+v, want %+v", after, before)
	}
	for name, change := range map[string]func(*kernel.Batch){
		"scheduled":       func(b *kernel.Batch) { b.Reqs[0].Scheduled++ },
		"computed":        func(b *kernel.Batch) { b.Reqs[0].Computed += 4000 },
		"prompt":          func(b *kernel.Batch) { b.Reqs[1].PromptLen, b.Reqs[1].Scheduled = 90, 90 },
		"one fewer chunk": func(b *kernel.Batch) { b.Reqs = b.Reqs[:1] },
		"decoder context": func(b *kernel.Batch) { b.Decodes = decodes(c, 40, 9000) },
		"decoders":        func(b *kernel.Batch) { b.Decodes = decodes(c, 41, 3000) },
		"threshold":       func(b *kernel.Batch) { b.DecodeThreshold = 100 },
		"SMs":             func(b *kernel.Batch) { b.SMBudget = 66 },
		"no decoders":     func(b *kernel.Batch) { b.Decodes = kernel.DecodeTotals{} },
	} {
		b := base()
		c.StepTime(b) // the step remembered shares b's slices, which change now writes over
		change(&b)
		want := coreFor(t, lt.Model(6, 2)).StepTime(b)
		if got := c.StepTime(b); !reflect.DeepEqual(got, want) {
			t.Errorf("%s changed after the step was priced: %+v, a new core %+v", name, got, want)
		}
	}
	// Two sets of decoders with one count, total and longest context, told apart by their capped sums.
	set := func(xs ...int) (b kernel.Batch) {
		for range 300 {
			for _, x := range xs {
				b.Decodes.Add(x, c.bounds)
			}
		}
		return b
	}
	even, uneven := set(5000, 5000, 10_000), set(1000, 9000, 10_000)
	if reflect.DeepEqual(c.StepTime(even), c.StepTime(uneven)) {
		t.Error("the capped sums move no price; the case is vacuous")
	}
	c.StepTime(even)
	if got, want := c.StepTime(uneven), coreFor(t, lt.Model(6, 2)).StepTime(uneven); !reflect.DeepEqual(got, want) {
		t.Errorf("uneven decoders after even ones: %+v, a new core %+v", got, want)
	}
}
