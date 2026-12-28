package layeredfast

import (
	"maps"
	"math"
	"math/rand/v2"
	"reflect"
	"runtime"
	"slices"
	"testing"
	"time"

	"github.com/inference-sim/inference-sim/substrate/contracts/kernel"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered"
)

// T is the part of *testing.T the laws use, so an engine's own test package (cmd's SGLang
// families) holds the same laws without this package importing the engine.
type T interface {
	Helper()
	Logf(format string, args ...any)
	Errorf(format string, args ...any)
}

// Priced is a layered kernel as the laws drive it (*kernel.Layered).
type Priced interface {
	StepTimeInto(b kernel.Batch, per map[kernel.Resource]time.Duration) kernel.StepEstimate
	DecodeBounds() ([]kernel.DecodeBound, bool)
	Work() layered.Work
}

// shape is a steady decode batch: n decoders at context ctx.
type shape struct{ n, ctx int }

// shapes span 1 to 1024 decoders and 2 to 130k context.
var shapes = []shape{{8, 1000}, {800, 100_000}, {1, 2}, {64, 32_000}, {1024, 130_000}, {300, 4_000}}

// steadySteps are count steps of n decoders from ctx, every decoder one token further each step.
func steadySteps(bounds []kernel.DecodeBound, n, ctx, count int) []kernel.Batch {
	out := make([]kernel.Batch, count)
	for s := range out {
		var d kernel.DecodeTotals
		for i := range n {
			d.Add(ctx+i+s, bounds)
		}
		out[s] = kernel.Batch{Decodes: d, DecodeThreshold: 1}
	}
	return out
}

// measured is the work the measure steps after warm steps cost, as the counters' growth, and how many
// of them are not the step before them again: a step asked again is answered without work.
func measured(k Priced, bs []kernel.Batch, warm, measure int) (work layered.Work, fresh int64) {
	per := map[kernel.Resource]time.Duration{}
	for i := range warm {
		k.StepTimeInto(bs[i%len(bs)], per)
	}
	before := k.Work()
	for i := warm; i < warm+measure; i++ {
		k.StepTimeInto(bs[i%len(bs)], per)
		if i == 0 || !reflect.DeepEqual(bs[i%len(bs)], bs[(i-1)%len(bs)]) {
			fresh++
		}
	}
	after := k.Work()
	var d layered.Work
	av, bv, dv := reflect.ValueOf(after), reflect.ValueOf(before), reflect.ValueOf(&d).Elem()
	for i := range dv.NumField() {
		dv.Field(i).SetInt(av.Field(i).Int() - bv.Field(i).Int())
	}
	return d, fresh
}

// jumpingSteps are count steps of n decoders whose contexts move by a new random amount every
// step, so no step repeats an earlier step's contexts: every context memo misses, the most work
// a steady step does.
func jumpingSteps(bounds []kernel.DecodeBound, n, ctx, count int) []kernel.Batch {
	r := rand.New(rand.NewPCG(2_9, uint64(n)<<20+uint64(ctx)))
	out := make([]kernel.Batch, count)
	for s := range out {
		var d kernel.DecodeTotals
		jump := r.IntN(max(ctx, 64))
		for i := range n {
			d.Add(ctx+i+jump, bounds)
		}
		out[s] = kernel.Batch{Decodes: d, DecodeThreshold: 1}
	}
	return out
}

// maxProblemsPerLowering is the most context problems one class's lowering returns today
// (Kimi's MLA, 4, the most); a lowering that returns a problem per decoder returns hundreds.
const maxProblemsPerLowering = 16

// CheckSteadyWorkIsFlat holds DESIGN_R4 §2.9 rules 4 and 5 by counting, not timing. A steady
// decode step's work is counted at batches of 1 to 1024 decoders and contexts of 2 to 130k, with
// every step's contexts new (the context memos keyed by what a class reads hit only by chance, so
// this is nearly the most work a step does), fixed, and growing a token a step. Then:
//
//   - a step visits no more (segment group, class) positions than a batch of 8 does, and none
//     where it is the step just asked: the plan's structure sets how many there are, and a batch
//     past the token count that an entry runs to (plan.StepWhen) only leaves some out;
//
//   - a visit lowers at most once and a lowering returns at most maxProblemsPerLowering problems
//     (a problem per decoder would return a thousand);
//
//     Which visits hit the keyed memo depends on its hash seed, which differs per process, so no
//     law here depends on the hit pattern, only on caps it cannot exceed;
//
//   - the terms added at a large batch (64 x 32k, 300 x 4k, 800 x 100k, 1024 x 130k) stay within
//     a factor of 4 of the least over all batches (a class's few problems, each a device and a
//     host term, the host term present only at larger batches);
//
//   - the buckets summed per problem priced never exceed the bounds the kernel declares;
//
//   - no steady step, in any form, builds token-count terms or does more than the visits allow.
func CheckSteadyWorkIsFlat(t T, name string, k Priced) {
	t.Helper()
	bounds, _ := k.DecodeBounds()
	const warm, measure = 8, 40
	var ref layered.Work
	var refFresh int64
	minTerms := int64(math.MaxInt64)
	large := map[int]layered.Work{}
	for i, sh := range shapes {
		worst, fresh := measured(k, jumpingSteps(bounds, sh.n, sh.ctx, warm+measure), warm, measure)
		if i == 0 {
			ref, refFresh = worst, fresh
			t.Logf("%s per %d steady steps at %dx%d, every step's contexts new: %+v", name, measure, sh.n, sh.ctx, worst)
		}
		if worst.ContextVisits == 0 || worst.ContextProblems == 0 || worst.ContextLowered == 0 {
			t.Errorf("%s %dx%d: no context problem lowered in the worst case; the law is vacuous", name, sh.n, sh.ctx)
			continue
		}
		if worst.ContextVisits*refFresh > ref.ContextVisits*fresh {
			t.Errorf("%s: %d steady steps visit %d context positions at %dx%d but %d visit %d at %dx%d", name, refFresh, ref.ContextVisits, shapes[0].n, shapes[0].ctx, fresh, worst.ContextVisits, sh.n, sh.ctx)
		}
		if worst.ContextProblems > maxProblemsPerLowering*worst.ContextLowered {
			t.Errorf("%s %dx%d: %d context problems from %d lowerings, more than %d each: the problems grow with the batch", name, sh.n, sh.ctx, worst.ContextProblems, worst.ContextLowered, maxProblemsPerLowering)
		}
		minTerms = min(minTerms, worst.TermsAdded)
		if sh.n >= 64 {
			large[i] = worst
		}
		if worst.BoundedSummed > int64(len(bounds))*worst.ProblemsPriced {
			t.Errorf("%s %dx%d: %d buckets summed over %d problems priced, more than the %d bounds the kernel declares", name, sh.n, sh.ctx, worst.BoundedSummed, worst.ProblemsPriced, len(bounds))
		}
		for _, form := range []struct {
			name  string
			steps []kernel.Batch
		}{{"worst", nil}, {"fixed", steadySteps(bounds, sh.n, sh.ctx, 1)}, {"growing", steadySteps(bounds, sh.n, sh.ctx, warm+measure)}} {
			w, n := worst, fresh
			if form.steps != nil {
				w, n = measured(k, form.steps, warm, measure)
			}
			switch {
			case w.TokenBuilds != 0:
				t.Errorf("%s %s %dx%d: %d token-count builds over %d steady steps", name, form.name, sh.n, sh.ctx, w.TokenBuilds, measure)
			case w.ContextVisits*refFresh > ref.ContextVisits*n, w.ContextLowered > w.ContextVisits-w.ContextReplays, w.ProblemsPriced > w.ContextProblems:
				t.Errorf("%s %s %dx%d: a step's work exceeds what its %d context visits allow: %+v", name, form.name, sh.n, sh.ctx, w.ContextVisits, w)
			}
		}
	}
	for i, w := range large {
		if w.TermsAdded > 4*minTerms {
			t.Errorf("%s: a step adds %d terms at %dx%d against %d at the least (bound 4x)", name, w.TermsAdded, shapes[i].n, shapes[i].ctx, minTerms)
		}
	}
}

// CheckSteadyStepAllocatesNothing holds rule 5: a steady step allocates nothing, at 8 x 1k and
// 800 x 100k, contexts fixed and growing (a keyed-memo miss priced into its slot included).
func CheckSteadyStepAllocatesNothing(t T, name string, k Priced) {
	t.Helper()
	bounds, _ := k.DecodeBounds()
	per := map[kernel.Resource]time.Duration{}
	for _, form := range []struct {
		name  string
		count int
	}{{"fixed", 1}, {"growing", 2000}} {
		for _, sh := range shapes[:2] {
			bs := steadySteps(bounds, sh.n, sh.ctx, form.count)
			for _, b := range bs { // two passes fill every memo and scratch the steps reach
				k.StepTimeInto(b, per)
			}
			for _, b := range bs {
				k.StepTimeInto(b, per)
			}
			i := 0
			if a := testing.AllocsPerRun(200, func() { k.StepTimeInto(bs[i%len(bs)], per); i++ }); a != 0 {
				t.Errorf("%s %s %dx%d: a steady step allocates %v times", name, form.name, sh.n, sh.ctx, a)
			}
		}
	}
}

// backstopBound is the most the large batch's time per step, relative to a reference workload,
// may exceed the small batch's, relative to the same reference. The work law is the exact check;
// this catches a cost the counters do not see (a loop in a motif's arithmetic) and is generous
// because the times are noisy.
const backstopBound = 4.0

// reference is a fixed amount of arithmetic, timed beside the steps so a slow spell of the
// machine scales it and the steps alike.
func reference() {
	x := 1.0
	for i := range 20_000 {
		x = x*1.0000001 + float64(i&7)
	}
	runtime.KeepAlive(x)
}

// CheckSteadyWallClockBackstop times 8 x 1k and 800 x 100k steady steps and the reference
// workload interleaved over rounds, takes each one's least time, and requires the large batch's
// ratio to the reference to stay within backstopBound of the small batch's.
func CheckSteadyWallClockBackstop(t T, name string, k Priced) {
	t.Helper()
	bounds, _ := k.DecodeBounds()
	per := map[kernel.Resource]time.Duration{}
	const rounds, steps = 15, 1000
	for _, form := range []struct {
		name  string
		count int
	}{{"fixed", 1}, {"growing", 2000}} {
		small, large := steadySteps(bounds, 8, 1000, form.count), steadySteps(bounds, 800, 100_000, form.count)
		timeIt := func(bs []kernel.Batch) float64 {
			t0 := time.Now()
			for i := range steps {
				k.StepTimeInto(bs[i%len(bs)], per)
			}
			return float64(time.Since(t0).Nanoseconds()) / steps
		}
		timeIt(small)
		timeIt(large)
		ref, ns := 0.0, [2]float64{}
		for range rounds {
			t0 := time.Now()
			for range steps {
				reference()
			}
			if d := float64(time.Since(t0).Nanoseconds()) / steps; ref == 0 || d < ref {
				ref = d
			}
			for j, bs := range [][]kernel.Batch{small, large} {
				if d := timeIt(bs); ns[j] == 0 || d < ns[j] {
					ns[j] = d
				}
			}
		}
		rs, rl := ns[0]/ref, ns[1]/ref
		t.Logf("%s %s: %.0f ns/step at 8 x 1k (%.1fx the reference), %.0f at 800 x 100k (%.1fx; large/small %.2f)", name, form.name, ns[0], rs, ns[1], rl, rl/rs)
		if rl > backstopBound*rs {
			t.Errorf("%s %s: a steady step costs %.2fx the reference at 800 x 100k against %.2fx at 8 x 1k (bound %.1fx)", name, form.name, rl, rs, backstopBound)
		}
	}
}

// Mix is what an engine's steps that process prompts hold: chunks of up to Chunk tokens, beside
// decoders where the engine schedules the two together (vLLM) and alone where it does not (SGLang).
type Mix struct {
	Chunk    int
	Decoders bool
}

// mixedSteps are count random steps of m: one to three prompt chunks, beside 1 to 700 decoders on
// contexts of 2 to 120k, stated as totals, so nearly every step's token counts are new.
func mixedSteps(bounds []kernel.DecodeBound, seed uint64, count int, m Mix) []kernel.Batch {
	r := rand.New(rand.NewPCG(2_9, seed))
	out := make([]kernel.Batch, count)
	for s := range out {
		b := kernel.Batch{DecodeThreshold: []int{1, 8}[r.IntN(2)]}
		reach := []int{500, 9000, 120_000}[r.IntN(3)]
		if m.Decoders {
			for range 1 + r.IntN([]int{8, 64, 700}[r.IntN(3)]) {
				b.Decodes.Add(2+r.IntN(reach), bounds)
			}
		}
		for range 1 + r.IntN(3) {
			done := r.IntN(20_000)
			b.Reqs = append(b.Reqs, kernel.ReqShape{Scheduled: 1 + r.IntN([]int{64, 700, m.Chunk}[r.IntN(3)]), Computed: done, PromptLen: done + 9000})
		}
		out[s] = b
	}
	return out
}

// taken is e with maps and stages of its own: StepTimeInto's are scratch.
func taken(e kernel.StepEstimate) kernel.StepEstimate {
	e.PerResource, e.PerClass, e.Stages = maps.Clone(e.PerResource), maps.Clone(e.PerClass), slices.Clone(e.Stages)
	return e
}

// CheckMixedPriceIsAFunctionOfTheStep holds a mixed step's price to the step alone. A kernel asks
// random mixed steps in order, each twice and each written into the slices the last one used, as an
// engine does; the reference, a kernel opened apart, meets them in the opposite order with steady
// steps between. Every estimate is equal to the bit, so nothing the core remembers (a price, a kernel
// chosen, the candidates a range keeps) shows in a prediction.
func CheckMixedPriceIsAFunctionOfTheStep(t T, name string, k, apart Priced, m Mix) {
	t.Helper()
	bounds, _ := k.DecodeBounds()
	bs := mixedSteps(bounds, uint64(len(name)), 200, m)
	between := steadySteps(bounds, 40, 3000, len(bs))
	want := make([]kernel.StepEstimate, len(bs))
	for i := len(bs) - 1; i >= 0; i-- {
		apart.StepTimeInto(between[i], nil)
		want[i] = taken(apart.StepTimeInto(bs[i], nil))
	}
	per := map[kernel.Resource]time.Duration{}
	var reqs []kernel.ReqShape
	var bounded []int64
	seen := map[time.Duration]bool{} // by work: a step the host bounds lasts as long as another whatever its launches do
	for i, b := range bs {
		reqs, bounded = append(reqs[:0], b.Reqs...), append(bounded[:0], b.Decodes.Bounded...)
		b.Reqs, b.Decodes.Bounded = reqs, bounded
		for ask := range 2 {
			if got := k.StepTimeInto(b, per); !reflect.DeepEqual(got, want[i]) {
				t.Errorf("%s mixed step %d, ask %d: %+v, a kernel with another history %+v", name, i, ask, got, want[i])
				return
			}
		}
		seen[want[i].NoOverlap] = true
	}
	if len(seen) < len(bs)/4 { // prompts padded to capture sizes repeat prices
		t.Errorf("%s: %d prices over %d mixed steps; the law is vacuous", name, len(seen), len(bs))
	}
}

// maxMixedAllocs and maxMixedGrowth bound a mixed step's allocations and the memory thousands of
// them leave held: a table that keeps every step's counts grows by about a kilobyte a step.
const (
	maxMixedAllocs = 120
	maxMixedGrowth = 300 // bytes a step
)

// CheckMixedStepCost holds what a mixed step of new token counts costs, by counting: a step lowers
// each class of the plan at most once a pass, whatever the batch; asked again it does no work; and
// its allocations and the memory it leaves behind are bounded.
func CheckMixedStepCost(t T, name string, k Priced, m Mix) {
	t.Helper()
	bounds, _ := k.DecodeBounds()
	per := map[kernel.Resource]time.Duration{}
	const warm, steps = 1500, 3000
	bs := mixedSteps(bounds, 77, warm+steps, m)
	most := int64(0)
	for _, b := range bs[:warm] {
		before := k.Work()
		k.StepTimeInto(b, per)
		w := k.Work()
		most = max(most, w.TokenLowered-before.TokenLowered)
		before = w
		k.StepTimeInto(b, per)
		if before.Steps++; k.Work() != before {
			t.Errorf("%s: a mixed step asked again did work: %+v, want %+v", name, k.Work(), before)
			return
		}
	}
	held := func() int64 {
		runtime.GC()
		runtime.GC()
		var m runtime.MemStats
		runtime.ReadMemStats(&m)
		return int64(m.HeapAlloc)
	}
	var before, after runtime.MemStats
	h0 := held()
	runtime.ReadMemStats(&before)
	for _, b := range bs[warm:] {
		k.StepTimeInto(b, per)
	}
	runtime.ReadMemStats(&after)
	growth := float64(held()-h0) / steps
	allocs := float64(after.Mallocs-before.Mallocs) / steps
	t.Logf("%s: a new mixed step lowers at most %d classes, allocates %.1f times, leaves %.0f bytes", name, most, allocs, growth)
	if most == 0 {
		t.Errorf("%s: no mixed step lowered a token class; the law is vacuous", name)
	}
	if most > maxClasses {
		t.Errorf("%s: a mixed step lowers %d token classes, more than %d: the work grows with the layers", name, most, maxClasses)
	}
	if allocs > maxMixedAllocs {
		t.Errorf("%s: a mixed step allocates %.1f times (bound %d)", name, allocs, maxMixedAllocs)
	}
	if growth > maxMixedGrowth {
		t.Errorf("%s: a mixed step leaves %.0f bytes held (bound %d)", name, growth, maxMixedGrowth)
	}
	runtime.KeepAlive(bs)
	runtime.KeepAlive(k)
}

// maxClasses is the most token classes a step lowers today (the drafting passes of Nemotron's MTP, 94)
// with room; a model has 30 to 90 layers of several entries each, so a core that lowers every entry
// passes it.
const maxClasses = 128
