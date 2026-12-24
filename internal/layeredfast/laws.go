package layeredfast

import (
	"math"
	"math/rand/v2"
	"reflect"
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

// measured is the work one steady step costs, as the counters' growth over measure steps after
// warm steps (the Steps counter aside).
func measured(k Priced, bs []kernel.Batch, warm, measure int) layered.Work {
	per := map[kernel.Resource]time.Duration{}
	for i := range warm {
		k.StepTimeInto(bs[i%len(bs)], per)
	}
	before := k.Work()
	for i := warm; i < warm+measure; i++ {
		k.StepTimeInto(bs[i%len(bs)], per)
	}
	after := k.Work()
	var d layered.Work
	av, bv, dv := reflect.ValueOf(after), reflect.ValueOf(before), reflect.ValueOf(&d).Elem()
	for i := range dv.NumField() {
		dv.Field(i).SetInt(av.Field(i).Int() - bv.Field(i).Int())
	}
	return d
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
//   - a step visits the same (segment group, class) positions at every batch: the plan's
//     structure, not the batch, sets it;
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
	minTerms := int64(math.MaxInt64)
	large := map[int]layered.Work{}
	for i, sh := range shapes {
		worst := measured(k, jumpingSteps(bounds, sh.n, sh.ctx, warm+measure), warm, measure)
		if i == 0 {
			ref = worst
			t.Logf("%s per %d steady steps at %dx%d, every step's contexts new: %+v", name, measure, sh.n, sh.ctx, worst)
		}
		if worst.ContextVisits == 0 || worst.ContextProblems == 0 || worst.ContextLowered == 0 {
			t.Errorf("%s %dx%d: no context problem lowered in the worst case; the law is vacuous", name, sh.n, sh.ctx)
			continue
		}
		if worst.ContextVisits != ref.ContextVisits {
			t.Errorf("%s: %d steady steps visit %d context positions at %dx%d but %d at %dx%d", name, measure, ref.ContextVisits, shapes[0].n, shapes[0].ctx, worst.ContextVisits, sh.n, sh.ctx)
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
			w := worst
			if form.steps != nil {
				w = measured(k, form.steps, warm, measure)
			}
			switch {
			case w.TokenBuilds != 0:
				t.Errorf("%s %s %dx%d: %d token-count builds over %d steady steps", name, form.name, sh.n, sh.ctx, w.TokenBuilds, measure)
			case w.ContextVisits != worst.ContextVisits, w.ContextLowered > w.ContextVisits-w.ContextReplays, w.ProblemsPriced > w.ContextProblems:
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

var sink float64

// reference is a fixed amount of arithmetic, timed beside the steps so a slow spell of the
// machine scales it and the steps alike.
func reference() {
	x := 1.0
	for i := range 20_000 {
		x = x*1.0000001 + float64(i&7)
	}
	sink += x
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
