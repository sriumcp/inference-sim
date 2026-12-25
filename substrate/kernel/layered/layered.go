// Original to blis. EXPERIMENTAL (substrate/registry/experiments/invariance/DESIGN_R4.md §1, §2,
// §3, §5, §6, D4). Reworked after the W2 independent review
// (substrate/registry/experiments/invariance/reviews/W2_REVIEW.md, findings 2-15, 18, 25).

// Package layered is the layered step-pricing core: a second implementation of the
// kernel.Kernel contract's step pricing, selected by a deployment's pricing block
// (deployment.PricingLayered, D4) and otherwise never constructed. Today's core
// (substrate/kernel) and its coefficients are untouched (R10); substrate/kernel wraps this core
// with today's core for every method that is not step time (DESIGN_R4 §5).
//
// It consumes what today's core consumes: the engine's lowering (plan.PoolPlan, Layer 6), the
// batch (kernel.Batch, its steady decoders as exact totals and bounds) and the catalog's chip
// and fabric. It emits the full kernel.StepEstimate. The plan's structure drives the walk: its
// pipeline stages (Plan.Stages, each layer's Stage), its model layers (the segments: every
// primitive of one layer, so its streams overlap), its micro-batches (Plan.Microbatch), its
// drafter's passes over Plan.DraftLayers, its launch changes (Plan.Launches) and its graph
// policy applied to each step (Plan.Graphs). A structure the operators cannot price is refused,
// naming Layer 5; nothing is skipped. For each problem a layer runs,
//
//	L5 op.Lowerer        the layer and the step -> problems, each naming its kernel_impls row
//	L4 dispatch.Chooser  row, problem, the step's launch -> a kernel instance (argmin through Env)
//	L2 facts.Source      the row's full identity and the instance -> compiled facts
//	L3 motif.Coster      instance, shape, load, facts, chip and fabric -> work vector
//	L3 motif.Pricer      work, θ -> seconds (recording the θ terms read, for Trust)
//	L1 theta             θ, from the registry's coefficients/layered namespace
//
// and the composer (compose) sums the stages of the device chain, overlapped step-wide by the
// host channel where the plan's launches run ahead.
//
// Speed (DESIGN_R4 §6): a step's token-count prices are a pure function of op.Counts, so they
// are memoized per Counts in a table every clone and data-parallel rank shares; a steady run hits
// a one-entry memo without hashing. Context problems (attention) are priced every step from the
// totals, never from a per-request walk, with their dispatch choice memoized by its complete key.
// StepEstimateInto allocates nothing on a memo hit.
package layered

import (
	"encoding/binary"
	"fmt"
	"math"
	"slices"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/contracts/kernel"
	"github.com/inference-sim/inference-sim/substrate/contracts/spec/coefficient"
	"github.com/inference-sim/inference-sim/substrate/contracts/spec/deployment"
	"github.com/inference-sim/inference-sim/substrate/contracts/spec/hardware"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/compose"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/dispatch"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/facts"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/memo"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/op"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/theta"
)

// Layers are the implementations of Layers 2-5 for one deployment. Workstream W4 supplies them
// (shared libraries under this package's dispatch subpackages, an engine's own kernels under
// engines/<e>/kernels).
type Layers struct {
	Facts    facts.Source     // L2
	Costs    motif.Coster     // L3
	Prices   motif.Pricer     // L3
	Dispatch dispatch.Chooser // L4
	Ops      op.Lowerer       // L5
	// Surfaces are measured per-kernel corrections (DESIGN_R4 §2.7.2); nil, the default, is none.
	Surfaces motif.Surfaces
	// Grids are the declared interpolation grids of context problem kinds, along Load.Context
	// (DESIGN_R4 §2.7.3): a kind with a grid reads only Load.Context of its load. Nil, the default,
	// prices every context problem exactly.
	Grids map[dispatch.ProblemKind]*memo.Grid
}

// Inputs are what the layered core is built from.
type Inputs struct {
	// Plan is the engine's lowering of the pool (Layer 6).
	Plan *plan.PoolPlan
	// Chip and Fabric are the catalog's; Fabric is nil on one node (Layer 1).
	Chip   *hardware.Chip
	Fabric *hardware.Fabric
	// Theta are the coefficient sets of the registry's layered namespace (load.Data.LayeredSets).
	Theta []*coefficient.Set
	// Options are the library options the plan resolved, as bits Layer 4 assigns (dispatch.Ctx).
	Options uint64
	Layers  Layers
}

// MissingLayerError is the refusal of a deployment that selects the layered core without a
// layer it needs.
type MissingLayerError struct {
	Layer int    // 1-6
	What  string // the interface or input
}

func (e *MissingLayerError) Error() string {
	return fmt.Sprintf("the layered pricing core (pricing: {core: %s}) has no layer %d (%s) for this deployment; "+
		"it does not fall back to the standard core", deployment.PricingLayered, e.Layer, e.What)
}

// segment is one model layer of a stage: the plan entries (indices into shared.entries) that run
// it, every primitive of it.
type segment struct {
	stage   int
	entries []int32
	context []int32 // the entries with context problems
	class   []int32 // each one's context class, dense from 0 (op.Lowerer.ContextClass)
}

// shared is what every clone of a core reads; its memos are safe for concurrent use and fill
// with pure functions of their keys only.
type shared struct {
	in       Inputs
	theta    *theta.Theta
	entries  []*plan.LoweredLayer // Plan.Layers, then Plan.DraftLayers
	target   []segment
	draft    []segment // run on the last stage, once per drafter pass
	rows     []facts.Row
	surfaces []motif.Surface // by RowID; nil where none
	grids    [dispatch.NumProblemKinds]*memo.Grid
	handles  op.Feature
	bounds   []kernel.DecodeBound
	boundsOK bool
	hostChan compose.Channel
	width    int // the uniform decode width: 1 + the chain's drafts
	classes  int // the context classes

	steps   memo.Shared[op.Counts, *tokens]
	choices memo.Shared[choiceKey, choiceVal]
	gridAt  memo.Shared[gridKey, priced]
}

// choiceKey is the complete key of a dispatch choice: the row (interned), the problem and the
// step's context.
type choiceKey struct {
	row  facts.RowID
	desc dispatch.ProblemDesc
	ctx  dispatch.Ctx
}

// choiceVal is a choice and its instance's compiled facts.
type choiceVal struct {
	inst  facts.Instance
	facts facts.KernelFacts
}

// gridKey is a context problem priced at one grid point of its kind.
type gridKey struct {
	choiceKey
	at int64
}

// priced is one problem's price as composer terms, and what it read.
type priced struct {
	device, host float64
	sm           float64 // the launches' SM holds (motif.Priced.SM)
	hostChan     uint8   // motif.HostStep, HostUpdate or HostSerial
	res, class   uint8
	used         theta.Mask
	surface      kernel.Trust // the surface's trust where one applied
}

// tokens are a step's token-count terms, a pure function of op.Counts: the program's terms of
// every segment the step runs, in order, and the segments themselves.
type tokens struct {
	sums  compose.Sums
	segs  []stepSeg
	used  theta.Mask
	trust kernel.Trust // the worst surface trust among the terms
	// blocks are the step's runs of segments of one stage, in order, each with its segments
	// grouped by what a step adds to them (groupSegments).
	blocks []segBlock
}

// segBlock is a run of consecutive segments of one stage.
type segBlock struct {
	stage  int
	groups []segGroup
}

// segGroup is n segments of a block that cost the same in every step: the same token-count lane
// sums, pass and micro-batches, and the same context classes in the same order (a class's terms
// are its entries' terms, op.Lowerer.ContextClass). rep is the first of them.
type segGroup struct {
	rep int
	n   float64
}

// groupSegments fills tk.blocks: a step then composes each group once, scaled by its count, so
// its work grows with the plan's distinct segments, not its layers.
func (tk *tokens) groupSegments() {
	type key struct {
		pass, micros int
		lanes        [compose.MaxLanes]uint64
		used         uint16
		sm           uint64
		classes      string
	}
	var at map[key]int
	for i := range tk.segs {
		ss := &tk.segs[i]
		if i == 0 || tk.segs[i-1].seg.stage != ss.seg.stage {
			tk.blocks = append(tk.blocks, segBlock{stage: ss.seg.stage})
			at = map[key]int{}
		}
		b := &tk.blocks[len(tk.blocks)-1]
		g := &tk.sums.Segs[i]
		k := key{pass: ss.pass, micros: ss.micros, used: g.Used, sm: math.Float64bits(g.SM)}
		for l := range g.Lanes {
			k.lanes[l] = math.Float64bits(g.Lanes[l])
		}
		cl := make([]byte, 0, 8*len(ss.seg.class))
		for _, x := range ss.seg.class {
			cl = binary.LittleEndian.AppendUint64(cl, uint64(x))
		}
		k.classes = string(cl)
		if j, ok := at[k]; ok {
			b.groups[j].n++
			continue
		}
		at[k] = len(b.groups)
		b.groups = append(b.groups, segGroup{rep: i, n: 1})
	}
}

// stepSeg is one segment as a step runs it.
type stepSeg struct {
	seg          *segment
	pass, micros int
}

// New builds the layered core, refusing the first missing or inconsistent input from the lowest
// layer the pricing path needs upward.
func New(in Inputs) (*Core, error) {
	switch {
	case in.Plan == nil:
		return nil, &MissingLayerError{6, "the engine's lowering, plan.PoolPlan"}
	case in.Chip == nil:
		return nil, &MissingLayerError{1, "the catalog chip"}
	case in.Layers.Facts == nil:
		return nil, &MissingLayerError{2, "compiled facts, facts.Source"}
	case in.Layers.Costs == nil:
		return nil, &MissingLayerError{3, "kernel cost, motif.Coster"}
	case in.Layers.Prices == nil:
		return nil, &MissingLayerError{3, "kernel price, motif.Pricer"}
	case in.Layers.Dispatch == nil:
		return nil, &MissingLayerError{4, "within-backend dispatch, dispatch.Chooser"}
	case in.Layers.Ops == nil:
		return nil, &MissingLayerError{5, "operators, op.Lowerer"}
	}
	th, err := theta.Resolve(in.Theta, theta.Target{Chip: in.Chip, Fabric: in.Fabric})
	if err != nil {
		return nil, err
	}
	s := &shared{in: in, theta: th, rows: in.Layers.Ops.Rows(), handles: in.Layers.Ops.Handles(), hostChan: compose.Host,
		width: 1 + max(in.Plan.Drafts.Chain, 0)}
	if in.Plan.Host.BlockingLaunch {
		s.hostChan = compose.Serial
	}
	if err := s.plan(); err != nil {
		return nil, err
	}
	s.surfaces = make([]motif.Surface, len(s.rows))
	for i, r := range s.rows {
		if err := r.Validate(); err != nil {
			return nil, err
		}
		if in.Layers.Surfaces != nil {
			if sf, ok := in.Layers.Surfaces.Surface(motif.SurfaceKey{Row: r, Hardware: in.Chip.Name}); ok {
				s.surfaces[i] = sf
			}
		}
	}
	for k, g := range in.Layers.Grids {
		if k >= dispatch.NumProblemKinds {
			return nil, fmt.Errorf("layer 5 (operators): a grid for problem kind %d, which is no kind", k)
		}
		s.grids[k] = g
	}
	s.bounds, s.boundsOK = in.Layers.Ops.DecodeBounds()
	if !s.boundsOK {
		// Fast by construction (DESIGN_R4 §2.9): every operator prices decoders from their
		// sufficient statistics, so operators that cannot are a design violation, refused here,
		// never a per-request fallback.
		return nil, &MissingLayerError{5, "operators that price decoders from their totals (op.Lowerer.DecodeBounds declared it cannot)"}
	}
	dense := map[int]int32{}
	for _, segs := range [][]segment{s.target, s.draft} {
		for i := range segs {
			for _, e := range segs[i].entries {
				cl := in.Layers.Ops.ContextClass(s.entries[e])
				if cl < 0 {
					continue
				}
				d, ok := dense[cl]
				if !ok {
					d = int32(len(dense))
					dense[cl] = d
				}
				segs[i].context = append(segs[i].context, e)
				segs[i].class = append(segs[i].class, d)
			}
		}
	}
	s.classes = len(dense)
	return &Core{shared: s}, nil
}

// plan reads the plan's structure: every entry identified, the stages consistent with
// Plan.Stages, the segments grouped by model layer, and every feature the plan uses handled.
func (s *shared) plan() error {
	p := s.in.Plan
	// The layered core's forward (Plan.Forward) when the engine lowers one; else the plan's
	// lowered layers (the stand-in tests' form).
	target := p.Layers
	if len(p.Forward) > 0 {
		target = p.Forward
	}
	for i := range target {
		s.entries = append(s.entries, &target[i])
	}
	for i := range p.DraftLayers {
		s.entries = append(s.entries, &p.DraftLayers[i])
	}
	for _, l := range s.entries {
		if l.KernelImpl.CodeHash == "" {
			return fmt.Errorf("layer 6 (engine lowering): plan layer %d (%s) names kernel %s %s with no code hash; "+
				"the layered core keys every fact by the kernel's identity and refuses an unidentified build",
				l.Layer, l.Primitive, l.KernelImpl.Library, l.KernelImpl.Variant)
		}
	}
	stage := 0
	for _, l := range target {
		want := 0
		if len(p.Stages) > 0 {
			want = -1
			for j, sp := range p.Stages {
				if l.Layer >= sp.Start && l.Layer < sp.End {
					want = j
				}
			}
		}
		if l.Stage != want || l.Stage < stage {
			return fmt.Errorf("layer 6 (engine lowering): plan layer %d (%s) runs on stage %d, but Plan.Stages puts it on %d "+
				"(or the stages are out of pipeline order)", l.Layer, l.Primitive, l.Stage, want)
		}
		stage = l.Stage
	}
	s.target = segmentsOf(s.entries[:len(target)], 0, -1)
	s.draft = segmentsOf(s.entries[len(target):], int32(len(target)), stage)
	var uses op.Feature
	if len(p.DraftLayers) > 0 || p.Drafts.Chain > 0 || p.Drafts.TreeTopK > 0 {
		uses |= op.FeatureDrafts
	}
	if p.Microbatch {
		uses |= op.FeatureMicrobatch
	}
	if len(p.Launches) > 0 {
		uses |= op.FeatureLaunches
	}
	return s.need(uses, "the plan")
}

// segmentsOf groups entries (indices from base) by model layer and, within one, by overlap region
// (an entry with Join opens the layer's next region: its streams joined before it), in order of
// first appearance.
// A stage of -1 is each entry's own; any other puts every segment on that stage (the drafter
// runs on the last).
func segmentsOf(entries []*plan.LoweredLayer, base int32, last int) []segment {
	var segs []segment
	at := map[[3]int]int{}
	region := map[[2]int]int{} // a layer's overlap regions: Plan entries with Join open the next
	for i, l := range entries {
		st := l.Stage
		if last >= 0 {
			st = last
		}
		if l.Join {
			region[[2]int{st, l.Layer}]++
		}
		k := [3]int{st, l.Layer, region[[2]int{st, l.Layer}]}
		j, ok := at[k]
		if !ok {
			j = len(segs)
			at[k] = j
			segs = append(segs, segment{stage: st})
		}
		segs[j].entries = append(segs[j].entries, base+int32(i))
	}
	return segs
}

var featureNames = []struct {
	f    op.Feature
	what string
}{
	{op.FeatureDrafts, "the drafter's passes (Plan.Drafts, Plan.DraftLayers; Batch.DraftPaddedTokens, SkipDrafts)"},
	{op.FeatureMicrobatch, "micro-batching (Plan.Microbatch)"},
	{op.FeatureLaunches, "the fused kernels' launch changes (Plan.Launches)"},
	{op.FeatureTail, "the trimmed tail (Batch.TailFrom, TailPadTokens)"},
	{op.FeatureGroupTokens, "the data-parallel expert group (Batch.GroupTokens)"},
	{op.FeatureExpertLoad, "the drawn expert load (Batch.ExpertRankTokens)"},
}

// need refuses the first feature of uses the operators do not handle.
func (s *shared) need(uses op.Feature, by string) error {
	for _, f := range featureNames {
		if uses&f.f != 0 && s.handles&f.f == 0 {
			return &MissingLayerError{5, "operators for " + f.what + ", which " + by + " uses"}
		}
	}
	return nil
}

// Core is the layered core for one pool. It owns scratch, so one pricer uses it at a time;
// Clone gives another that shares the plan, θ, the layers and every memo table.
type Core struct {
	*shared
	prog     compose.Program
	comp     compose.Composer
	problems []op.Problem
	shape    op.Shape
	bounded  []int64
	prefill  []kernel.ReqShape
	env      motif.Env
	ctx      dispatch.Ctx
	last     memo.Last[op.Counts, *tokens]
	// shapeful are the context problems that read no Load, priced in recent steps
	// (shapefulPrice); keyed the classes' priced terms by context key (keyedTerms). Both are
	// direct-mapped (memo.Direct): a miss prices into the slot it takes, allocating nothing.
	shapeful    *memo.Direct[choiceKey, priced]
	countPrices *memo.Direct[choiceKey, priced]
	keyed       *memo.Direct[keyedKey, keyedVal]
	slots       []slot
	slot        int
	used        theta.Mask
	surface     kernel.Trust
	q           dispatch.Query
	ev          env
	pair        [2]compose.Term
	works       []motif.Work
	view        theta.View
	seen        []seen
	// gen numbers the steps; classSlots and ctxTerms hold this step's context terms by class.
	gen        uint64
	classSlots []classSlot
	ctxTerms   []compose.Term
	// drafts is the step's drafting requests as one-row decoders after the step (the drafter's
	// passes past one over the scheduled tokens read them); target keeps the target's Decodes,
	// Prefill and Verifies (targetShape) while a drafter pass reads drafts.
	drafts      kernel.DecodeTotals
	targetShape op.Shape
	work        Work
}

// Work counts what a core has done since it was made (a clone starts at zero): the units of
// per-step pricing work, so a test can state that a steady step's work does not depend on the
// batch (DESIGN_R4 §2.9, rule 4) without timing it. The counters are read by nothing on the
// price path.
type Work struct {
	Steps int64 // steps priced
	// TokenBuilds are token-count terms built (a memo miss on both the last and the shared table).
	TokenBuilds int64
	// ContextVisits are the (segment group, context entry, micro-batch) visits of a step's context
	// pass; ContextReplays those answered by an earlier visit of the same class this step.
	ContextVisits, ContextReplays int64
	// ContextLowered are Ops.Context calls (a class's context problems lowered) and
	// ContextProblems the problems they returned.
	ContextLowered, ContextProblems int64
	// ProblemsPriced are context problems priced (not found among the step's earlier ones),
	// BoundedSummed the buckets those problems carried (the bucket evaluations).
	ProblemsPriced, BoundedSummed int64
	// TermsAdded are the context terms added to the step's program.
	TermsAdded int64
}

// Work is the counters now.
func (c *Core) Work() Work { return c.work }

// slot is one context problem position's last dispatch choice: a steady run asks the same.
type slot struct {
	key choiceKey
	val choiceVal
	ok  bool
}

// Clone is a core sharing c's plan, θ, layers and memo tables, with its own scratch.
func (c *Core) Clone() *Core { return &Core{shared: c.shared} }

// DecodeBounds are the bounds the operators' context problems sum over decoders
// (kernel.DecodeTotaler): a caller states steady decoders as totals against them.
func (c *Core) DecodeBounds() ([]kernel.DecodeBound, bool) {
	return append([]kernel.DecodeBound(nil), c.bounds...), c.boundsOK
}

// Origins are the θ entries the core prices with, for the kernel's Provenance (a new slice).
func (c *Core) Origins() []kernel.CoefficientOrigin { return c.theta.Origins() }

// StepTime prices one forward pass over b (DESIGN_R4 §2). A layer that cannot answer is a defect
// of the layers construction accepted, so it panics naming the layer.
func (c *Core) StepTime(b kernel.Batch) kernel.StepEstimate {
	var e kernel.StepEstimate
	c.StepEstimateInto(b, &e)
	return e
}

// StepEstimateInto is StepTime writing into e and reusing its maps and stage slice: with the
// step's token-count prices memoized, it allocates nothing.
func (c *Core) StepEstimateInto(b kernel.Batch, e *kernel.StepEstimate) {
	c.read(b)
	c.work.Steps++
	tk := c.tokens()
	c.used, c.surface, c.slot = tk.used, tk.trust, 0
	c.prog.Reset()
	c.prog.AddTotals(&tk.sums)
	c.seen, c.ctxTerms = c.seen[:0], c.ctxTerms[:0]
	c.gen++
	stride := 1 // the micro-batches of the target's pass: the slots of one pass
	if len(tk.segs) > 0 {
		stride = max(tk.segs[0].micros, 1)
	}
	for bi := range tk.blocks {
		b := &tk.blocks[bi]
		if bi > 0 {
			c.prog.EndStage()
		}
		c.prog.AddStage(&tk.sums, b.stage)
		for _, g := range b.groups {
			ss := &tk.segs[g.rep]
			c.prog.AddSegmentLanes(&tk.sums, g.rep)
			c.passShape(ss.pass)
			for j, ent := range ss.seg.context {
				for m := 0; m < max(ss.micros, 1); m++ {
					c.shape.Pass, c.shape.Microbatch, c.shape.Microbatches = ss.pass, m, ss.micros
					c.context(c.entries[ent], int(ss.seg.class[j]), stride, g.n)
				}
			}
			c.prog.EndSegmentTimes(g.n)
		}
	}
	c.passShape(0)
	c.shape.Pass, c.shape.Microbatch, c.shape.Microbatches = 0, 0, 0
	c.comp.EstimateInto(&c.prog, worse(c.theta.TrustOf(c.used), c.surface), e)
}

// read takes the step from b: its counts, its contexts (listed one-token decodes folded into the
// totals, exactly as the contract prices them), its launch and its environment.
func (c *Core) read(b kernel.Batch) {
	if !c.boundsOK && b.Decodes.Count > 0 {
		panic(fmt.Errorf("layer 5 (operators): the batch states decoders as totals, but the operators declared they cannot price them so (DecodeBounds)"))
	}
	var uses op.Feature
	if b.TailFrom > 0 || b.TailPadTokens > 0 {
		uses |= op.FeatureTail
	}
	if b.GroupTokens > 0 || b.GroupAlikeTokens > 0 {
		uses |= op.FeatureGroupTokens
	}
	if b.ExpertRankTokens > 0 {
		uses |= op.FeatureExpertLoad
	}
	if b.DraftPaddedTokens > 0 || b.SkipDrafts {
		uses |= op.FeatureDrafts
	}
	if err := c.need(uses, "this batch"); err != nil {
		panic(err)
	}
	n := len(c.bounds)
	c.bounded = append(c.bounded[:0], b.Decodes.Bounded...)
	for len(c.bounded) < n {
		c.bounded = append(c.bounded, 0)
	}
	d := kernel.DecodeTotals{Count: b.Decodes.Count, Context: b.Decodes.Context, Longest: b.Decodes.Longest, Bounded: c.bounded}
	// Verifies stated by width totals (kernel.DecodeTotals.Width above one) are priced as the same
	// requests listed would be: as wide rows (op.Shape.Verifies), never folded into the one-token
	// decoders.
	var v kernel.DecodeTotals
	if w := b.Decodes.RowWidth(); w > 1 {
		v = kernel.DecodeTotals{Count: d.Count, Context: d.Context, Longest: d.Longest, Width: w}
		clear(c.bounded)
		d = kernel.DecodeTotals{Bounded: c.bounded}
	}
	c.prefill = c.prefill[:0]
	tokens := b.Decodes.Count * b.Decodes.RowWidth()
	tail := tokens
	for _, r := range b.Reqs {
		tokens += r.Scheduled
		if r.TailRows > 0 {
			tail += r.TailRows
		} else {
			tail += r.Scheduled
		}
		if c.boundsOK && r.Scheduled == 1 && r.Computed >= r.PromptLen && r.CachedTokens == 0 && r.TailRows == 0 {
			d.Add(r.Computed+1, c.bounds)
		} else {
			c.prefill = append(c.prefill, r)
		}
	}
	if b.TailFrom == 0 {
		tail = 0
	}
	c.readDrafts(b)
	padded := tokens + b.PadTokens
	sms := b.SMBudget
	if sms <= 0 {
		sms = c.in.Chip.SMCount
	}
	c.shape = op.Shape{
		Counts: op.Counts{Tokens: tokens, Padded: padded, Requests: len(b.Reqs) + b.Decodes.Count,
			PadTokens: b.PadTokens, GroupTokens: b.GroupTokens, GroupAlikeTokens: b.GroupAlikeTokens, ExpertRankTokens: b.ExpertRankTokens,
			DraftPaddedTokens: b.DraftPaddedTokens, SkipDrafts: b.SkipDrafts, DraftRequests: c.drafts.Count, SampledRows: c.sampledRows(b),
			TailFrom: b.TailFrom, TailTokens: tail, TailPadTokens: b.TailPadTokens, SMBudget: b.SMBudget,
			Launch: c.launchOf(b, padded), LaunchDelta: c.launchDelta(padded)},
		DecodeThreshold: b.DecodeThreshold, Decodes: d, Prefill: c.prefill, Verifies: v,
	}
	c.env = motif.Env{Chip: c.in.Chip, Fabric: c.in.Fabric, SMs: sms}
	c.ctx = dispatch.Ctx{Launch: c.shape.Launch, SMs: int32(sms), Options: c.in.Options}
	c.targetShape = c.shape
}

// readDrafts sets c.drafts to the requests the drafter's passes run for, one row each at its
// context after the step (the standard core's priceDraft, substrate/kernel/draft.go): the
// decoders stated by totals through their drafter's pass (DecodeTotals.Draft), and each listed
// request with context, unless the plan says only sampling requests draft
// (plan.PassRequestsSampling) and its prompt is unfinished.
func (c *Core) readDrafts(b kernel.Batch) {
	c.drafts = kernel.DecodeTotals{}
	if !c.in.Plan.Drafts.Enabled() {
		return
	}
	if d := b.Decodes.Draft; d != nil {
		c.drafts = kernel.DecodeTotals{Count: d.Count, Context: d.Context, Longest: d.Longest}
	} else if b.Decodes.Count > 0 {
		c.drafts = kernel.DecodeTotals{Count: b.Decodes.Count, Context: b.Decodes.Context + int64(b.Decodes.Count), Longest: b.Decodes.Longest + 1}
	}
	all := c.in.Plan.Drafts.PassRequests == plan.PassRequestsAll
	for _, r := range b.Reqs {
		ctx := r.Computed + r.Scheduled
		if ctx <= 0 || (!all && r.PromptLen > 0 && ctx < r.PromptLen) {
			continue
		}
		c.drafts.Add(ctx+1, nil)
	}
}

// sampledRows is the rows the target's head samples under speculation: every row of a verify (the
// verifies stated by width totals, and each listed request scheduling more than one row on a finished
// prompt), one row for every other request; 0 when the plan does not speculate.
func (c *Core) sampledRows(b kernel.Batch) int {
	if !c.in.Plan.Drafts.Enabled() {
		return 0
	}
	n := b.Decodes.Count * b.Decodes.RowWidth()
	for _, r := range b.Reqs {
		if r.Scheduled > 1 && r.PromptLen > 0 && r.Computed >= r.PromptLen {
			n += r.Scheduled
		} else {
			n++
		}
	}
	return n
}

// passShape sets the context shape a pass reads: the target's for the target (pass 0) and for a
// drafter's first pass over the scheduled tokens (plan.FirstPassScheduled), else the drafting
// requests as one-row decoders (c.drafts).
func (c *Core) passShape(pass int) {
	if pass == 0 || pass == 1 && c.in.Plan.Drafts.FirstPassRows == plan.FirstPassScheduled {
		c.shape.Decodes, c.shape.Prefill, c.shape.Verifies = c.targetShape.Decodes, c.targetShape.Prefill, c.targetShape.Verifies
		c.shape.Requests = c.targetShape.Requests
		return
	}
	c.shape.Decodes, c.shape.Prefill, c.shape.Verifies = c.drafts, nil, kernel.DecodeTotals{}
	c.shape.Requests = c.drafts.Count
}

// launchOf is how the plan's graph policy launches a step of b (plan.GraphPolicy): a uniform
// decode step (every request scheduling the uniform width, or, under adaptive verification,
// every request a decode within it; an empty step runs the decode loop) takes Decode, any other
// Other, and a step padded past the capture ceiling runs eagerly.
func (c *Core) launchOf(b kernel.Batch, padded int) plan.Launch {
	g := &c.in.Plan.Graphs
	l, ceiling := g.Other, int(g.Ceiling)
	if c.uniform(b) {
		l = g.Decode
		if n := len(g.Buckets); n > 0 && g.Mode == plan.GraphByBatch { // captured by requests, each verifying the decode width
			ceiling = max(ceiling, slices.Max(g.Buckets)*c.width)
		}
	}
	if l != plan.LaunchEager && padded > ceiling {
		return plan.LaunchEager
	}
	return l
}

func (c *Core) uniform(b kernel.Batch) bool {
	if b.Requests() == 0 || b.UniformDecode(c.width) {
		return true
	}
	if !c.in.Plan.Drafts.Adaptive {
		return false
	}
	for _, r := range b.Reqs {
		if r.Computed < r.PromptLen || r.Scheduled < 1 || r.Scheduled > c.width {
			return false
		}
	}
	return true
}

// launchDelta is the per-layer launch change the plan's fused kernels make at padded tokens.
func (c *Core) launchDelta(padded int) int {
	for _, lc := range c.in.Plan.Launches {
		if padded >= int(lc.FromTokens) && padded <= int(lc.ToTokens) {
			return lc.PerLayer
		}
	}
	return 0
}

// tokens is the step's token-count terms: remembered from the last step, else from the shared
// table, else built.
func (c *Core) tokens() *tokens {
	if tk, ok := c.last.Get(c.shape.Counts); ok {
		return tk
	}
	tk, err := c.steps.Get(c.shape.Counts, c.buildTokens)
	if err != nil {
		panic(err)
	}
	c.last.Put(c.shape.Counts, tk)
	return tk
}

// buildTokens lowers and prices every token-count problem of a step of counts cc.
func (c *Core) buildTokens(cc op.Counts) (*tokens, error) {
	passes, micros := c.in.Layers.Ops.Passes(&cc)
	if passes > 0 && c.handles&op.FeatureDrafts == 0 || passes > 0 && len(c.draft) == 0 {
		return nil, fmt.Errorf("layer 5 (operators): %d drafter passes for a plan with no drafter layers", passes)
	}
	if micros > 1 && !c.in.Plan.Microbatch {
		return nil, fmt.Errorf("layer 5 (operators): %d micro-batches for a plan that does not micro-batch", micros)
	}
	c.work.TokenBuilds++
	tk := &tokens{}
	var probs []op.Problem
	add := func(seg *segment, pass, micros int) error {
		at := len(tk.segs)
		tk.sums.Open(at, seg.stage)
		for _, ent := range seg.entries {
			l := c.entries[ent]
			for m := 0; m < max(micros, 1); m++ {
				k := cc
				k.Pass, k.Microbatch, k.Microbatches = pass, m, micros
				var err error
				if probs, err = c.in.Layers.Ops.Counts(l, &k, probs[:0]); err != nil {
					return fmt.Errorf("layer 5 (operators): plan layer %d (%s): %w", l.Layer, l.Primitive, err)
				}
				for _, p := range probs {
					pr, err := c.countPrice(&p)
					if err != nil {
						return fmt.Errorf("plan layer %d (%s): %w", l.Layer, l.Primitive, err)
					}
					for _, t := range c.terms(&p, &pr) {
						tk.sums.Add(at, seg.stage, t)
					}
					tk.used |= pr.used
					tk.trust = worse(tk.trust, pr.surface)
				}
			}
		}
		tk.segs = append(tk.segs, stepSeg{seg: seg, pass: pass, micros: micros})
		return nil
	}
	for i := range c.target {
		if err := add(&c.target[i], 0, micros); err != nil {
			return nil, err
		}
	}
	for p := 1; p <= passes; p++ {
		for i := range c.draft {
			if err := add(&c.draft[i], p, 1); err != nil {
				return nil, err
			}
		}
	}
	tk.groupSegments()
	return tk, nil
}

// classSlot is where a context class's terms for one pass and micro-batch are this step.
type classSlot struct {
	gen    uint64
	lo, hi int32
}

// context adds the context problems of plan entry l, of context class class, to the program:
// lowered and priced once a step for the class (and pass and micro-batch), the terms replayed for
// every other layer of the class (memos on). stride is the most micro-batches a pass runs.
func (c *Core) context(l *plan.LoweredLayer, class, stride int, n float64) {
	var slot *classSlot
	c.work.ContextVisits++
	if memo.On {
		at := (c.shape.Pass*stride+c.shape.Microbatch)*c.classes + class
		for len(c.classSlots) <= at {
			c.classSlots = append(c.classSlots, classSlot{})
		}
		slot = &c.classSlots[at]
		if slot.gen == c.gen {
			c.work.ContextReplays++
			for _, t := range c.ctxTerms[slot.lo:slot.hi] {
				c.prog.AddTimes(t, n)
				c.work.TermsAdded++
			}
			return
		}
		slot.gen, slot.lo = c.gen, int32(len(c.ctxTerms))
		if kr, ok := c.in.Layers.Ops.(op.ContextKeyer); ok {
			if key, ok := kr.ContextKey(l, &c.shape); ok {
				c.keyedTerms(l, keyedKey{class: class, pass: c.shape.Pass, micro: c.shape.Microbatch, key: key, ctx: c.ctx}, slot, n)
				return
			}
		}
	}
	var err error
	c.problems, err = c.in.Layers.Ops.Context(l, &c.shape, c.problems[:0])
	if err != nil {
		panic(fmt.Errorf("layer 5 (operators): plan layer %d (%s): %w", l.Layer, l.Primitive, err))
	}
	c.work.ContextLowered++
	c.work.ContextProblems += int64(len(c.problems))
	for i := range c.problems {
		p := &c.problems[i]
		pr, ok := c.again(p)
		if !ok {
			if pr, err = c.priceContext(p); err != nil {
				panic(fmt.Errorf("plan layer %d (%s): %w", l.Layer, l.Primitive, err))
			}
			if memo.On {
				c.seen = append(c.seen, seen{p: *p, pr: pr})
			}
		}
		for _, t := range c.terms(p, &pr) {
			c.prog.AddTimes(t, n)
			c.work.TermsAdded++
			if slot != nil {
				c.ctxTerms = append(c.ctxTerms, t)
			}
		}
		c.used |= pr.used
		c.surface = worse(c.surface, pr.surface)
	}
	if slot != nil {
		slot.hi = int32(len(c.ctxTerms))
	}
}

// keyedMax bounds the keyed classes one pricer remembers across steps.
const keyedMax = 256

type keyedKey struct {
	class, pass, micro int
	key                op.ContextKey
	ctx                dispatch.Ctx
}

type keyedVal struct {
	terms   []compose.Term // the slot's own: a miss rewrites them in place
	used    theta.Mask
	surface kernel.Trust
}

// keyedTerms adds the terms of a class whose operator keys what its context problems read
// (op.ContextKeyer): remembered from an earlier step with the same key, else lowered and priced
// here and remembered (at most keyedMax keys per pricer, the table emptied when full). Exact: the
// key fixes the problems, and a problem's price is a pure function of it and the step context.
func (c *Core) keyedTerms(l *plan.LoweredLayer, k keyedKey, slot *classSlot, n float64) {
	if c.keyed == nil {
		c.keyed = memo.NewDirect[keyedKey, keyedVal](keyedMax)
	}
	v, ok := c.keyed.Get(k)
	if !ok {
		c.keyed.Invalidate(k)
		vp := c.keyed.Slot(k)
		vp.terms, vp.used, vp.surface = vp.terms[:0], 0, kernel.Trust{}
		var err error
		c.problems, err = c.in.Layers.Ops.Context(l, &c.shape, c.problems[:0])
		if err != nil {
			panic(fmt.Errorf("layer 5 (operators): plan layer %d (%s): %w", l.Layer, l.Primitive, err))
		}
		c.work.ContextLowered++
		c.work.ContextProblems += int64(len(c.problems))
		for i := range c.problems {
			p := &c.problems[i]
			pr, ok := c.again(p)
			if !ok {
				if pr, err = c.priceContext(p); err != nil {
					panic(fmt.Errorf("plan layer %d (%s): %w", l.Layer, l.Primitive, err))
				}
				c.seen = append(c.seen, seen{p: *p, pr: pr})
			}
			vp.terms = append(vp.terms, c.terms(p, &pr)...)
			vp.used |= pr.used
			vp.surface = worse(vp.surface, pr.surface)
		}
		v = *vp
		c.keyed.Put(k, v)
	}
	for _, t := range v.terms {
		c.prog.AddTimes(t, n)
		c.work.TermsAdded++
	}
	c.ctxTerms = append(c.ctxTerms, v.terms...)
	slot.hi = int32(len(c.ctxTerms))
	c.used |= v.used
	c.surface = worse(c.surface, v.surface)
}

// seen is a context problem already priced this step, and its price.
type seen struct {
	p  op.Problem
	pr priced
}

// again is the price of a context problem this step has already priced: the same row, descriptor
// and load (the same totals: every layer's attention reads the step's), so the same price. It is
// exact, and forgotten at the end of the step (DESIGN_R4 §3: no attention memo across steps).
func (c *Core) again(p *op.Problem) (priced, bool) {
	for i := range c.seen {
		s := &c.seen[i]
		if s.p.Row == p.Row && s.p.Desc == p.Desc && sameLoad(&s.p.Load, &p.Load) {
			return s.pr, true
		}
	}
	return priced{}, false
}

func sameLoad(a, b *motif.Load) bool {
	if a.Context != b.Context || a.Longest != b.Longest || len(a.Bounded) != len(b.Bounded) {
		return false
	}
	if len(a.Bounded) > 0 && &a.Bounded[0] == &b.Bounded[0] {
		return true
	}
	for i := range a.Bounded {
		if a.Bounded[i] != b.Bounded[i] {
			return false
		}
	}
	return true
}

// terms is a problem's priced terms: its device share on its stream and, where it has one, its
// host share on the host channel (c.pair's storage; one problem at a time).
func (c *Core) terms(p *op.Problem, pr *priced) []compose.Term {
	if p.Stream >= compose.MaxLanes {
		panic(fmt.Errorf("layer 5 (operators): a problem on stream %d; streams 0-%d are the device's", p.Stream, compose.MaxLanes-1))
	}
	n := 0
	if pr.device > 0 || pr.host == 0 {
		c.pair[0] = compose.Term{Chan: compose.Device, Lane: p.Stream, Resource: pr.res, Class: pr.class, Price: pr.device, SM: pr.sm}
		n = 1
	}
	if pr.host > 0 {
		ch := c.hostChan
		switch pr.hostChan {
		case motif.HostUpdate:
			ch = compose.Update
		case motif.HostSerial:
			ch = compose.Serial
		}
		c.pair[n] = compose.Term{Chan: ch, Resource: hostRes, Class: hostClass, Price: pr.host}
		n++
	}
	return c.pair[:n]
}

var hostRes, hostClass = mustIndex(compose.ResourceIndex(kernel.ResourceHost)), mustIndex(compose.ClassIndex(kernel.ClassUncoveredHost))

func mustIndex(i uint8, err error) uint8 {
	if err != nil {
		panic(err)
	}
	return i
}

// priceContext is a context problem's price: exact, or interpolated on its kind's declared grid
// (memos on only; DESIGN_R4 §2.7.3).
func (c *Core) priceContext(p *op.Problem) (priced, error) {
	c.work.ProblemsPriced++
	c.work.BoundedSummed += int64(len(p.Load.Bounded))
	if memo.On && p.Load.Context == 0 && p.Load.Longest == 0 && len(p.Load.Bounded) == 0 {
		return c.shapefulPrice(p)
	}
	if g := c.grids[p.Desc.Kind]; g != nil && memo.On {
		if lo, hi, inside := g.Bracket(p.Load.Context); inside {
			at := func(x int64) (priced, error) {
				return c.gridAt.Get(gridKey{choiceKey{p.Row, p.Desc, c.ctx}, x}, func(gridKey) (priced, error) {
					q := *p
					q.Load = motif.Load{Context: x}
					return c.price(&q)
				})
			}
			a, err := at(lo)
			if err != nil {
				return priced{}, err
			}
			b, err := at(hi)
			if err != nil {
				return priced{}, err
			}
			a.device = memo.Lerp(p.Load.Context, lo, hi, a.device, b.device)
			a.host = memo.Lerp(p.Load.Context, lo, hi, a.host, b.host)
			a.sm = memo.Lerp(p.Load.Context, lo, hi, a.sm, b.sm)
			a.used |= b.used
			a.surface = worse(a.surface, b.surface)
			return a, nil
		}
	}
	return c.price(p)
}

// shapefulMax bounds the context problems one pricer remembers across steps.
const shapefulMax = 256

// shapefulPrice is the price of a context problem that reads none of the step's Load (its
// operator states every context figure it reads in the descriptor): a pure function of the row,
// descriptor and step context like any token-count problem, so it is remembered exactly across
// steps, in a table of at most shapefulMax entries per pricer (emptied when full), not a growing
// attention memo (DESIGN_R4 §3: a problem that reads Load is priced every step).
func (c *Core) shapefulPrice(p *op.Problem) (priced, error) {
	key := choiceKey{p.Row, p.Desc, c.ctx}
	if c.shapeful == nil {
		c.shapeful = memo.NewDirect[choiceKey, priced](shapefulMax)
	}
	if pr, ok := c.shapeful.Get(key); ok {
		return pr, nil
	}
	pr, err := c.price(p)
	if err != nil {
		return pr, err
	}
	c.shapeful.Put(key, pr)
	return pr, nil
}

// countMax bounds the token-count problems one pricer remembers across builds.
const countMax = 4096

// countPrice is a token-count problem's price, remembered exactly: layers of different kinds ask the
// same problems of a step, and steps of different counts share most of theirs (a prompt's last chunk
// changes the sampled rows, not the padded pass).
func (c *Core) countPrice(p *op.Problem) (priced, error) {
	if p.Load.Context != 0 || p.Load.Longest != 0 || len(p.Load.Bounded) != 0 {
		return c.price(p)
	}
	key := choiceKey{p.Row, p.Desc, c.ctx}
	if c.countPrices == nil {
		c.countPrices = memo.NewDirect[choiceKey, priced](countMax)
	}
	if pr, ok := c.countPrices.Get(key); ok {
		return pr, nil
	}
	pr, err := c.price(p)
	if err == nil {
		c.countPrices.Put(key, pr)
	}
	return pr, err
}

// price is one problem's price: dispatched (memoized by the complete key), costed, priced at θ,
// and corrected by its kernel's surface where the shape is inside the surface's hull.
func (c *Core) price(p *op.Problem) (priced, error) {
	if int(p.Row) < 0 || int(p.Row) >= len(c.rows) {
		return priced{}, fmt.Errorf("layer 5 (operators): a problem names row %d of %d", p.Row, len(c.rows))
	}
	ch, err := c.choose(p)
	if err != nil {
		return priced{}, err
	}
	return c.cost(p, ch.inst, ch.facts)
}

func (c *Core) cost(p *op.Problem, inst facts.Instance, f facts.KernelFacts) (priced, error) {
	var err error
	if mc, ok := c.in.Layers.Costs.(motif.MultiCoster); ok {
		c.works, err = mc.CostAll(inst, p.Desc.Shape, p.Load, f, &c.env, c.works[:0])
	} else {
		var w motif.Work
		w, err = c.in.Layers.Costs.Cost(inst, p.Desc.Shape, p.Load, f, &c.env)
		c.works = append(c.works[:0], w)
	}
	if err != nil {
		return priced{}, fmt.Errorf("layer 3 (cost): %w", err)
	}
	c.view = c.theta.Read()
	var out priced
	var res kernel.Resource
	var class kernel.Class
	var top float64
	launched := false
	for i := range c.works {
		w := &c.works[i]
		if *w == (motif.Work{}) {
			continue // no launch
		}
		pr := c.in.Layers.Prices.Price(*w, &c.env, &c.view)
		if out.host > 0 && pr.Host > 0 && pr.HostChannel != out.hostChan {
			return priced{}, fmt.Errorf("layer 3 (cost): one problem's launches put host work on two channels")
		}
		out.device += pr.Device
		out.sm += pr.SM
		if pr.Host > 0 {
			out.host += pr.Host
			out.hostChan = pr.HostChannel
		}
		if !launched || pr.Device > top {
			top, res, class, launched = pr.Device, pr.Resource, pr.Class, true
		}
	}
	if !launched { // no launch at all: nothing to report
		res, class = kernel.ResourceHost, kernel.ClassUncoveredHost
	}
	out.used = c.view.Used()
	if out.res, err = compose.ResourceIndex(res); err != nil {
		return priced{}, fmt.Errorf("layer 3 (price): %w", err)
	}
	if out.class, err = compose.ClassIndex(class); err != nil {
		return priced{}, fmt.Errorf("layer 3 (price): %w", err)
	}
	if sf := c.surfaces[p.Row]; sf != nil {
		if factor, inside := sf.Factor(p.Desc.Shape, p.Load); inside {
			if !(factor > 0) || math.IsInf(factor, 0) {
				return priced{}, fmt.Errorf("layer 3 (surface): kernel %s: factor %v", c.rows[p.Row], factor)
			}
			out.device *= factor
			out.sm *= factor
			out.surface = sf.Trust()
		}
	}
	return out, nil
}

// choose is a problem's dispatch choice and its facts: from its context slot when the step asks
// what the last step asked there, else from the shared table.
func (c *Core) choose(p *op.Problem) (choiceVal, error) {
	key := choiceKey{p.Row, p.Desc, c.ctx}
	for len(c.slots) <= c.slot {
		c.slots = append(c.slots, slot{})
	}
	s := &c.slots[c.slot]
	c.slot++
	if memo.On && s.ok && s.key == key {
		return s.val, nil
	}
	v, err := c.choices.Get(key, c.decide)
	if err != nil {
		return choiceVal{}, err
	}
	*s = slot{key: key, val: v, ok: true}
	return v, nil
}

// decide asks Layer 4, which may consult the candidates' facts and prices through env.
func (c *Core) decide(k choiceKey) (choiceVal, error) {
	c.q = dispatch.Query{Row: c.rows[k.row], Desc: k.desc, Ctx: k.ctx}
	c.ev = env{c: c, row: k.row}
	ch, err := c.in.Layers.Dispatch.Choose(&c.q, &c.ev)
	if err != nil {
		return choiceVal{}, fmt.Errorf("layer 4 (dispatch): %w", err)
	}
	f, err := c.ev.Facts(ch.Instance())
	if err != nil {
		return choiceVal{}, err
	}
	return choiceVal{inst: ch.Instance(), facts: f}, nil
}

// env is dispatch.Env for one query: a candidate's facts, and its price at θ over the query's
// problem (with no load: an argmin is over token-count shapes).
type env struct {
	c   *Core
	row facts.RowID
}

func (e *env) Facts(inst facts.Instance) (facts.KernelFacts, error) {
	return e.c.in.Layers.Facts.Facts(facts.KeyOf(e.c.rows[e.row], inst))
}

func (e *env) Price(inst facts.Instance) (motif.Priced, error) {
	f, err := e.Facts(inst)
	if err != nil {
		return motif.Priced{}, err
	}
	p := op.Problem{Row: e.row, Desc: e.c.q.Desc}
	pr, err := e.c.cost(&p, inst, f)
	if err != nil {
		return motif.Priced{}, err
	}
	return motif.Priced{Device: pr.device, Host: pr.host, SM: pr.sm, HostChannel: pr.hostChan, Resource: compose.Resources[pr.res], Class: compose.Classes[pr.class]}, nil
}

// worse is the less trusted of a and b (the higher rank; a on a tie).
func worse(a, b kernel.Trust) kernel.Trust {
	if b.Rank > a.Rank {
		return b
	}
	return a
}
