package layeredfast

import (
	"go/ast"
	"go/parser"
	"go/token"
	"math/rand/v2"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"testing"
	"time"

	"github.com/inference-sim/inference-sim/engines/vllm/core/kernelmodel"
	"github.com/inference-sim/inference-sim/substrate/contracts/kernel"
	latencykernel "github.com/inference-sim/inference-sim/substrate/kernel"
)

// open is the layered kernel of f's deployment.
func open(t *testing.T, f family) *latencykernel.Layered {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "s.yaml"), []byte(f.doc), 0o644); err != nil {
		t.Fatal(err)
	}
	r := kernelmodel.DefaultRepos()
	r.Scenarios = dir
	m, err := kernelmodel.Open("s.yaml", r)
	if err != nil {
		t.Fatalf("%s: %v", f.name, err)
	}
	k, ok := m.Kernel().(*latencykernel.Layered)
	if !ok {
		t.Fatalf("%s: the kernel is %T, not the layered core", f.name, m.Kernel())
	}
	return k
}

// loweredArchs are the architectures lowerForward's switch lowers onto the layered core, read
// from its source so a newly lowered family fails TestEveryLoweredFamilyIsHeld until it is held.
func loweredArchs(t *testing.T) []string {
	t.Helper()
	src := filepath.Join("..", "..", "engines", "vllm", "core", "lowering", "forward.go")
	f, err := parser.ParseFile(token.NewFileSet(), src, nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	var archs []string
	ast.Inspect(f, func(n ast.Node) bool {
		fn, ok := n.(*ast.FuncDecl)
		if ok && fn.Name.Name != "lowerForward" {
			return false
		}
		if cc, ok := n.(*ast.CaseClause); ok {
			for _, e := range cc.List {
				if lit, ok := e.(*ast.BasicLit); ok && lit.Kind == token.STRING {
					s, _ := strconv.Unquote(lit.Value)
					archs = append(archs, s)
				}
			}
		}
		return true
	})
	if len(archs) == 0 {
		t.Fatalf("%s: no lowered architecture found; the scan is broken", src)
	}
	return archs
}

// GIVEN the architectures the engine lowers onto the layered core WHEN each is looked up in
// families THEN each is held by this package's laws: a newly lowered family is not fast by
// assumption.
func TestEveryLoweredFamilyIsHeld(t *testing.T) {
	held := map[string]bool{}
	for _, f := range families {
		held[f.arch] = true
	}
	for _, a := range loweredArchs(t) {
		if !held[a] {
			t.Errorf("%s is lowered onto the layered core but has no family here (DESIGN_R4 §2.9)", a)
		}
	}
}

// GIVEN each lowered family's deployment on the layered core WHEN the kernel is asked THEN it
// prices decoders from their totals (DecodeBounds ok): no family steps by per-request rows.
func TestEveryLoweredFamilyPricesDecodersFromTotals(t *testing.T) {
	for _, f := range families {
		if _, ok := open(t, f).DecodeBounds(); !ok {
			t.Errorf("%s: DecodeBounds declares the layered kernel cannot price decoders from totals", f.name)
		}
	}
}

// GIVEN random batches of one-token decoders (and a prefill or none) on each lowered family WHEN
// the decoders are stated as totals, listed one by one, or split between the two THEN the step
// prices the same to the bit; and moving one decoder's context moves the price.
func TestTotalsPriceAsListedOnEveryLoweredFamily(t *testing.T) {
	for _, f := range families {
		k := open(t, f)
		bounds, _ := k.DecodeBounds()
		r := rand.New(rand.NewPCG(2_9, uint64(len(f.name))))
		moved := 0
		for trial := 0; trial < 60; trial++ {
			ctx := make([]int, 1+r.IntN(200))
			for i := range ctx {
				ctx[i] = 2 + r.IntN(100_000)
			}
			listed := func(cs []int) []kernel.ReqShape {
				out := make([]kernel.ReqShape, len(cs))
				for i, x := range cs {
					out[i] = kernel.ReqShape{Scheduled: 1, Computed: x - 1, PromptLen: 1 + r.IntN(x-1)}
				}
				return out
			}
			totals := func(cs []int) kernel.DecodeTotals {
				var d kernel.DecodeTotals
				for _, x := range cs {
					d.Add(x, bounds)
				}
				return d
			}
			var prefill []kernel.ReqShape
			if r.IntN(2) == 0 {
				prefill = []kernel.ReqShape{{Scheduled: 1 + r.IntN(2000), PromptLen: 4000, Computed: r.IntN(1000)}}
			}
			want := k.StepTime(kernel.Batch{Reqs: prefill, Decodes: totals(ctx)})
			split := r.IntN(len(ctx) + 1)
			for name, b := range map[string]kernel.Batch{
				"listed": {Reqs: append(append([]kernel.ReqShape(nil), prefill...), listed(ctx)...)},
				"split":  {Reqs: append(listed(ctx[:split]), prefill...), Decodes: totals(ctx[split:])},
			} {
				if got := k.StepTime(b); !reflect.DeepEqual(got, want) {
					t.Fatalf("%s trial %d, %s:\n got %+v\nwant %+v", f.name, trial, name, got, want)
				}
			}
			far := append([]int(nil), ctx...)
			far[r.IntN(len(far))] += 30_000
			if k.StepTime(kernel.Batch{Reqs: prefill, Decodes: totals(far)}).NoOverlap != want.NoOverlap {
				moved++
			}
		}
		if moved == 0 {
			t.Errorf("%s: no decoder's context moved the price in 60 trials: the equivalence is vacuous", f.name)
		}
	}
}

// flatBound is the most a steady step's pricing time may grow, as a ratio, at 100x the decoders
// and 100x their context (DESIGN_R4 §2.9: O(#operators + #bounds) per step).
const flatBound = 1.5

// flatTimes is each step list's least time per step over interleaved rounds (ns) and its
// allocations per step.
func flatTimes(price func(kernel.Batch), lists ...[]kernel.Batch) (ns, allocs []float64) {
	const rounds, steps = 25, 2000
	ns, allocs = make([]float64, len(lists)), make([]float64, len(lists))
	for range rounds {
		for k, bs := range lists {
			t0 := time.Now()
			for i := range steps {
				price(bs[i%len(bs)])
			}
			if d := float64(time.Since(t0).Nanoseconds()) / steps; ns[k] == 0 || d < ns[k] {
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

// GIVEN each lowered family WHEN steady decode steps of 8 decoders at 1k context and of 800 at
// 100k are priced, contexts fixed and growing a token a step THEN the time per step grows by at
// most flatBound and a step allocates nothing, a step whose context key is new each step (a
// memo miss priced into its slot) included: the step reads totals only.
func TestSteadyStepCostIsFlatOnEveryLoweredFamily(t *testing.T) {
	if testing.Short() {
		t.Skip("times pricing")
	}
	for _, f := range families {
		k := open(t, f)
		bounds, _ := k.DecodeBounds()
		per := map[kernel.Resource]time.Duration{}
		price := func(b kernel.Batch) { k.StepTimeInto(b, per) }
		steps := func(n, ctx, count int) []kernel.Batch {
			out := make([]kernel.Batch, count)
			for s := range out {
				var d kernel.DecodeTotals
				for i := range n {
					d.Add(ctx+i+s, bounds)
				}
				out[s] = kernel.Batch{Decodes: d}
			}
			return out
		}
		for _, form := range []struct {
			name  string
			count int
		}{{"fixed", 1}, {"growing", 2000}} {
			small, large := steps(8, 1000, form.count), steps(800, 100_000, form.count)
			price(small[0])
			price(large[0])
			ns, allocs := flatTimes(price, small, large)
			t.Logf("%s %s: %.0f ns/step at 8 x 1k, %.0f at 800 x 100k (ratio %.2f); allocs %v", f.name, form.name, ns[0], ns[1], ns[1]/ns[0], allocs)
			if ns[1] > flatBound*ns[0] {
				t.Errorf("%s %s: a steady step costs %.2fx at 100x the decoders and context (bound %.1fx)", f.name, form.name, ns[1]/ns[0], flatBound)
			}
			if allocs[0] != 0 || allocs[1] != 0 {
				t.Errorf("%s %s: a steady step allocates (%v per step at 8 x 1k and 800 x 100k)", f.name, form.name, allocs)
			}
		}
	}
}
