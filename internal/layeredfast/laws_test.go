package layeredfast

import (
	"go/ast"
	"go/parser"
	"go/token"
	"math/rand/v2"
	"path/filepath"
	"reflect"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/inference-sim/inference-sim/substrate/contracts/kernel"
)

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

// GIVEN each lowered family's deployment on the layered core WHEN the kernel is asked THEN it
// prices decoders from their totals (DecodeBounds ok): no family steps by per-request rows.
func TestEveryLoweredFamilyPricesDecodersFromTotals(t *testing.T) {
	for _, f := range lowerable(t) {
		if _, ok := open(t, f).DecodeBounds(); !ok {
			t.Errorf("%s: DecodeBounds declares the layered kernel cannot price decoders from totals", f.name)
		}
	}
}

// GIVEN random batches of one-token decoders (and a prefill or none) on each lowered family WHEN
// the decoders are stated as totals, listed one by one, or split between the two THEN the step
// prices the same to the bit; and moving one decoder's context moves the price.
func TestTotalsPriceAsListedOnEveryLoweredFamily(t *testing.T) {
	for _, f := range lowerable(t) {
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
			want := k.StepTime(kernel.Batch{DecodeThreshold: 1, Reqs: prefill, Decodes: totals(ctx)})
			split := r.IntN(len(ctx) + 1)
			for name, b := range map[string]kernel.Batch{
				"listed": {DecodeThreshold: 1, Reqs: append(append([]kernel.ReqShape(nil), prefill...), listed(ctx)...)},
				"split":  {DecodeThreshold: 1, Reqs: append(listed(ctx[:split]), prefill...), Decodes: totals(ctx[split:])},
			} {
				if got := k.StepTime(b); !reflect.DeepEqual(got, want) {
					t.Fatalf("%s trial %d, %s:\n got %+v\nwant %+v", f.name, trial, name, got, want)
				}
			}
			far := append([]int(nil), ctx...)
			far[r.IntN(len(far))] += 30_000
			if k.StepTime(kernel.Batch{DecodeThreshold: 1, Reqs: prefill, Decodes: totals(far)}).NoOverlap != want.NoOverlap {
				moved++
			}
		}
		if moved == 0 {
			t.Errorf("%s: no decoder's context moved the price in 60 trials: the equivalence is vacuous", f.name)
		}
	}
}

// GIVEN each lowerable family WHEN steady decode steps are priced at batch sizes 1 to 1024 and
// contexts 2 to 130k, fixed and growing a token a step THEN the work a step does (context problems
// lowered and priced, buckets summed, terms added) is the same at every batch and builds no
// token-count terms: O(#operators + #buckets) per step, counted, not timed (DESIGN_R4 §2.9).
func TestSteadyStepWorkIsFlatOnEveryLoweredFamily(t *testing.T) {
	for _, f := range lowerable(t) {
		CheckSteadyWorkIsFlat(t, f.name, open(t, f))
	}
}

// GIVEN each lowerable family WHEN a steady step is priced THEN it allocates nothing, contexts
// fixed or growing.
func TestSteadyStepAllocatesNothingOnEveryLoweredFamily(t *testing.T) {
	for _, f := range lowerable(t) {
		CheckSteadyStepAllocatesNothing(t, f.name, open(t, f))
	}
}

// GIVEN each lowerable family WHEN 8 x 1k and 800 x 100k steady steps are timed beside a
// reference workload, interleaved THEN the large batch costs no more than backstopBound times the
// small one relative to the reference. A backstop for what the work counters cannot see.
func TestSteadyStepWallClockBackstopOnEveryLoweredFamily(t *testing.T) {
	if testing.Short() {
		t.Skip("times pricing")
	}
	for _, f := range lowerable(t) {
		CheckSteadyWallClockBackstop(t, f.name, open(t, f))
	}
}

// vllmMix is vLLM's steps: chunks up to the fixtures' max_num_batched_tokens beside running decoders.
var vllmMix = Mix{Chunk: 8192, Decoders: true}

// GIVEN each lowerable family WHEN random mixed steps are priced THEN each price is a function of the
// step alone: the order, the steps between, asking twice and writing over the last step's slices
// change no bit of it.
func TestMixedPriceIsAFunctionOfTheStepOnEveryLoweredFamily(t *testing.T) {
	for _, f := range lowerable(t) {
		CheckMixedPriceIsAFunctionOfTheStep(t, f.name, open(t, f), open(t, f), vllmMix)
	}
}

// GIVEN each lowerable family WHEN mixed steps of new token counts are priced THEN the classes
// lowered, the allocations and the memory left behind are bounded, and asking again costs nothing.
func TestMixedStepCostOnEveryLoweredFamily(t *testing.T) {
	for _, f := range lowerable(t) {
		CheckMixedStepCost(t, f.name, open(t, f), vllmMix)
	}
}

// GIVEN clones of one kernel, which share its tables WHEN they price the same mixed steps at once
// THEN each prices them as the kernel alone does (run under -race too).
func TestClonesPriceMixedStepsConcurrently(t *testing.T) {
	for _, f := range lowerable(t)[:4] {
		k := open(t, f)
		bounds, _ := k.DecodeBounds()
		bs := mixedSteps(bounds, 5, 150, vllmMix)
		got := make([][]time.Duration, 4)
		var wg sync.WaitGroup
		for i := range got {
			c := k.Clone()
			wg.Go(func() {
				for j := range bs {
					got[i] = append(got[i], c.StepTime(bs[(i*37+j)%len(bs)]).Overlap)
				}
			})
		}
		wg.Wait()
		for i := range got {
			for j := range bs {
				if want := k.StepTime(bs[(i*37+j)%len(bs)]).Overlap; got[i][j] != want {
					t.Fatalf("%s clone %d step %d: %v, alone %v", f.name, i, j, got[i][j], want)
				}
			}
		}
	}
}
