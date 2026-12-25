// Original to blis. EXPERIMENTAL: the layered core's contracts and laws, on the stand-in layers of
// layeredtest. Each test states its GIVEN/WHEN/THEN contract; inputs come from named seeded
// streams. The W2 review findings each test covers are named in its comment.

package layered

import (
	"errors"
	"fmt"
	"math"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/inference-sim/inference-sim/substrate/contracts/conformance/kerneltest"
	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/contracts/kernel"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/dispatch"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/facts"
	lt "github.com/inference-sim/inference-sim/substrate/kernel/layered/layeredtest"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/memo"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/op"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/theta"
)

func layersFor(p *plan.PoolPlan, handles op.Feature) Layers {
	return Layers{Facts: lt.Facts{}, Costs: lt.Costs{}, Prices: lt.Prices{}, Dispatch: lt.Chooser(), Ops: lt.NewOps(p, handles)}
}

func inputsFor(t testing.TB, p *plan.PoolPlan) Inputs {
	t.Helper()
	return Inputs{Plan: p, Chip: lt.Chip(t), Theta: lt.Theta(t), Layers: layersFor(p, lt.All)}
}

func coreFor(t testing.TB, p *plan.PoolPlan) *Core {
	t.Helper()
	c, err := New(inputsFor(t, p))
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func batches(name string, c *Core, n int) []kernel.Batch {
	r := lt.Stream(name)
	bounds, _ := c.DecodeBounds()
	out := make([]kernel.Batch, n)
	for i := range out {
		out[i] = lt.RandomBatch(r, bounds)
	}
	return out
}

// GIVEN a deployment missing a layer, or a plan, kernel row or batch the layers cannot price
// WHEN the core is built (or the step priced) THEN it is refused naming the layer, never priced
// by a fallback or with a part skipped (findings 5, 12; the "Also" note: Costs).
func TestWhatCannotBePricedIsRefusedNamingItsLayer(t *testing.T) {
	type edit func(*Inputs)
	for name, c := range map[string]struct {
		edit  edit
		layer int    // a MissingLayerError's layer, or 0
		says  string // else an error that says this
	}{
		"no plan":      {func(in *Inputs) { in.Plan = nil }, 6, ""},
		"no chip":      {func(in *Inputs) { in.Chip = nil }, 1, ""},
		"no facts":     {func(in *Inputs) { in.Layers.Facts = nil }, 2, ""},
		"no costs":     {func(in *Inputs) { in.Layers.Costs = nil }, 3, ""},
		"no prices":    {func(in *Inputs) { in.Layers.Prices = nil }, 3, ""},
		"no dispatch":  {func(in *Inputs) { in.Layers.Dispatch = nil }, 4, ""},
		"no operators": {func(in *Inputs) { in.Layers.Ops = nil }, 5, ""},
		"no θ":         {func(in *Inputs) { in.Theta = nil }, 0, "layer 1 (θ)"},
		"drafter unhandled": {func(in *Inputs) {
			in.Plan.DraftLayers = in.Plan.Layers[:3]
			in.Layers.Ops = lt.NewOps(in.Plan, lt.All&^op.FeatureDrafts)
		}, 5, ""},
		"micro-batching unhandled": {func(in *Inputs) {
			in.Plan.Microbatch = true
			in.Layers.Ops = lt.NewOps(in.Plan, lt.All&^op.FeatureMicrobatch)
		}, 5, ""},
		"launch changes unhandled": {func(in *Inputs) {
			in.Plan.Launches = []plan.LaunchChange{{FromTokens: 1, ToTokens: 8, PerLayer: -2}}
			in.Layers.Ops = lt.NewOps(in.Plan, lt.All&^op.FeatureLaunches)
		}, 5, ""},
		"unidentified plan kernel": {func(in *Inputs) { in.Plan.Layers[4].KernelImpl.CodeHash = "" }, 0, "layer 6 (engine lowering): plan layer 1"},
		"stage outside Plan.Stages": {func(in *Inputs) {
			in.Plan.Stages = []plan.LayerSpan{{Start: 0, End: 1}, {Start: 1, End: 4}}
		}, 0, "runs on stage 0, but Plan.Stages puts it on 1"},
		"row arch not sm_*":     {func(in *Inputs) { in.Layers.Ops = archOps{lt.NewOps(in.Plan, lt.All), "9.0"} }, 0, "not in the sm_* form"},
		"row with no code hash": {func(in *Inputs) { in.Layers.Ops = archOps{lt.NewOps(in.Plan, lt.All), ""} }, 0, "states no "},
	} {
		t.Run(name, func(t *testing.T) {
			in := inputsFor(t, lt.Model(4, 1))
			c.edit(&in)
			_, err := New(in)
			var m *MissingLayerError
			switch {
			case c.layer > 0 && (!errors.As(err, &m) || m.Layer != c.layer):
				t.Errorf("got %v, want a refusal naming layer %d", err, c.layer)
			case c.layer == 0 && (err == nil || !strings.Contains(err.Error(), c.says)):
				t.Errorf("got %v, want an error saying %q", err, c.says)
			}
		})
	}
	in := inputsFor(t, lt.Model(4, 1))
	in.Layers.Ops = lt.NewOps(in.Plan, lt.All&^op.FeatureTail)
	k, err := New(in)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		var m *MissingLayerError
		if r := recover(); r == nil || !errors.As(r.(error), &m) || m.Layer != 5 {
			t.Fatalf("a batch with a tail the operators do not handle: %v", r)
		}
	}()
	k.StepTime(kernel.Batch{Reqs: []kernel.ReqShape{{Scheduled: 8, PromptLen: 8, TailRows: 2}}, TailFrom: 2})
}

// archOps names its first row with another arch (or no code hash, for "").
type archOps struct {
	*lt.Ops
	arch string
}

func (a archOps) Rows() []facts.Row {
	r := a.Ops.Rows()
	if a.arch == "" {
		r[0].CodeHash = ""
	} else {
		r[0].Arch = a.arch
	}
	return r
}

// asKernel holds the core to the Kernel contract's step laws (kerneltest); every other method is
// today's core's in substrate/kernel's Layered and is not exercised here.
type asKernel struct {
	kernel.Kernel
	c *Core
}

func (k asKernel) StepTime(b kernel.Batch) kernel.StepEstimate { return k.c.StepTime(b) }

// GIVEN one- and multi-stage plans WHEN random batches are priced THEN the Kernel contract's step
// laws hold (stage figures sum exactly, Trust is stable and stated).
func TestKernelContractStepLaws(t *testing.T) {
	for _, stages := range []int{1, 2, 3} {
		c := coreFor(t, lt.Model(6, stages))
		bs := batches(fmt.Sprintf("conformance/%d", stages), c, 40)
		kerneltest.TestStages(t, asKernel{c: c}, bs)
		kerneltest.TestTrust(t, asKernel{c: c}, bs)
		for i, b := range bs {
			e := c.StepTime(b)
			if (len(e.Stages) > 0) != (stages > 1) || e.Overlap > e.NoOverlap || e.NoOverlap <= 0 {
				t.Fatalf("stages %d batch %d: %+v", stages, i, e)
			}
		}
	}
}

// GIVEN a core, a clone and a second core built from the same inputs WHEN they price the same
// batches in different orders THEN every batch prices the same (INV-6; the shared memo tables
// fill in any order with pure functions of their keys: finding 13).
func TestPricesAreDeterministicAcrossClonesAndOrders(t *testing.T) {
	p := lt.Model(6, 2)
	a := coreFor(t, p)
	b, fresh := a.Clone(), coreFor(t, p)
	bs := batches("determinism", a, 60)
	want := make([]kernel.StepEstimate, len(bs))
	for i, x := range bs {
		want[i] = a.StepTime(x)
	}
	for _, i := range lt.Stream("determinism/order").Perm(len(bs)) {
		if got := b.StepTime(bs[i]); !reflect.DeepEqual(got, want[i]) {
			t.Fatalf("clone, batch %d: %+v, want %+v", i, got, want[i])
		}
	}
	for i := len(bs) - 1; i >= 0; i-- {
		if got := fresh.StepTime(bs[i]); !reflect.DeepEqual(got, want[i]) {
			t.Fatalf("second core, batch %d: %+v, want %+v", i, got, want[i])
		}
	}
}

// GIVEN a set of one-token decoders WHEN they are listed (in any order, in any split between the
// list and the totals) or stated as totals THEN the step prices the same; and moving one decoder's
// context moves the price, so the equivalence is not a price that ignores contexts (findings 2,
// 22).
func TestDecodersPriceTheSameListedOrAsTotals(t *testing.T) {
	c := coreFor(t, lt.Model(4, 1))
	bounds, ok := c.DecodeBounds()
	if !ok || len(bounds) == 0 {
		t.Fatal("the stand-in operators declare bounds")
	}
	r := lt.Stream("totals")
	for trial := 0; trial < 200; trial++ {
		ctx := make([]int, 1+r.IntN(30))
		for i := range ctx {
			ctx[i] = 2 + r.IntN(20000)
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
		prefill := []kernel.ReqShape{{Scheduled: 300, PromptLen: 900, Computed: 200}}
		want := c.StepTime(kernel.Batch{Reqs: prefill, Decodes: totals(ctx)})
		split := r.IntN(len(ctx) + 1)
		perm := slices.Clone(ctx)
		r.Shuffle(len(perm), func(i, j int) { perm[i], perm[j] = perm[j], perm[i] })
		for name, b := range map[string]kernel.Batch{
			"listed":   {Reqs: append(slices.Clone(prefill), listed(perm)...)},
			"split":    {Reqs: append(listed(perm[:split]), prefill...), Decodes: totals(perm[split:])},
			"reversed": {Reqs: append(listed(reversed(perm)), prefill...)},
		} {
			if got := c.StepTime(b); !reflect.DeepEqual(got, want) {
				t.Fatalf("trial %d, %s: %+v, totals %+v", trial, name, got, want)
			}
		}
		moved := slices.Clone(ctx)
		moved[r.IntN(len(moved))] += 4096
		if c.StepTime(kernel.Batch{Reqs: prefill, Decodes: totals(moved)}).NoOverlap == want.NoOverlap {
			t.Fatalf("trial %d: a decoder's context moved and the price did not", trial)
		}
	}
}

func reversed(xs []int) []int {
	out := slices.Clone(xs)
	slices.Reverse(out)
	return out
}

// batchField is how one kernel.Batch field reaches the core: into the step's counts (the key of
// its token-count prices) or only into the context shape (priced every step), and a valid
// perturbation of it.
type batchField struct {
	counts  bool
	perturb func(*kernel.Batch)
	// tail fields are read only of a batch with no decoders as totals (a tail trims each
	// request's rows, which totals cannot state: kernel.Batch.Validate)
	tail bool
	// unread fields are declared read by no operator (op.Shape.Verifies: a verify listed reads
	// no bound and the drafter's pass reads the step's own shape), so they must change nothing.
	unread bool
}

var batchFields = map[string]batchField{
	"Reqs":              {true, func(b *kernel.Batch) { b.Reqs = append(b.Reqs, kernel.ReqShape{Scheduled: 40, PromptLen: 100}) }, false, false},
	"DecodeThreshold":   {false, func(b *kernel.Batch) { b.DecodeThreshold += 7 }, false, false},
	"SMBudget":          {true, func(b *kernel.Batch) { b.SMBudget = 77 }, false, false},
	"PadTokens":         {true, func(b *kernel.Batch) { b.PadTokens += 3 }, false, false},
	"GroupTokens":       {true, func(b *kernel.Batch) { b.GroupTokens = 8 * (b.Tokens() + b.PadTokens) }, false, false},
	"DraftPaddedTokens": {true, func(b *kernel.Batch) { b.DraftPaddedTokens += 16 }, false, false},
	"SkipDrafts":        {true, func(b *kernel.Batch) { b.SkipDrafts = !b.SkipDrafts }, false, false},
	"TailFrom":          {true, func(b *kernel.Batch) { b.TailFrom = 2 }, true, false},
	"TailPadTokens":     {true, func(b *kernel.Batch) { b.TailFrom, b.TailPadTokens = 2, 5 }, true, false},
	"ExpertRankTokens":  {true, func(b *kernel.Batch) { b.ExpertRankTokens += 9 }, false, false},
	"GroupAlikeTokens": {true, func(b *kernel.Batch) {
		b.GroupTokens = max(b.GroupTokens, 8*(b.Tokens()+b.PadTokens))
		b.GroupAlikeTokens = b.GroupTokens / 2
	}, false, false},
	"Decodes.Count": {true, func(b *kernel.Batch) {
		b.Decodes.Count++
		b.Decodes.Context += 100
		b.Decodes.Longest = max(b.Decodes.Longest, 100)
	}, false, false},
	"Decodes.Context": {false, func(b *kernel.Batch) { b.Decodes.Context++ }, false, false},
	"Decodes.Longest": {false, func(b *kernel.Batch) { b.Decodes.Longest++; b.Decodes.Context++ }, false, false},
	"Decodes.Bounded": {false, func(b *kernel.Batch) { b.Decodes.Bounded[0]++ }, false, false},
	// Width: the same requests verifying two rows each schedule twice the tokens (each context
	// grows by the extra row so it covers its rows, Validate).
	"Decodes.Width": {true, func(b *kernel.Batch) {
		b.Decodes.Width, b.Decodes.Context, b.Decodes.Longest = 2, b.Decodes.Context+int64(b.Decodes.Count), b.Decodes.Longest+1
		b.DecodeThreshold = max(b.DecodeThreshold, 2)
	}, false, false},
	"Decodes.Rows": {false, func(b *kernel.Batch) { b.Decodes.Rows = append(slices.Clone(b.Decodes.Rows), 7) }, false, true},
	"Decodes.Draft": {false, func(b *kernel.Batch) {
		b.Decodes.Draft = &kernel.DecodeTotals{Count: b.Decodes.Count, Context: b.Decodes.Context + int64(b.Decodes.Count),
			Longest: b.Decodes.Longest + 1}
	}, false, true},
}

// GIVEN every field of kernel.Batch (enumerated by reflection, so a new field fails until it is
// classified) WHEN one is perturbed THEN a field a token-count operator reads changes the step's
// counts, the key of its memoized prices, and a field only context operators read leaves the key
// unchanged and reaches their shape (DESIGN_R4 §2.5.3, both directions; findings 3, 4, 21).
func TestEveryBatchFieldReachesExactlyTheKeysThatReadIt(t *testing.T) {
	var names []string
	bt := reflect.TypeFor[kernel.Batch]()
	for i := 0; i < bt.NumField(); i++ {
		f := bt.Field(i)
		if f.Type == reflect.TypeFor[kernel.DecodeTotals]() {
			for j := 0; j < f.Type.NumField(); j++ {
				names = append(names, f.Name+"."+f.Type.Field(j).Name)
			}
			continue
		}
		names = append(names, f.Name)
	}
	for _, n := range names {
		if _, ok := batchFields[n]; !ok {
			t.Errorf("kernel.Batch.%s reaches neither the counts nor the context shape (classify it in batchFields)", n)
		}
	}
	if t.Failed() {
		return
	}
	p := lt.Model(4, 1)
	p.Drafts.Chain, p.DraftLayers = 2, p.Layers[:3]
	c := coreFor(t, p)
	bounds, _ := c.DecodeBounds()
	r := lt.Stream("perturb")
	for trial := 0; trial < 50; trial++ {
		base := lt.RandomBatch(r, bounds)
		base.Decodes.Add(100, bounds)
		for _, n := range names {
			f := batchFields[n]
			from := base
			if f.tail {
				from.Decodes = kernel.DecodeTotals{}
			}
			b := from
			b.Reqs, b.Decodes.Bounded = slices.Clone(from.Reqs), slices.Clone(from.Decodes.Bounded)
			f.perturb(&b)
			if err := b.Validate(); err != nil {
				t.Fatalf("%s: the perturbation is invalid: %v", n, err)
			}
			c.read(from)
			k0, s0 := c.shape.Counts, shapeOf(c)
			c.read(b)
			k1, s1 := c.shape.Counts, shapeOf(c)
			if f.unread {
				// A field the core declares it does not read moves neither the key, nor the shape,
				// nor the price.
				if k0 != k1 || !reflect.DeepEqual(s0, s1) || !reflect.DeepEqual(c.StepTime(from), c.StepTime(b)) {
					t.Fatalf("trial %d: %s is declared unread but reached the core", trial, n)
				}
				continue
			}
			if (k0 != k1) != f.counts {
				t.Fatalf("trial %d: %s moved the counts %v (want %v):\n%+v\n%+v", trial, n, k0 != k1, f.counts, k0, k1)
			}
			if !f.counts && reflect.DeepEqual(s0, s1) {
				t.Fatalf("trial %d: %s reaches no operator", trial, n)
			}
		}
	}
	if pp := c.in.Plan; pp.Graphs.Decode == pp.Graphs.Other {
		t.Fatal("the launch must differ by step for the counts to carry it")
	}
}

// countsSeen is the stand-in operators, recording the counts each token-count call was given.
type countsSeen struct {
	*lt.Ops
	seen []op.Counts
}

func (o *countsSeen) Counts(l *plan.LoweredLayer, c *op.Counts, dst []op.Problem) ([]op.Problem, error) {
	o.seen = append(o.seen, *c)
	return o.Ops.Counts(l, c, dst)
}

// GIVEN random batches WHEN each is priced THEN every token-count call sees the batch's tokens
// and its padded tokens as the contract defines them: Padded = Tokens() + PadTokens
// (kernel.Batch.PaddedTokens; finding 3), never the larger of the two.
func TestOperatorsSeeTheContractsPaddedTokens(t *testing.T) {
	p := lt.Model(4, 1)
	rec := &countsSeen{Ops: lt.NewOps(p, lt.All)}
	in := inputsFor(t, p)
	in.Layers.Ops = rec
	c, err := New(in)
	if err != nil {
		t.Fatal(err)
	}
	calls := 0
	for i, b := range batches(t.Name(), c, 200) {
		rec.seen = rec.seen[:0]
		c.StepTime(b)
		for _, got := range rec.seen {
			if got.Pass > 0 {
				continue // a drafter pass counts its own tokens
			}
			calls++
			if got.Tokens != b.Tokens() || got.Padded != b.PaddedTokens() {
				t.Fatalf("batch %d: operators saw %d tokens padded to %d; the batch has %d padded to %d",
					i, got.Tokens, got.Padded, b.Tokens(), b.PaddedTokens())
			}
		}
	}
	if calls == 0 {
		t.Fatal("no token-count call was made: the test checks nothing")
	}
}

// shapeOf is the context shape the core gave its operators, as values.
func shapeOf(c *Core) [5]any {
	return [5]any{c.shape.DecodeThreshold, c.shape.Decodes.Count, c.shape.Decodes.Context, c.shape.Decodes.Longest,
		slices.Clone(c.shape.Decodes.Bounded)}
}

// GIVEN a plan whose decode steps run a full graph and whose other steps run piecewise, and
// capture up to its ceiling, WHEN steps of each kind are read THEN each launches as the plan says
// for that step: a uniform decode step the decode launch, a mixed step the other launch, a step
// padded past the ceiling eagerly. The launch is part of the step's counts and of every dispatch
// key, so a mixed step never gets a decode step's choices (finding 8).
func TestEachStepLaunchesAsThePlanSaysForIt(t *testing.T) {
	p := lt.Model(2, 1)
	p.Graphs.Other = plan.LaunchEager
	c := coreFor(t, p)
	r := lt.Stream("launch")
	for trial := 0; trial < 300; trial++ {
		var decode kernel.Batch
		for i, n := 0, 1+r.IntN(200); i < n; i++ {
			decode.Decodes.Add(1+r.IntN(9000), c.bounds)
		}
		mixed := decode
		mixed.Reqs = []kernel.ReqShape{{Scheduled: 2 + r.IntN(100), PromptLen: 500}}
		over := decode
		over.PadTokens = int(p.Graphs.Ceiling) + 1
		for _, x := range []struct {
			b    kernel.Batch
			want plan.Launch
		}{{decode, plan.LaunchGraph}, {mixed, plan.LaunchEager}, {over, plan.LaunchEager}} {
			c.read(x.b)
			if c.shape.Launch != x.want || c.ctx.Launch != x.want {
				t.Fatalf("trial %d: launch %q (ctx %q), want %q", trial, c.shape.Launch, c.ctx.Launch, x.want)
			}
		}
	}
	e1, e2 := c.StepTime(kernel.Batch{Decodes: decodes(c, 64, 2000)}), c.StepTime(kernel.Batch{Decodes: decodes(c, 64, 2000), PadTokens: 600})
	if e1.PerClass[kernel.ClassUncoveredHost] >= e2.PerClass[kernel.ClassUncoveredHost] {
		t.Errorf("an eager step's host %v is not above the captured step's %v", e2.PerClass[kernel.ClassUncoveredHost], e1.PerClass[kernel.ClassUncoveredHost])
	}
}

func decodes(c *Core, n, ctx int) kernel.DecodeTotals {
	var d kernel.DecodeTotals
	for i := 0; i < n; i++ {
		d.Add(ctx+i, c.bounds)
	}
	return d
}

// GIVEN a plan with a drafter, micro-batching or launch changes WHEN a step is priced THEN that
// structure is priced (finding 5): each drafter pass adds the drafter's layers (more passes never
// cheaper; a step that skips drafting cheaper), two-batch overlap hides communication behind
// compute (with blocking launches, so lanes are the only overlap: Overlap < NoOverlap only with
// micro-batches), and a fused kernel's launch change moves the step's launches.
func TestThePlansStructureIsPriced(t *testing.T) {
	b := kernel.Batch{Reqs: []kernel.ReqShape{{Scheduled: 200, PromptLen: 400}}}
	price := func(edit func(*plan.PoolPlan), b kernel.Batch) kernel.StepEstimate {
		p := lt.Model(4, 1)
		edit(p)
		c := coreFor(t, p)
		b.Decodes = decodes(c, 32, 3000)
		return c.StepTime(b)
	}
	drafts := func(n int) func(*plan.PoolPlan) {
		return func(p *plan.PoolPlan) { p.Drafts.Chain, p.DraftLayers = n, slices.Clone(p.Layers[:3]) }
	}
	none, two, three := price(func(*plan.PoolPlan) {}, b), price(drafts(2), b), price(drafts(3), b)
	if none.NoOverlap >= two.NoOverlap || two.NoOverlap >= three.NoOverlap {
		t.Errorf("drafter passes 0/2/3: %v %v %v", none.NoOverlap, two.NoOverlap, three.NoOverlap)
	}
	skip := b
	skip.SkipDrafts = true
	if s := price(drafts(2), skip); s.NoOverlap >= two.NoOverlap {
		t.Errorf("a step that skips drafting %v, one that drafts %v", s.NoOverlap, two.NoOverlap)
	}
	blocking := func(micro bool) func(*plan.PoolPlan) {
		return func(p *plan.PoolPlan) { p.Host.BlockingLaunch, p.Microbatch = true, micro }
	}
	one, tbo := price(blocking(false), b), price(blocking(true), b)
	if one.NoOverlap-one.Overlap >= tbo.NoOverlap-tbo.Overlap {
		t.Errorf("two-batch overlap hides %v, one batch %v", tbo.NoOverlap-tbo.Overlap, one.NoOverlap-one.Overlap)
	}
	more := price(func(p *plan.PoolPlan) { p.Launches = []plan.LaunchChange{{FromTokens: 1, ToTokens: 4096, PerLayer: 3}} }, b)
	if more.PerClass[kernel.ClassUncoveredHost] <= none.PerClass[kernel.ClassUncoveredHost] {
		t.Errorf("three more launches a layer: host %v, without %v", more.PerClass[kernel.ClassUncoveredHost], none.PerClass[kernel.ClassUncoveredHost])
	}
}

// GIVEN batches far below the capture ceiling, under one launch for every step, WHEN a decoder is
// added, a context grows, or the drawn expert load rises THEN the step never gets cheaper
// (metamorphic laws with no oracle; the drawn load reaching the price is finding 11's input).
func TestMoreWorkNeverPricesLess(t *testing.T) {
	p := lt.Model(4, 1)
	p.Graphs.Other = p.Graphs.Decode
	c := coreFor(t, p)
	r := lt.Stream("monotone")
	for trial := 0; trial < 300; trial++ {
		var d kernel.DecodeTotals
		ctxs := make([]int, 1+r.IntN(60))
		for i := range ctxs {
			ctxs[i] = 1 + r.IntN(30000)
			d.Add(ctxs[i], c.bounds)
		}
		b := kernel.Batch{Decodes: d, ExpertRankTokens: 1 + r.IntN(64)}
		base := c.StepTime(b).NoOverlap
		added := b
		added.Decodes = kernel.DecodeTotals{}
		for _, x := range append(ctxs, 1+r.IntN(30000)) {
			added.Decodes.Add(x, c.bounds)
		}
		grown := b
		grown.Decodes = kernel.DecodeTotals{}
		for i, x := range ctxs {
			if i == 0 {
				x += 1 + r.IntN(5000)
			}
			grown.Decodes.Add(x, c.bounds)
		}
		loaded := b
		loaded.ExpertRankTokens += 1 + r.IntN(64)
		for name, x := range map[string]kernel.Batch{"a decoder more": added, "a longer context": grown, "a heavier expert rank": loaded} {
			if got := c.StepTime(x).NoOverlap; got < base {
				t.Fatalf("trial %d, %s: %v < %v", trial, name, got, base)
			}
		}
		if c.StepTime(loaded).NoOverlap == base {
			t.Fatalf("trial %d: the drawn expert load does not reach the price", trial)
		}
	}
}

// GIVEN the committed θ, of which some terms are assumed, WHEN a step is priced by layers that
// never read those terms THEN its Trust is not the assumed rank, and it is the rank of a term the
// step read (finding 18).
func TestStepTrustIsOverTheTermsItsPricesRead(t *testing.T) {
	c := coreFor(t, lt.Model(4, 1))
	for i, b := range batches("trust", c, 30) {
		e := c.StepTime(b)
		if e.Trust.Rank == 0 || e.Trust.Rank >= 7 {
			t.Fatalf("batch %d: trust %+v", i, e.Trust)
		}
		if !c.used.Has(byName(t, e.Trust.Entry)) {
			t.Fatalf("batch %d: trust names %s, which the step did not read", i, e.Trust.Entry)
		}
	}
}

// surface is a stand-in measured surface: factor f for problems with M <= hull.
type surface struct {
	f     float64
	hull  int64
	trust kernel.Trust
}

func (s surface) Factor(sh motif.Shape, _ motif.Load) (float64, bool) { return s.f, sh.M <= s.hull }
func (s surface) Trust() kernel.Trust                                 { return s.trust }

type surfaces map[motif.SurfaceKey]motif.Surface

func (s surfaces) Surface(k motif.SurfaceKey) (motif.Surface, bool) { x, ok := s[k]; return x, ok }

// GIVEN a measured surface for the GEMM kernel on this chip (DESIGN_R4 §2.7.2) WHEN a step's GEMMs
// are inside its hull THEN their device price is multiplied by its factor and the step carries
// the surface's trust where it is the least trusted; outside the hull, or for another chip, the
// step prices as the θ model alone.
func TestASurfaceCorrectsOnlyInsideItsHull(t *testing.T) {
	p := lt.Model(4, 1)
	plain := coreFor(t, p)
	in := inputsFor(t, p)
	tr := kernel.Trust{Rank: 6, Method: "surface", Entry: "gemm-surface"}
	in.Layers.Surfaces = surfaces{{Row: lt.Rows()[lt.RowGEMM], Hardware: in.Chip.Name}: surface{f: 1.5, hull: 256, trust: tr}}
	corr, err := New(in)
	if err != nil {
		t.Fatal(err)
	}
	in.Layers.Surfaces = surfaces{{Row: lt.Rows()[lt.RowGEMM], Hardware: "b200"}: surface{f: 1.5, hull: 256, trust: tr}}
	other, err := New(in)
	if err != nil {
		t.Fatal(err)
	}
	small := kernel.Batch{Decodes: decodes(plain, 64, 4000)}
	large := kernel.Batch{Decodes: decodes(plain, 64, 4000), Reqs: []kernel.ReqShape{{Scheduled: 400, PromptLen: 400}}}
	if a, b := plain.StepTime(small), corr.StepTime(small); b.NoOverlap <= a.NoOverlap || b.Trust != tr {
		t.Errorf("inside the hull: corrected %v (trust %+v), plain %v", b.NoOverlap, b.Trust, a.NoOverlap)
	}
	if a, b := plain.StepTime(large), corr.StepTime(large); !reflect.DeepEqual(a, b) {
		t.Errorf("outside the hull: corrected %+v, plain %+v", b, a)
	}
	if a, b := plain.StepTime(small), other.StepTime(small); !reflect.DeepEqual(a, b) {
		t.Errorf("another chip's surface applied: %+v, plain %+v", b, a)
	}
}

// gridBound is the declared error bound of the stand-in scan's grid: its price is affine in the
// context, so interpolation is exact up to rounding.
const gridBound = 1e-9

func gridded(t testing.TB, p *plan.PoolPlan) *Core {
	t.Helper()
	g, err := memo.NewGrid([]int64{0, 1 << 10, 1 << 14, 1 << 18, 1 << 22, 1 << 26}, gridBound)
	if err != nil {
		t.Fatal(err)
	}
	in := inputsFor(t, p)
	in.Layers.Ops = lt.NewOps(p, lt.All).WithScan()
	in.Layers.Grids = map[dispatch.ProblemKind]*memo.Grid{dispatch.ProblemScan: g}
	c, err := New(in)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// GIVEN a declared grid for a context kind (DESIGN_R4 §2.7.3) WHEN steps are priced with it THEN
// each step is within the declared bound of the exact price (memos off, the grid is unused and
// the prices are exact).
func TestAGridIsWithinItsDeclaredBound(t *testing.T) {
	p := lt.Model(4, 1)
	in := inputsFor(t, p)
	in.Layers.Ops = lt.NewOps(p, lt.All).WithScan()
	exact, err := New(in)
	if err != nil {
		t.Fatal(err)
	}
	grid := gridded(t, p)
	for i, b := range batches("grid", exact, 100) {
		a, g := exact.StepTime(b), grid.StepTime(b)
		if d := math.Abs(float64(g.NoOverlap - a.NoOverlap)); d > gridBound*float64(a.NoOverlap)+1 {
			t.Fatalf("batch %d: grid %v, exact %v", i, g.NoOverlap, a.NoOverlap)
		}
		if !memo.On && !reflect.DeepEqual(a, g) {
			t.Fatalf("batch %d: memos off, a grid changed the price", i)
		}
	}
}

// GIVEN a warm core WHEN it prices a steady decode step into a reused estimate THEN it allocates
// nothing (finding 15; memos on).
func TestASteadyStepAllocatesNothing(t *testing.T) {
	if !memo.On {
		t.Skip("memos off recompute every step")
	}
	c := coreFor(t, lt.Model(16, 2))
	b := kernel.Batch{Decodes: decodes(c, 256, 4000)}
	var e kernel.StepEstimate
	c.StepEstimateInto(b, &e)
	if n := testing.AllocsPerRun(200, func() { c.StepEstimateInto(b, &e) }); n != 0 {
		t.Errorf("%v allocations per steady step", n)
	}
}

func byName(t *testing.T, name string) theta.Term {
	t.Helper()
	x, ok := theta.ByName(name)
	if !ok {
		t.Fatalf("no θ term %q", name)
	}
	return x
}

// BenchmarkSteadyDecode is ns and allocations per steady decode step for 64 vs 512 running
// requests and 1k vs 8k context, on a 64-layer model (attention, a GEMM and MoE with its
// all-to-all per layer: 64 segments, ~450 terms), priced through StepEstimateInto. Neither figure
// may grow with requests or context (no per-request walk, no per-token loop).
func BenchmarkSteadyDecode(b *testing.B) {
	c := coreFor(b, lt.Model(64, 1))
	for _, n := range []int{64, 512} {
		for _, ctx := range []int{1024, 8192} {
			b.Run(fmt.Sprintf("requests=%d/context=%d", n, ctx), func(b *testing.B) {
				batch := kernel.Batch{Decodes: decodes(c, n, ctx)}
				var e kernel.StepEstimate
				c.StepEstimateInto(batch, &e)
				b.ReportAllocs()
				b.ResetTimer()
				for i := 0; i < b.N; i++ {
					c.StepEstimateInto(batch, &e)
				}
			})
		}
	}
}

// GIVEN operators that put every attention layer of one geometry in one context class, and the
// same operators giving each layer a class of its own WHEN random batches are priced THEN the two
// cores price every batch the same: sharing a class's terms within a step is exact (and the
// shared core does price per layer: a plan whose layers differ in geometry costs more).
func TestContextClassesAreTransparent(t *testing.T) {
	p := lt.Model(6, 2)
	shared := coreFor(t, p)
	in := inputsFor(t, p)
	own := lt.NewOps(p, lt.All)
	own.PerLayer = true
	in.Layers.Ops = own
	perLayer, err := New(in)
	if err != nil {
		t.Fatal(err)
	}
	for i, b := range batches("classes", shared, 60) {
		if a, x := shared.StepTime(b), perLayer.StepTime(b); !reflect.DeepEqual(a, x) {
			t.Fatalf("batch %d: shared classes %+v, per layer %+v", i, a, x)
		}
	}
	wide := lt.Model(6, 2)
	for i := range wide.Layers {
		if wide.Layers[i].Layer%2 == 1 && wide.Layers[i].Primitive == plan.PrimAttentionDecode {
			wide.Layers[i].Shape.Heads *= 4
		}
	}
	b := kernel.Batch{Decodes: decodes(shared, 128, 8000)}
	if w := coreFor(t, wide).StepTime(b); w.NoOverlap <= shared.StepTime(b).NoOverlap {
		t.Errorf("wider attention on half the layers: %v, narrow %v", w.NoOverlap, shared.StepTime(b).NoOverlap)
	}
}

// GIVEN a drafting plan (a chain of K drafts: verifies of 1+K rows) and a set of verifying
// requests WHEN they are listed (each scheduling 1+K rows on its computed context) or stated by
// width totals (kernel.DecodeTotals.Width, AddRows) THEN the step prices bit-identically, alone
// and beside a prefill and one-token decoders listed; and moving one request's context moves the
// price, so the equivalence is not a price that ignores contexts (RFC delta-engine-contract,
// speculative: the layered core prices verifies from width totals as today's core does).
func TestVerifiesPriceTheSameListedOrByWidthTotals(t *testing.T) {
	for _, chain := range []int{1, 3} {
		p := lt.Model(4, 1)
		p.Drafts.Chain, p.DraftLayers = chain, p.Layers[:3]
		c := coreFor(t, p)
		bounds, _ := c.DecodeBounds()
		w := 1 + chain
		r := lt.Stream("verifies")
		for trial := 0; trial < 200; trial++ {
			computed := make([]int, 1+r.IntN(30))
			for i := range computed {
				computed[i] = 1 + r.IntN(20000)
			}
			listed := func(cs []int) []kernel.ReqShape {
				out := make([]kernel.ReqShape, len(cs))
				for i, x := range cs {
					out[i] = kernel.ReqShape{Scheduled: w, Computed: x, PromptLen: 1 + r.IntN(x)}
				}
				return out
			}
			totals := func(cs []int) kernel.DecodeTotals {
				var d kernel.DecodeTotals
				for _, x := range cs {
					d.AddRows(x, w, bounds)
				}
				return d
			}
			th := w + r.IntN(3) // at or above the width: verifies are decodes to the classifier
			var extra []kernel.ReqShape
			if trial%2 == 1 {
				extra = []kernel.ReqShape{{Scheduled: 300, PromptLen: 900, Computed: 200}, {Scheduled: 1, PromptLen: 10, Computed: 500}}
			}
			want := c.StepTime(kernel.Batch{Reqs: append(slices.Clone(extra), listed(computed)...), DecodeThreshold: th})
			got := c.StepTime(kernel.Batch{Reqs: extra, Decodes: totals(computed), DecodeThreshold: th})
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("chain %d, trial %d: width totals %+v, listed %+v", chain, trial, got, want)
			}
			moved := slices.Clone(computed)
			moved[r.IntN(len(moved))] += 4096
			if reflect.DeepEqual(c.StepTime(kernel.Batch{Reqs: extra, Decodes: totals(moved), DecodeThreshold: th}), want) {
				t.Fatalf("chain %d, trial %d: a verify's context moved and the price did not", chain, trial)
			}
		}
	}
}

// contextSeen is the stand-in operators, recording the shape each context call was given.
type contextSeen struct {
	*lt.Ops
	seen []op.Shape
}

func (o *contextSeen) Context(l *plan.LoweredLayer, s *op.Shape, dst []op.Problem) ([]op.Problem, error) {
	cp := *s
	cp.Prefill = slices.Clone(s.Prefill)
	o.seen = append(o.seen, cp)
	return o.Ops.Context(l, s, dst)
}

// GIVEN a chain of 3 drafts whose first pass runs over the scheduled tokens, and a step of verifies
// beside a prefill finishing its prompt and one that does not WHEN the step is priced THEN the target
// pass and the drafter's first pass read the target's rows, and every later pass reads the drafting
// requests alone as one-row decoders at their context after the step: under PassRequestsSampling the
// verifiers and the finished prefill, under PassRequestsAll every request (the standard core's
// priceDraft); and the core's shape is the target's again after the step.
func TestTheDraftersLaterPassesReadTheDraftingRequests(t *testing.T) {
	for _, pr := range []plan.PassRequests{plan.PassRequestsSampling, plan.PassRequestsAll} {
		p := lt.Model(4, 1)
		p.Drafts = plan.DraftPolicy{Chain: 3, FirstPassRows: plan.FirstPassScheduled, PassRequests: pr}
		p.DraftLayers = p.Layers[:3]
		rec := &contextSeen{Ops: lt.NewOps(p, lt.All)}
		in := inputsFor(t, p)
		in.Layers.Ops = rec
		c, err := New(in)
		if err != nil {
			t.Fatal(err)
		}
		reqs := []kernel.ReqShape{
			{Scheduled: 4, Computed: 5000, PromptLen: 4000}, {Scheduled: 4, Computed: 700, PromptLen: 600},
			{Scheduled: 100, Computed: 800, PromptLen: 900},  // finishes its prompt
			{Scheduled: 300, Computed: 200, PromptLen: 9000}, // does not
		}
		wantN, wantCtx := 3, int64(5004+1+704+1+900+1)
		if pr == plan.PassRequestsAll {
			wantN, wantCtx = 4, wantCtx+500+1
		}
		c.StepTime(kernel.Batch{Reqs: reqs, DecodeThreshold: 4})
		passes := map[int]bool{}
		for _, s := range rec.seen {
			passes[s.Pass] = true
			if s.Pass <= 1 {
				if len(s.Prefill) != len(reqs) || s.Requests != len(reqs) {
					t.Fatalf("%s pass %d read %d listed rows for %d requests", pr, s.Pass, len(s.Prefill), s.Requests)
				}
				continue
			}
			if len(s.Prefill) != 0 || s.Verifies.Count != 0 || s.Decodes.Count != wantN || s.Decodes.Context != wantCtx || s.Requests != wantN {
				t.Fatalf("%s pass %d read %+v (requests %d), want %d drafting at context %d", pr, s.Pass, s.Decodes, s.Requests, wantN, wantCtx)
			}
		}
		if !passes[0] || !passes[1] || !passes[3] {
			t.Fatalf("%s: passes seen %v", pr, passes)
		}
		if len(c.shape.Prefill) != len(reqs) || c.shape.Requests != len(reqs) {
			t.Fatalf("%s: the shape after the step is not the target's: %+v", pr, c.shape)
		}
	}
}

// GIVEN a speculating plan WHEN a step verifies (listed, or by width totals with the drafter's pass
// stated by DecodeTotals.Draft) beside prefills THEN the operators are told every verified row is
// sampled and one row of every other request, and the drafting requests; a plan that does not
// speculate is told neither.
func TestTheOperatorsAreToldTheSampledRowsAndTheDraftingRequests(t *testing.T) {
	seen := func(p *plan.PoolPlan, b kernel.Batch) op.Counts {
		rec := &countsSeen{Ops: lt.NewOps(p, lt.All)}
		in := inputsFor(t, p)
		in.Layers.Ops = rec // a fresh core: its counts memo is empty
		c, err := New(in)
		if err != nil {
			t.Fatal(err)
		}
		c.StepTime(b)
		return rec.seen[0]
	}
	p := lt.Model(4, 1)
	p.Drafts = plan.DraftPolicy{Chain: 3, FirstPassRows: plan.FirstPassScheduled, PassRequests: plan.PassRequestsSampling}
	p.DraftLayers = p.Layers[:3]
	prefill := []kernel.ReqShape{{Scheduled: 100, Computed: 800, PromptLen: 900}, {Scheduled: 300, Computed: 200, PromptLen: 9000}}
	verify := kernel.ReqShape{Scheduled: 4, Computed: 5000, PromptLen: 4000}
	var tot kernel.DecodeTotals
	tot.AddRows(5000, 4, nil)
	tot.AddRows(5000, 4, nil)
	tot.Draft = &kernel.DecodeTotals{Count: 2, Context: 2 * 5005, Longest: 5005}
	for name, b := range map[string]kernel.Batch{
		"listed": {Reqs: append([]kernel.ReqShape{verify, verify}, prefill...), DecodeThreshold: 4},
		"totals": {Reqs: prefill, Decodes: tot, DecodeThreshold: 4},
	} {
		if got := seen(p, b); got.SampledRows != 10 || got.DraftRequests != 3 {
			t.Fatalf("%s: sampled %d drafting %d, want 10 and 3", name, got.SampledRows, got.DraftRequests)
		}
	}
	if got := seen(lt.Model(4, 1), kernel.Batch{Reqs: prefill, DecodeThreshold: 4}); got.SampledRows != 0 || got.DraftRequests != 0 {
		t.Fatalf("no speculation: sampled %d drafting %d", got.SampledRows, got.DraftRequests)
	}
}

// GIVEN a parallel block of 4 queries drafting 3 tokens for the requests that verify, with a context pass and a
// sequential head WHEN a step verifies beside prefills THEN the context pass reads the target's rows, the block's
// pass the verifying requests alone, each 4 rows past its context after the verify, and the sequential head one row
// each; a step of prefills runs the context pass alone; the verifies price the same listed or as width totals; and
// each draft token more costs one more run of the sequential head, the same each time.
func TestAParallelBlocksPassesReadTheVerifyingRequests(t *testing.T) {
	build := func(chain int) (*Core, *contextSeen) {
		p := lt.Model(4, 1)
		p.Drafts = plan.DraftPolicy{Chain: chain, BlockQueries: 4, PassRequests: plan.PassRequestsVerifying}
		for i, part := range []plan.DraftPart{plan.DraftContext, plan.DraftBlock, plan.DraftSequential} {
			for _, l := range p.Layers[:3] {
				l.DraftPart, l.Layer = part, i
				p.DraftLayers = append(p.DraftLayers, l)
			}
		}
		rec := &contextSeen{Ops: lt.NewOps(p, lt.All)}
		in := inputsFor(t, p)
		in.Layers.Ops = rec
		c, err := New(in)
		if err != nil {
			t.Fatal(err)
		}
		return c, rec
	}
	c, rec := build(3)
	prefills := []kernel.ReqShape{{Scheduled: 100, Computed: 800, PromptLen: 900}, {Scheduled: 300, Computed: 200, PromptLen: 9000}}
	verifies := []kernel.ReqShape{{Scheduled: 4, Computed: 5000, PromptLen: 4000}, {Scheduled: 4, Computed: 700, PromptLen: 600}}
	c.StepTime(kernel.Batch{Reqs: append(slices.Clone(verifies), prefills...), DecodeThreshold: 4})
	passes := map[int]bool{}
	for _, s := range rec.seen {
		passes[s.Pass] = true
		switch s.Pass {
		case 0, op.PassContext:
			if len(s.Prefill) != 4 || s.Requests != 4 || s.DecodeThreshold != 4 {
				t.Fatalf("pass %d read %d listed rows for %d requests", s.Pass, len(s.Prefill), s.Requests)
			}
		case op.PassBlock:
			if v := s.Verifies; len(s.Prefill) != 0 || s.Decodes.Count != 0 || v.Count != 2 || v.Width != 4 || v.Context != 5008+708 || v.Longest != 5008 {
				t.Fatalf("the block read %+v", s)
			}
		case op.PassSequential:
			if len(s.Prefill) != 0 || s.Verifies.Count != 0 || s.Decodes.Count != 2 || s.Decodes.Context != 5005+705 {
				t.Fatalf("the sequential head read %+v", s)
			}
		}
	}
	if len(passes) != 4 {
		t.Fatalf("passes seen %v", passes)
	}
	rec.seen = nil
	c.StepTime(kernel.Batch{Reqs: prefills, DecodeThreshold: 4})
	for _, s := range rec.seen {
		if s.Pass > op.PassContext {
			t.Fatalf("a step of prefills ran pass %d", s.Pass)
		}
	}
	var tot kernel.DecodeTotals
	bounds, _ := c.DecodeBounds()
	tot.Draft = &kernel.DecodeTotals{}
	for _, r := range verifies {
		tot.AddRows(r.Computed, 4, bounds)
		tot.Draft.AddRows(r.Computed+4, 4, bounds)
	}
	listed := kernel.Batch{Reqs: verifies, DecodeThreshold: 4}
	if a, b := c.StepTime(listed), c.StepTime(kernel.Batch{Decodes: tot, DecodeThreshold: 4}); a.Overlap != b.Overlap {
		t.Fatalf("listed %v, as totals %v", a.Overlap, b.Overlap)
	}
	// The sequential head's runs alone tell the chains apart: the verify keeps its width of 4.
	at := func(chain int) (sum time.Duration) {
		c, _ := build(chain)
		for _, d := range c.StepTime(listed).PerResource {
			sum += d
		}
		return sum
	}
	if d1, d2 := at(2)-at(1), at(3)-at(2); d1 <= 0 || (d2-d1).Abs() > 10 {
		t.Fatalf("one more draft costs %v, then %v", d1, d2)
	}
}

// GIVEN a parallel-block drafter of one entry WHEN the entry's part is the context's, the block's or the sequential
// head's THEN a step of verifies is priced differently for each, a step of prefills costs the entry only as the
// context's, and a longer chain costs more only where the entry is the sequential head.
func TestTheDraftPartOfAnEntryDecidesThePassThatPricesIt(t *testing.T) {
	price := func(part plan.DraftPart, chain int, b kernel.Batch) time.Duration {
		p := lt.Model(4, 1)
		p.Drafts = plan.DraftPolicy{Chain: chain, BlockQueries: 4, PassRequests: plan.PassRequestsVerifying}
		l := p.Layers[0]
		l.DraftPart = part
		p.DraftLayers = []plan.LoweredLayer{l}
		c, err := New(inputsFor(t, p))
		if err != nil {
			t.Fatal(err)
		}
		return c.StepTime(b).PerResource[kernel.ResourceSM] + c.StepTime(b).PerResource[kernel.ResourceHBM]
	}
	verify := kernel.Batch{DecodeThreshold: 4}
	for i := 0; i < 64; i++ {
		verify.Reqs = append(verify.Reqs, kernel.ReqShape{Scheduled: 4, Computed: 5000, PromptLen: 4000})
	}
	prefill := kernel.Batch{Reqs: []kernel.ReqShape{{Scheduled: 4000, Computed: 0, PromptLen: 9000}}, DecodeThreshold: 4}
	ctx, block, seq := price(plan.DraftContext, 3, prefill), price(plan.DraftBlock, 3, prefill), price(plan.DraftSequential, 3, prefill)
	if ctx <= block || block != seq {
		t.Fatalf("a prefill step: context %v, block %v, sequential %v", ctx, block, seq)
	}
	if b, s := price(plan.DraftBlock, 3, verify), price(plan.DraftSequential, 3, verify); b == s {
		t.Fatalf("a verify step: the block and the sequential head both cost %v", b)
	}
	for part, longer := range map[plan.DraftPart]bool{plan.DraftContext: false, plan.DraftBlock: false, plan.DraftSequential: true} {
		if a, b := price(part, 2, verify), price(part, 4, verify); (b > a) != longer || !longer && a != b {
			t.Fatalf("part %q: %v at two drafts, %v at four", part, a, b)
		}
	}
}
