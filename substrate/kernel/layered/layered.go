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
// Speed (DESIGN_R4 §2.9, §6): a step's token-count prices are a pure function of op.Counts. A
// steady run hits a one-entry memo without hashing; a step of new counts (a prompt's chunk beside
// decodes, nearly always) is built from the plan's distinct entries, not its layers: each token
// class (op.TokenClasser) is lowered and priced once and each distinct segment summed once,
// into storage the core already owns. Context problems (attention) are priced every step from the
// totals, never from a per-request walk. Every table a core keeps is bounded, so its memory does
// not grow with the run, and StepEstimateInto allocates nothing once its scratch is warm.
package layered

import (
	"fmt"
	"math"
	"runtime"
	"slices"
	"time"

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
	part    plan.DraftPart // the pass of a parallel-block drafter that runs it
	stage   int
	layer   int
	entries []int32
	context []int32 // the entries with context problems
	class   []int32 // each one's context class, dense from 0 (op.Lowerer.ContextClass)
	token   []int32 // each entry's token class, dense from 0 (op.TokenClasser)
	// kind numbers the distinct segments, dense from 0: two of a kind have the same token classes
	// and the same context classes, in the same order, so they cost the same in every step.
	kind int32
}

// shared is what every clone of a core reads; its memos are safe for concurrent use and fill
// with pure functions of their keys only.
type shared struct {
	capability          int32 // the chip's compute capability, its major number
	in                  Inputs
	theta               *theta.Theta
	fork                float64              // the seconds of a layer's second device stream (theta.TFork)
	entries             []*plan.LoweredLayer // Plan.Layers, then Plan.DraftLayers
	target              []segment
	draft               []segment // run on the last stage, once per drafter pass
	rows                []facts.Row
	choosers            []dispatch.Chooser // each row's (dispatch.ForRow)
	surfaces            []motif.Surface    // by RowID; nil where none
	grids               [dispatch.NumProblemKinds]*memo.Grid
	handles             op.Feature
	bounds              []kernel.DecodeBound
	boundsOK            bool
	asksPrompt          bool // an entry runs only in steps with, or without, prompt tokens
	hostChan            compose.Channel
	firstPassIssue      float64 // IssuesFirstPass, in seconds
	width               int     // the uniform decode width: 1 + the chain's drafts
	classes             int     // the context classes
	tokenClasses, kinds int

	gridAt memo.Shared[gridKey, priced]
	// bounder is Layers.Prices where it bounds its prices (motif.BoundPricer), else nil.
	bounder motif.BoundPricer
}

// choiceKey is the complete key of a dispatch choice: the row (interned), the problem and the
// step's context.
type choiceKey struct {
	row  facts.RowID
	desc dispatch.ProblemDesc
	ctx  dispatch.Ctx
}

// hash is the key's slot hash (memo.Direct): over the fields a run varies.
func (k *choiceKey) hash() uint64 {
	s := &k.desc.Shape
	h := uint64(k.row)<<32 | uint64(k.desc.Kind)<<16 | uint64(len(k.ctx.Launch))
	for _, v := range [...]int64{s.M, s.N, s.K, s.Batch, s.Groups, int64(s.Flags), s.Coll.Bytes, s.Wide[0], s.HostFrames, s.HostViews, s.HostUnrecorded, s.Alike, s.AlikePicks, s.Busy, s.Own} {
		h = memo.Mix(h, uint64(v))
	}
	return h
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
	front        float64 // their holds on the front end (motif.Priced.Launch)
	hides, last  float64 // compose.Term's
	hostChan     uint8   // motif.HostStep, HostUpdate or HostSerial
	res, class   uint8
	used         theta.Mask
	surface      kernel.Trust // the trust of its surface, or of a measured number read outside its tested sizes
}

// tokens are a step's token-count terms, a pure function of op.Counts, in storage a later build
// reuses: the sums of every segment the step runs, one entry of sums.Segs per group.
type tokens struct {
	sums   compose.Sums
	used   theta.Mask
	trust  kernel.Trust // the worst such trust among the terms
	stride int          // the micro-batches of the target's pass, at least 1
	passes int          // the drafter's passes
	// blocks are the step's runs of segments of one stage, in order, each with its segments
	// grouped by what a step adds to them; groups holds every block's, in order.
	blocks []segBlock
	groups []segGroup
}

// segBlock is a run of consecutive segments of one stage: groups lo to hi.
type segBlock struct{ stage, lo, hi int }

// segGroup is n segments of a block that cost the same in every step: the same token-count lane
// sums, pass and micro-batches, and the same context classes in the same order (a class's terms
// are its entries' terms, op.Lowerer.ContextClass). seg is the first of them. A step composes each
// group once, scaled by its count, so its work grows with the plan's distinct segments, not its
// layers.
type segGroup struct {
	seg          *segment
	pass, micros int
	n            float64
}

// tailPass is the pass of the target's layers that run the batch's trimmed tail (op.Counts.TailFrom): the
// target's pass (0) to the operators, on the tail's own counts and requests.
const tailPass = -1

// at is where a pass's scratch is among a step's: the target's, the drafter's passes in order, then the tail's.
func (tk *tokens) at(pass int) int {
	if pass == tailPass {
		return tk.passes + 1
	}
	return pass
}

// span is a range of a core's scratch filled by build gen.
type span struct {
	gen    uint64
	lo, hi int32
}

// kindBuild is one segment kind in one pass of a build: its terms (a range of Core.kindTerms), its
// lane sums, and the group that holds it in block block.
type kindBuild struct {
	span
	sum          compose.Segment
	block, group int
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
	if v := th.Read(); th.Has(theta.TFork) {
		s.fork = v.At(theta.TFork)
	}
	if major, ok := in.Chip.CapabilityMajor(); ok {
		s.capability = int32(major)
	}
	if in.Plan.Host.BlockingLaunch {
		s.hostChan = compose.Serial
	}
	s.bounder, _ = in.Layers.Prices.(motif.BoundPricer)
	if err := s.plan(); err != nil {
		return nil, err
	}
	s.choosers = make([]dispatch.Chooser, len(s.rows))
	s.surfaces = make([]motif.Surface, len(s.rows))
	for i, r := range s.rows {
		if err := r.Validate(); err != nil {
			return nil, err
		}
		s.choosers[i] = dispatch.ForRow(in.Layers.Dispatch, &s.rows[i])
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
	for _, l := range s.entries {
		s.asksPrompt = s.asksPrompt || l.When.Prompt || l.When.NoPrompt
	}
	s.classifyTokens()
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
	s.kindSegments()
	return &Core{shared: s}, nil
}

// classifyTokens numbers every entry's token class. Operators that state none (op.TokenClasser),
// and a memos-off build, get a class per entry.
func (s *shared) classifyTokens() {
	tc, ok := s.in.Layers.Ops.(op.TokenClasser)
	dense := map[int]int32{}
	for _, segs := range [][]segment{s.target, s.draft} {
		for i := range segs {
			for _, e := range segs[i].entries {
				d := int32(s.tokenClasses)
				if ok && memo.On {
					cl := tc.TokenClass(s.entries[e])
					if have, seen := dense[cl]; seen {
						d = have
					} else {
						dense[cl] = d
					}
				}
				if int(d) == s.tokenClasses {
					s.tokenClasses++
				}
				segs[i].token = append(segs[i].token, d)
			}
		}
	}
}

// kindSegments numbers the distinct segments (segment.kind).
func (s *shared) kindSegments() {
	at := map[string]int32{}
	for _, segs := range [][]segment{s.target, s.draft} {
		for i := range segs {
			key := fmt.Sprint(segs[i].token, segs[i].class)
			k, ok := at[key]
			if !ok {
				k = int32(len(at))
				at[key] = k
			}
			segs[i].kind = k
		}
	}
	s.kinds = len(at)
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

// segmentsOf groups entries (indices from base) by model layer (and, in a parallel-block drafter, by the
// pass that runs them, LoweredLayer.DraftPart) and, within one, by overlap region
// (an entry with Join opens the layer's next region: its streams joined before it), in order of
// first appearance.
// A stage of -1 is each entry's own; any other puts every segment on that stage (the drafter
// runs on the last).
func segmentsOf(entries []*plan.LoweredLayer, base int32, last int) []segment {
	var segs []segment
	type place struct {
		stage, layer, region int
		part                 plan.DraftPart
	}
	at := map[place]int{}
	region := map[[2]int]int{} // a layer's overlap regions: Plan entries with Join open the next
	for i, l := range entries {
		st := l.Stage
		if last >= 0 {
			st = last
		}
		if l.Join {
			region[[2]int{st, l.Layer}]++
		}
		k := place{st, l.Layer, region[[2]int{st, l.Layer}], l.DraftPart}
		j, ok := at[k]
		if !ok {
			j = len(segs)
			at[k] = j
			segs = append(segs, segment{stage: st, layer: l.Layer, part: l.DraftPart})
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
	// steps are the token-count terms of recent steps and choices recent dispatch choices, by
	// their complete keys; both are direct-mapped (memo.Direct), so neither grows with the run.
	steps   *memo.Direct[op.Counts, tokens]
	choices *memo.Direct[choiceKey, choiceVal]
	// The scratch of a token-count build (buildTokens), numbered by builds: classTerms are the terms
	// of each (pass, token class) at classAt, kindTerms those of each (pass, segment kind) at kindAt.
	builds     uint64
	classAt    []span
	classTerms []compose.Term
	kindAt     []kindBuild
	kindTerms  []compose.Term
	probs      []op.Problem
	counts     op.Counts
	tailCounts op.Counts
	// wins are the last instance an argmin over prices chose for a weight's geometry: the candidate
	// the next one there prices first (dispatch.BoundEnv.Hint). A key per geometry of the plan.
	wins map[winKey]facts.Instance
	// known are the compiled facts read so far, by row.
	known [][]knownFacts
	// contests are the argmins' geometries and the candidates that can win in a range of M, by row
	// (dispatch.BoundEnv.Contenders).
	contests [][]contest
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
	// tail is the step the layers from Batch.TailFrom run, where the batch states one; its Prefill is its own storage.
	tail  op.Shape
	asked asked
	work  Work
}

// Work counts what a core has done since it was made (a clone starts at zero): the units of
// per-step pricing work, so a test can state that a steady step's work does not depend on the
// batch (DESIGN_R4 §2.9, rule 4) without timing it. The counters are read by nothing on the
// price path.
type Work struct {
	Steps int64 // steps priced
	// TokenBuilds are token-count terms built (a memo miss on both the last step and the recent ones).
	TokenBuilds int64
	// TokenLowered are Ops.Counts calls (a token class lowered for one pass and micro-batch of a
	// build), TokenProblems the problems they returned and TokenPriced those priced (not remembered).
	TokenLowered, TokenProblems, TokenPriced int64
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

// Probe prices one short prompt and one decode step on a clone and returns what a layer cannot
// answer about them. The layers are asked for a price only when a step needs it, so a plan New
// accepts can still hold a layer nothing prices; an engine asks here as it opens the core, and so
// refuses the deployment at its start, naming the layer, where the run's first step would panic.
// It changes no price: c's own state is untouched and the memo tables hold what a step would
// compute. decodeThreshold is the engine's Batch.DecodeThreshold.
func (c *Core) Probe(decodeThreshold int) (err error) {
	defer func() {
		p := recover()
		if p == nil {
			return
		}
		e, ok := p.(error)
		if _, bug := p.(runtime.Error); bug || !ok {
			panic(p)
		}
		err = fmt.Errorf("the layered core cannot price this deployment's steps: %w", e)
	}()
	probe := c.Clone()
	for _, r := range [...]kernel.ReqShape{
		{Scheduled: probeTokens, PromptLen: probeTokens},
		{Scheduled: 1, Computed: probeTokens, PromptLen: probeTokens},
	} {
		probe.StepTime(kernel.Batch{Reqs: []kernel.ReqShape{r}, DecodeThreshold: decodeThreshold})
	}
	return nil
}

// probeTokens is the length of the prompt Probe prices: short enough for every engine's step.
const probeTokens = 32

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
	if c.askedAgain() {
		c.comp.EstimateInto(&c.prog, c.asked.trust, e)
		return
	}
	tk := c.tokens()
	c.used, c.surface, c.slot = tk.used, tk.trust, 0
	c.prog.Reset()
	if c.prog.Fork = c.fork; c.fork > 0 {
		c.used |= 1 << theta.TFork
	}
	c.prog.AddTotals(&tk.sums)
	c.seen, c.ctxTerms = c.seen[:0], c.ctxTerms[:0]
	c.gen++
	var first float64 // the device time of the drafter's first pass
	for bi := range tk.blocks {
		b := &tk.blocks[bi]
		if bi > 0 {
			c.prog.EndStage()
		}
		c.prog.AddStage(&tk.sums, b.stage)
		for gi := b.lo; gi < b.hi; gi++ {
			g := &tk.groups[gi]
			c.prog.AddSegmentLanes(&tk.sums, gi)
			c.passShape(g.pass)
			for j, ent := range g.seg.context {
				for m := 0; m < max(g.micros, 1); m++ {
					c.shape.Pass, c.shape.Microbatch, c.shape.Microbatches = max(g.pass, 0), m, g.micros
					c.context(c.entries[ent], int(g.seg.class[j]), tk.at(g.pass)*tk.stride+m, g.n)
				}
			}
			before := c.prog.DeviceSeconds()
			c.prog.EndSegmentTimes(g.n)
			if g.pass == 1 {
				first += c.prog.DeviceSeconds() - before
			}
		}
	}
	c.passShape(0)
	c.shape.Pass, c.shape.Microbatch, c.shape.Microbatches = 0, 0, 0
	c.awaitVerify(first)
	c.settleVerify()
	c.asked.trust, c.asked.ok = worse(c.theta.TrustOf(c.used), c.surface), memo.On
	c.comp.EstimateInto(&c.prog, c.asked.trust, e)
}

// awaitVerify places the host's work of a captured step that verified drafts, where the engine's host waits for that
// verify (plan.DraftPolicy.HostAwaitsVerify): it runs beside the drafter's first pass, of first seconds, and nothing
// else, after issuing that pass's kernels where no graph holds them.
func (c *Core) awaitVerify(first float64) {
	d := &c.in.Plan.Drafts
	if !d.HostAwaitsVerify || first == 0 || c.shape.Launch != plan.LaunchGraph {
		return
	}
	if d.FirstPassUncaptured {
		c.prog.Add(compose.Term{Chan: compose.Host, Resource: hostRes, Class: hostClass, Price: c.firstPassIssue})
	}
	c.prog.HostAwaits(c.prog.DeviceSeconds() - first)
}

// settleVerify charges a step that verified drafts, in an engine that settles the verify outside its graphs
// (plan.DraftPolicy.SettlesOnDevice), the time that takes, where θ prices it. Nothing else runs beside it.
func (c *Core) settleVerify() {
	if !c.in.Plan.Drafts.SettlesOnDevice || c.shape.SampledRows <= c.shape.Requests || !c.theta.Has(theta.TSettle) {
		return
	}
	v := c.theta.Read()
	c.prog.Add(compose.Term{Chan: compose.Serial, Resource: hostRes, Class: hostClass, Price: v.At(theta.TSettle)})
	c.used |= 1 << theta.TSettle
}

// IssuesFirstPass states the host's time to issue the drafter's first pass kernel by kernel, which the core charges
// where the plan leaves that pass uncaptured (plan.DraftPolicy.FirstPassUncaptured). It is stated before the core prices.
func (c *Core) IssuesFirstPass(d time.Duration) { c.firstPassIssue = d.Seconds() }

// asked is the last step priced: everything its price reads, and the trust of its estimate, whose
// program Core.prog still holds. An engine asks one step's price more than once (its time, its time by
// kernel class, its stages), so the core answers the step it was last asked from the program.
type asked struct {
	shape  op.Shape // its slices are asked's own
	drafts kernel.DecodeTotals
	trust  kernel.Trust
	ok     bool
}

// askedAgain is whether the step read (c.shape, c.drafts) is the last one priced; if not, it is
// remembered as the step now being priced.
func (c *Core) askedAgain() bool {
	a, s := &c.asked, &c.shape
	same := func(x, y *kernel.DecodeTotals) bool {
		return x.Count == y.Count && x.Context == y.Context && x.Longest == y.Longest && x.Width == y.Width && slices.Equal(x.Bounded, y.Bounded) &&
			slices.Equal(x.Rows, y.Rows)
	}
	if a.ok && a.shape.Counts == s.Counts && a.shape.DecodeThreshold == s.DecodeThreshold && same(&a.shape.Decodes, &s.Decodes) &&
		same(&a.shape.Verifies, &s.Verifies) && slices.Equal(a.shape.Prefill, s.Prefill) && same(&a.drafts, &c.drafts) {
		return true
	}
	bounded, prefill := append(a.shape.Decodes.Bounded[:0], s.Decodes.Bounded...), append(a.shape.Prefill[:0], s.Prefill...)
	rows := append(a.shape.Verifies.Rows[:0], s.Verifies.Rows...)
	a.shape, a.drafts, a.ok = *s, c.drafts, false
	a.shape.Decodes.Bounded, a.shape.Prefill, a.shape.Verifies.Rows = bounded, prefill, rows
	return false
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
		v = kernel.DecodeTotals{Count: d.Count, Context: d.Context, Longest: d.Longest, Width: w, Rows: b.Decodes.Rows}
		clear(c.bounded)
		d = kernel.DecodeTotals{Bounded: c.bounded}
	}
	c.prefill = c.prefill[:0]
	tokens := b.Decodes.Count * b.Decodes.RowWidth()
	tail, prompt := tokens, false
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
		prompt = prompt || c.asksPrompt && (r.Computed < r.PromptLen || r.PromptLen <= 0 && r.Scheduled > 1)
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
			DraftPaddedTokens: b.DraftPaddedTokens, SkipDrafts: b.SkipDrafts, DraftRequests: c.drafts.Count, SampledRows: c.sampledRows(b), Prompt: prompt,
			TailFrom: b.TailFrom, TailTokens: tail, TailPadTokens: b.TailPadTokens, SMBudget: b.SMBudget,
			Launch: c.launchOf(b, padded), LaunchDelta: c.launchDelta(padded)},
		DecodeThreshold: b.DecodeThreshold, Decodes: d, Prefill: c.prefill, Verifies: v,
	}
	c.env = motif.Env{Chip: c.in.Chip, Fabric: c.in.Fabric, SMs: sms}
	c.ctx = dispatch.Ctx{Launch: c.shape.Launch, SMs: int32(sms), Options: c.in.Options, Capability: c.capability}
	c.targetShape = c.shape
	c.readTail()
}

// readTail sets c.tail to the step the trimmed tail runs (the standard core's tailBatchOf, substrate/kernel/tail.go):
// each request's last TailRows tokens at their own positions, the ones before them computed context, padded by the
// tail's own pad. The head's rows are the step's: it samples the same requests. The experts are priced as if the group's
// ranks kept as many rows each and loaded the experts evenly, since the batch states neither for the tail.
func (c *Core) readTail() {
	if c.shape.TailFrom <= 0 {
		return
	}
	kept := c.tail.Prefill[:0]
	for _, r := range c.shape.Prefill {
		if r.TailRows > 0 && r.TailRows < r.Scheduled {
			r.Computed, r.Scheduled = r.Computed+r.Scheduled-r.TailRows, r.TailRows
		}
		r.TailRows = 0
		kept = append(kept, r)
	}
	c.tail = c.shape
	c.tail.Prefill, c.tail.Counts = kept, tailCounts(c.shape.Counts)
}

// tailCounts are the counts of the trimmed tail of a step of these counts.
func tailCounts(n op.Counts) op.Counts {
	n.Tokens, n.PadTokens = n.TailTokens, n.TailPadTokens
	n.Padded = n.Tokens + n.PadTokens
	n.GroupTokens, n.GroupAlikeTokens, n.ExpertRankTokens = 0, 0, 0
	n.TailFrom, n.TailTokens, n.TailPadTokens = 0, 0, 0
	return n
}

// readDrafts sets c.drafts to the requests the drafter's passes run for, one row each at its
// context after the step (the standard core's priceDraft, substrate/kernel/draft.go): the
// decoders stated by totals through their drafter's pass (DecodeTotals.Draft), and each listed
// request the plan says drafts (plan.PassRequests.Drafts).
func (c *Core) readDrafts(b kernel.Batch) {
	c.drafts = kernel.DecodeTotals{}
	if !c.in.Plan.Drafts.Enabled() {
		return
	}
	if d := b.Decodes.Draft; d != nil {
		wide := d.RowWidth() - 1 // a parallel-block drafter's pass is stated at its block's width
		c.drafts = kernel.DecodeTotals{Count: d.Count, Context: d.Context - int64(d.Count*wide), Longest: d.Longest - wide}
	} else if b.Decodes.Count > 0 {
		c.drafts = kernel.DecodeTotals{Count: b.Decodes.Count, Context: b.Decodes.Context + int64(b.Decodes.Count), Longest: b.Decodes.Longest + 1}
	}
	for _, r := range b.Reqs {
		ctx := r.Computed + r.Scheduled
		if !c.in.Plan.Drafts.PassRequests.Drafts(r.Computed, r.Scheduled, r.PromptLen) {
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
// drafter's pass over the scheduled tokens (plan.FirstPassScheduled, or a parallel block's context),
// the drafting requests' queries for a parallel block's pass, as verifies of its width (c.drafts at
// BlockQueries rows), else the drafting requests as one-row decoders (c.drafts).
func (c *Core) passShape(pass int) {
	block := c.in.Plan.Drafts.BlockQueries
	if pass == tailPass {
		c.shape = c.tail
		return
	}
	c.shape.Counts, c.shape.DecodeThreshold = c.targetShape.Counts, c.targetShape.DecodeThreshold
	if pass == 0 || pass == op.PassContext && (block > 0 || c.in.Plan.Drafts.FirstPassRows == plan.FirstPassScheduled) {
		c.shape.Decodes, c.shape.Prefill, c.shape.Verifies = c.targetShape.Decodes, c.targetShape.Prefill, c.targetShape.Verifies
		c.shape.Requests = c.targetShape.Requests
		return
	}
	c.shape.Decodes, c.shape.Prefill, c.shape.Verifies = c.drafts, nil, kernel.DecodeTotals{}
	c.shape.Requests = c.drafts.Count
	if block > 0 {
		c.shape.DecodeThreshold = 1
		if pass == op.PassBlock {
			c.shape.DecodeThreshold = block
			if block > 1 {
				c.shape.Verifies = kernel.DecodeTotals{Count: c.drafts.Count, Width: block,
					Context: c.drafts.Context + int64(c.drafts.Count*(block-1)), Longest: c.drafts.Longest + block - 1}
				c.shape.Decodes = kernel.DecodeTotals{}
			}
		}
	}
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

// stepsMax bounds the steps' token-count terms one pricer remembers, choicesMax its dispatch choices.
const stepsMax, choicesMax = 256, 1024

// countsHash is a step's slot hash (memo.Direct): over the counts a run varies.
func countsHash(n *op.Counts) uint64 {
	h := uint64(n.Pass)<<32 | uint64(n.Microbatch)<<16 | uint64(len(n.Launch))
	for _, v := range [...]int{n.Tokens, n.Requests, n.PadTokens, n.GroupTokens, n.GroupAlikeTokens, n.ExpertRankTokens, n.DraftRequests, n.SampledRows, n.TailTokens} {
		h = memo.Mix(h, uint64(v))
	}
	return h
}

// tokens is the step's token-count terms: remembered from the last step, else from a recent one,
// else built. They are the core's, valid until its next build.
func (c *Core) tokens() *tokens {
	if tk, ok := c.last.Get(c.shape.Counts); ok {
		return tk
	}
	if c.steps == nil {
		c.steps = memo.NewDirect[op.Counts, tokens](stepsMax)
	}
	cell := c.steps.CellAt(countsHash(&c.shape.Counts), &c.shape.Counts)
	if !cell.OK {
		if err := c.buildTokens(c.shape.Counts, &cell.V); err != nil {
			panic(err)
		}
		cell.OK = memo.On
	}
	c.last.Put(c.shape.Counts, &cell.V)
	return &cell.V
}

// buildTokens lowers and prices the token-count problems of a step of these counts into tk, reusing its
// storage. Each token class is lowered and priced once a pass and each segment kind summed once a
// pass; the other layers of a kind only add its terms to the step's channel, resource and class
// totals, in layer order, so the sums are those of pricing every layer, to the bit.
func (c *Core) buildTokens(counts op.Counts, tk *tokens) error {
	c.counts, c.tailCounts = counts, tailCounts(counts)
	cc := &c.counts
	passes, micros := c.in.Layers.Ops.Passes(cc)
	if passes > 0 && c.handles&op.FeatureDrafts == 0 || passes > 0 && len(c.draft) == 0 {
		return fmt.Errorf("layer 5 (operators): %d drafter passes for a plan with no drafter layers", passes)
	}
	if micros > 1 && !c.in.Plan.Microbatch {
		return fmt.Errorf("layer 5 (operators): %d micro-batches for a plan that does not micro-batch", micros)
	}
	c.work.TokenBuilds++
	c.builds++
	tk.passes = passes
	runs := passes + 2 // the target's pass, the drafter's and the trimmed tail's
	if n := runs * c.tokenClasses; len(c.classAt) < n {
		c.classAt = append(c.classAt, make([]span, n-len(c.classAt))...)
	}
	if n := runs * c.kinds; len(c.kindAt) < n {
		c.kindAt = append(c.kindAt, make([]kindBuild, n-len(c.kindAt))...)
	}
	c.classTerms, c.kindTerms = c.classTerms[:0], c.kindTerms[:0]
	tk.sums.Reset()
	tk.used, tk.trust, tk.stride = 0, kernel.Trust{}, max(micros, 1)
	tk.blocks, tk.groups = tk.blocks[:0], tk.groups[:0]
	for i := range c.target {
		pass, cc := 0, cc
		if counts.TailFrom > 0 && c.target[i].layer >= counts.TailFrom {
			pass, cc = tailPass, &c.tailCounts
		}
		if err := c.addSegment(tk, cc, &c.target[i], pass, micros); err != nil {
			return err
		}
	}
	block := c.in.Plan.Drafts.BlockQueries > 0
	for p := 1; p <= passes; p++ {
		times := 1
		if block && p == op.PassSequential {
			times = c.in.Plan.Drafts.Chain
		}
		for ; times > 0; times-- {
			for i := range c.draft {
				if block && partPass(c.draft[i].part) != p {
					continue
				}
				if err := c.addSegment(tk, cc, &c.draft[i], p, 1); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

// partPass is the pass that runs a part of a parallel-block drafter (op.PassContext and the others).
func partPass(p plan.DraftPart) int {
	switch p {
	case plan.DraftContext:
		return op.PassContext
	case plan.DraftSequential:
		return op.PassSequential
	}
	return op.PassBlock
}

// addSegment adds one segment of a pass to the build tk.
func (c *Core) addSegment(tk *tokens, cc *op.Counts, seg *segment, pass, micros int) error {
	k := &c.kindAt[tk.at(pass)*c.kinds+int(seg.kind)]
	if k.gen != c.builds {
		if err := c.buildKind(tk, cc, seg, pass, micros, k); err != nil {
			return err
		}
	}
	if len(tk.blocks) == 0 || tk.blocks[len(tk.blocks)-1].stage != seg.stage {
		tk.blocks = append(tk.blocks, segBlock{stage: seg.stage, lo: len(tk.groups), hi: len(tk.groups)})
	}
	at := len(tk.blocks) - 1
	if b := &tk.blocks[at]; k.block != at {
		k.block, k.group = at, b.hi
		for gi := b.lo; gi < b.hi; gi++ {
			if g := &tk.groups[gi]; g.pass == pass && g.micros == micros && tk.sums.Segs[gi].Same(&k.sum) && slices.Equal(g.seg.class, seg.class) {
				k.group = gi
				break
			}
		}
		if k.group == b.hi {
			tk.groups = append(tk.groups, segGroup{seg: seg, pass: pass, micros: micros})
			tk.sums.Segs = append(tk.sums.Segs, k.sum)
			b.hi++
		}
	}
	tk.groups[k.group].n++
	tk.sums.AddTotals(seg.stage, c.kindTerms[k.lo:k.hi])
	return nil
}

// buildKind prices segment kind k (seg is one of it) for a pass: its terms, in entry order, and
// their lane sums.
func (c *Core) buildKind(tk *tokens, cc *op.Counts, seg *segment, pass, micros int, k *kindBuild) error {
	*k = kindBuild{span: span{gen: c.builds, lo: int32(len(c.kindTerms))}, block: -1}
	chain := compose.NewChain()
	for i, ent := range seg.entries {
		cl := &c.classAt[tk.at(pass)*c.tokenClasses+int(seg.token[i])]
		if cl.gen != c.builds {
			if err := c.buildClass(tk, cc, c.entries[ent], pass, micros, cl); err != nil {
				return err
			}
		}
		for _, t := range c.classTerms[cl.lo:cl.hi] {
			c.kindTerms = append(c.kindTerms, chain.Next(t))
		}
	}
	k.hi = int32(len(c.kindTerms))
	for _, t := range c.kindTerms[k.lo:k.hi] {
		k.sum.Add(t)
	}
	return nil
}

// buildClass lowers and prices token class cl (l is one of its entries) for a pass.
func (c *Core) buildClass(tk *tokens, cc *op.Counts, l *plan.LoweredLayer, pass, micros int, cl *span) error {
	*cl = span{gen: c.builds, lo: int32(len(c.classTerms))}
	cc.Pass, cc.Microbatches = max(pass, 0), micros
	for m := 0; m < max(micros, 1); m++ {
		cc.Microbatch = m
		var err error
		if c.probs, err = c.in.Layers.Ops.Counts(l, cc, c.probs[:0]); err != nil {
			return fmt.Errorf("layer 5 (operators): plan layer %d (%s): %w", l.Layer, l.Primitive, err)
		}
		c.work.TokenLowered++
		c.work.TokenProblems += int64(len(c.probs))
		for i := range c.probs {
			p := &c.probs[i]
			pr, err := c.countPrice(p)
			if err != nil {
				return fmt.Errorf("plan layer %d (%s): %w", l.Layer, l.Primitive, err)
			}
			for _, t := range c.terms(p, &pr) {
				t.Check()
				c.classTerms = append(c.classTerms, t)
			}
			tk.used |= pr.used
			tk.trust = worse(tk.trust, pr.surface)
		}
	}
	cl.hi = int32(len(c.classTerms))
	return nil
}

// classSlot is where a context class's terms for one pass and micro-batch are this step.
type classSlot struct {
	gen    uint64
	lo, hi int32
}

// context adds the context problems of plan entry l, of context class class, to the program:
// lowered and priced once a step for the class (and pass and micro-batch), the terms replayed for
// every other layer of the class (memos on). run numbers the pass and micro-batch among the step's.
func (c *Core) context(l *plan.LoweredLayer, class, run int, n float64) {
	var slot *classSlot
	c.work.ContextVisits++
	if memo.On {
		at := run*c.classes + class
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
	chain := compose.NewChain()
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
			t = chain.Next(t)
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

// hash places k in the table; the table compares the whole key, so what the hash leaves out
// (SMs, options) costs at most a miss.
func (k *keyedKey) hash() uint64 {
	h := uint64(k.class)<<32 | uint64(k.pass)<<16 | uint64(k.micro)<<8 | uint64(len(k.ctx.Launch))
	for _, v := range k.key {
		h = memo.Mix(h, uint64(v))
	}
	return h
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
	cell := c.keyed.CellAt(k.hash(), &k)
	v := &cell.V
	if !cell.OK {
		v.terms, v.used, v.surface = v.terms[:0], 0, kernel.Trust{}
		var err error
		c.problems, err = c.in.Layers.Ops.Context(l, &c.shape, c.problems[:0])
		if err != nil {
			panic(fmt.Errorf("layer 5 (operators): plan layer %d (%s): %w", l.Layer, l.Primitive, err))
		}
		c.work.ContextLowered++
		c.work.ContextProblems += int64(len(c.problems))
		chain := compose.NewChain()
		for i := range c.problems {
			p := &c.problems[i]
			pr, ok := c.again(p)
			if !ok {
				if pr, err = c.priceContext(p); err != nil {
					panic(fmt.Errorf("plan layer %d (%s): %w", l.Layer, l.Primitive, err))
				}
				c.seen = append(c.seen, seen{p: *p, pr: pr})
			}
			for _, t := range c.terms(p, &pr) {
				t.Check()
				v.terms = append(v.terms, chain.Next(t))
			}
			v.used |= pr.used
			v.surface = worse(v.surface, pr.surface)
		}
		cell.OK = memo.On
	}
	for i := range v.terms {
		c.prog.AddTimes(v.terms[i], n)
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
		c.pair[0] = compose.Term{Chan: compose.Device, Lane: p.Stream, Resource: pr.res, Class: pr.class, Price: pr.device, SM: pr.sm, Launch: pr.front, Hides: pr.hides, Last: pr.last}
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
			a.front = memo.Lerp(p.Load.Context, lo, hi, a.front, b.front)
			a.last = memo.Lerp(p.Load.Context, lo, hi, a.last, b.last)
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
	return c.remembered(c.shapeful.CellAt(key.hash(), &key), &key, p)
}

// countMax bounds the token-count problems one pricer remembers across builds.
const countMax = 4096

// countPrice is a token-count problem's price, remembered exactly: entries of different classes ask the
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
	cell := c.countPrices.CellAt(key.hash(), &key)
	if !cell.OK {
		c.work.TokenPriced++
	}
	return c.remembered(cell, &key, p)
}

// remembered is the price of a problem that reads no Load, from its cell or priced into it. Its
// dispatch choice is not remembered apart: the price's key is the choice's. Where the choice was
// an argmin over prices, the chosen candidate's is the problem's.
func (c *Core) remembered(cell *memo.Cell[choiceKey, priced], key *choiceKey, p *op.Problem) (priced, error) {
	if cell.OK {
		return cell.V, nil
	}
	if err := c.rowOK(p); err != nil {
		return priced{}, err
	}
	ch, err := c.decide(key)
	if err != nil {
		return priced{}, err
	}
	if c.ev.priced && c.ev.inst == ch.inst && c.q.Desc == p.Desc {
		cell.V = c.ev.least
	} else if cell.V, err = c.cost(p, ch.inst, ch.facts); err != nil {
		return priced{}, err
	}
	cell.OK = memo.On
	return cell.V, nil
}

// price is one problem's price: dispatched (memoized by the complete key), costed, priced at θ,
// and corrected by its kernel's surface where the shape is inside the surface's hull.
func (c *Core) price(p *op.Problem) (priced, error) {
	if err := c.rowOK(p); err != nil {
		return priced{}, err
	}
	ch, err := c.choose(p)
	if err != nil {
		return priced{}, err
	}
	return c.cost(p, ch.inst, ch.facts)
}

func (c *Core) rowOK(p *op.Problem) error {
	if int(p.Row) < 0 || int(p.Row) >= len(c.rows) {
		return fmt.Errorf("layer 5 (operators): a problem names row %d of %d", p.Row, len(c.rows))
	}
	return nil
}

func (c *Core) cost(p *op.Problem, inst facts.Instance, f facts.KernelFacts) (priced, error) {
	pr, _, err := c.costUnder(p, inst, f, math.Inf(1))
	return pr, err
}

// costUnder is cost, or false where the price is known to be more than limit (device plus host) before
// it is fully priced: a problem with no surface on a pricer that bounds its prices (motif.BoundPricer).
func (c *Core) costUnder(p *op.Problem, inst facts.Instance, f facts.KernelFacts, limit float64) (priced, bool, error) {
	var err error
	if mc, ok := c.in.Layers.Costs.(motif.MultiCoster); ok {
		c.works, err = mc.CostAll(inst, p.Desc.Shape, p.Load, f, &c.env, c.works[:0])
	} else {
		var w motif.Work
		w, err = c.in.Layers.Costs.Cost(inst, p.Desc.Shape, p.Load, f, &c.env)
		c.works = append(c.works[:0], w)
	}
	if err != nil {
		return priced{}, false, fmt.Errorf("layer 3 (cost): %w", err)
	}
	c.view = c.theta.Read()
	var bounded motif.BoundPricer
	if c.surfaces[p.Row] == nil {
		bounded = c.bounder
	}
	if first := slices.IndexFunc(c.works, func(w motif.Work) bool { return w != motif.Work{} }); p.Desc.Shape.Linked && first >= 0 {
		c.works[first].Linked = true
	} else if p.Desc.Shape.Within && first >= 0 {
		c.works[first].Within = true
	}
	var out priced
	var res kernel.Resource
	var class kernel.Class
	var top float64
	launched := false
	last := 0.0
	for i := range c.works {
		w := &c.works[i]
		if *w == (motif.Work{}) {
			continue // no launch
		}
		var pr motif.Priced
		if bounded != nil {
			var under bool
			if pr, under = bounded.PriceUnder(w, &c.env, &c.view, out.device+out.host, limit); !under {
				return priced{}, false, nil
			}
		} else {
			pr = c.in.Layers.Prices.Price(*w, &c.env, &c.view)
		}
		if out.host > 0 && pr.Host > 0 && pr.HostChannel != out.hostChan {
			return priced{}, false, fmt.Errorf("layer 3 (cost): one problem's launches put host work on two channels")
		}
		if w.Outside != nil {
			out.surface = worse(out.surface, w.Outside.Trust())
		}
		body := pr.Device - pr.Launch
		if w.Linked && launched {
			hidden := min(pr.Launch, last)
			pr.Device, pr.Launch = pr.Device-hidden, pr.Launch-hidden
		} else if w.Linked {
			out.hides = pr.Launch
		}
		last = body
		out.device += pr.Device
		out.sm += pr.SM
		out.front += pr.Launch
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
		return priced{}, false, fmt.Errorf("layer 3 (price): %w", err)
	}
	if out.class, err = compose.ClassIndex(class); err != nil {
		return priced{}, false, fmt.Errorf("layer 3 (price): %w", err)
	}
	if sf := c.surfaces[p.Row]; sf != nil {
		if factor, inside := sf.Factor(p.Desc.Shape, p.Load); inside {
			if !(factor > 0) || math.IsInf(factor, 0) {
				return priced{}, false, fmt.Errorf("layer 3 (surface): kernel %s: factor %v", c.rows[p.Row], factor)
			}
			out.device *= factor
			out.sm *= factor
			out.front *= factor
			out.hides *= factor
			last *= factor
			out.surface = worse(out.surface, sf.Trust())
		}
	}
	out.last = last
	return out, true, nil
}

// choose is a problem's dispatch choice and its facts: from its context slot when the step asks
// what the last step asked there, else from the recent choices.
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
	if c.choices == nil {
		c.choices = memo.NewDirect[choiceKey, choiceVal](choicesMax)
	}
	h := key.hash()
	v, ok := c.choices.Get(h, &key)
	if !ok {
		var err error
		if v, err = c.decide(&key); err != nil {
			return choiceVal{}, err
		}
		c.choices.Put(h, &key, v)
	}
	*s = slot{key: key, val: v, ok: true}
	return v, nil
}

// decide asks Layer 4, which may consult the candidates' facts and prices through env.
func (c *Core) decide(k *choiceKey) (choiceVal, error) {
	if c.ev.row != k.row || c.ev.c == nil {
		c.q.Row = c.rows[k.row]
	}
	c.q.Desc, c.q.Ctx = k.desc, k.ctx
	c.ev.c, c.ev.row, c.ev.priced = c, k.row, false
	ch, err := c.choosers[k.row].Choose(&c.q, &c.ev)
	if err != nil {
		return choiceVal{}, fmt.Errorf("layer 4 (dispatch): %w", err)
	}
	f, err := c.ev.Facts(ch.Instance())
	if err != nil {
		return choiceVal{}, err
	}
	if c.ev.priced && memo.On {
		if c.wins == nil {
			c.wins = map[winKey]facts.Instance{}
		}
		c.wins[c.ev.win()] = ch.Instance()
	}
	return choiceVal{inst: ch.Instance(), facts: f}, nil
}

// env is dispatch.Env for one query: a candidate's facts, and its price at θ over the query's
// problem (with no load: an argmin is over token-count shapes).
type env struct {
	c   *Core
	row facts.RowID
	// least is the least price asked so far and inst its instance (the first on a tie), where priced:
	// what an argmin chooses.
	p      op.Problem
	inst   facts.Instance
	least  priced
	priced bool
}

func (e *env) Facts(inst facts.Instance) (facts.KernelFacts, error) {
	c := e.c
	if len(c.known) == 0 {
		c.known = make([][]knownFacts, len(c.rows))
	}
	for i := range c.known[e.row] {
		if k := &c.known[e.row][i]; k.kernel == inst.Kernel && k.config == inst.Config {
			return k.facts, nil
		}
	}
	f, err := c.in.Layers.Facts.Facts(facts.KeyOf(c.rows[e.row], inst))
	if err == nil && memo.On && len(c.known[e.row]) < knownMax {
		c.known[e.row] = append(c.known[e.row], knownFacts{inst.Kernel, inst.Config, f})
	}
	return f, err
}

func (e *env) Price(inst facts.Instance) (motif.Priced, error) {
	pr, _, err := e.PriceUnder(inst, math.Inf(1))
	return pr, err
}

// knownFacts are the facts of one configuration of a row, read from Layer 2 once; a row keeps its
// first knownMax.
type knownFacts struct {
	kernel facts.KernelID
	config facts.ConfigID
	facts  facts.KernelFacts
}

const knownMax = 32

// winKey is a problem less its rows: what the plan alone fixes of it.
type winKey struct {
	row  facts.RowID
	n, k int64
}

func (e *env) win() winKey { return winKey{e.row, e.c.q.Desc.Shape.N, e.c.q.Desc.Shape.K} }

// Hint is the instance the last argmin over this weight's geometry chose (dispatch.BoundEnv).
func (e *env) Hint() facts.Instance { return e.c.wins[e.win()] }

// contest is an argmin's geometry (every field of a query but M) and, by octave and by range of M, the candidates
// that can win there: nil where not asked yet.
type contest struct {
	choiceKey
	octaves, ranges [][]facts.Instance
}

// contestsMax bounds the geometries one pricer keeps contenders for: a plan's GEMMs have a few, and a
// row past it prices every candidate.
const contestsMax = 64

// contest is the query's, with its M left out; nil past contestsMax.
func (c *Core) contest(row facts.RowID) *contest {
	if len(c.contests) == 0 {
		c.contests = make([][]contest, len(c.rows))
	}
	d := &c.q.Desc
	m := d.Shape.M
	d.Shape.M = 0
	defer func() { d.Shape.M = m }()
	for i := range c.contests[row] {
		if t := &c.contests[row][i]; t.desc == *d && t.ctx == c.q.Ctx {
			return t
		}
	}
	if len(c.contests[row]) == contestsMax {
		return nil
	}
	c.contests[row] = append(c.contests[row], contest{choiceKey: choiceKey{row, *d, c.q.Ctx}})
	return &c.contests[row][len(c.contests[row])-1]
}

// Contenders are the candidates that can win at any M of range r (dispatch.BoundEnv): those of its octave's that can.
func (e *env) Contenders(r dispatch.Range, cands dispatch.Candidates, floor dispatch.Floor, bound dispatch.RangeFunc) ([]facts.Instance, bool, error) {
	c := e.c
	if !memo.On || c.bounder == nil || c.surfaces[e.row] != nil {
		return nil, false, nil
	}
	t := c.contest(e.row)
	if t == nil {
		return nil, false, nil
	}
	if in := at(t.ranges, r.Index); in != nil {
		return in, true, nil
	}
	o := r.Octave()
	octave := at(t.octaves, o.Index)
	if octave == nil {
		s := c.q.Desc.Shape
		s.M = o.Lo
		var err error
		if octave, err = e.survivors(o, cands(&s, o.Hi, nil), floor, bound); err != nil {
			return nil, false, err
		}
		t.octaves = put(t.octaves, o.Index, octave)
	}
	in, err := e.survivors(r, octave, floor, bound)
	if err != nil {
		return nil, false, err
	}
	t.ranges = put(t.ranges, r.Index, in)
	return in, true, nil
}

// at is l[i], or nil past its end.
func at(l [][]facts.Instance, i int) []facts.Instance {
	if i < len(l) {
		return l[i]
	}
	return nil
}

// put is l with in at i.
func put(l [][]facts.Instance, i int, in []facts.Instance) [][]facts.Instance {
	for len(l) <= i {
		l = append(l, nil)
	}
	l[i] = in
	return l
}

// survivors are those of all that can win at some M of r.
func (e *env) survivors(r dispatch.Range, all []facts.Instance, floor dispatch.Floor, bound dispatch.RangeFunc) ([]facts.Instance, error) {
	c := e.c
	s := c.q.Desc.Shape
	s.M = r.Lo
	// least are the candidates' lower bounds and ceil the least upper bound: a candidate is out once its
	// lower bound passes ceil. The last winner goes first, or the lowest floor, for a close ceil.
	least, ceil := make([]float64, len(all)), math.Inf(1)
	first := slices.Index(all, e.Hint())
	floors := make([]float64, len(all))
	low := 0
	for i, inst := range all {
		if floors[i] = floor(inst, &s, &c.env); floors[i] < floors[low] {
			low = i
		}
	}
	if first < 0 {
		first = low
	}
	var los, his []motif.Work
	for n := range all {
		i := (first + n) % len(all)
		if dispatch.Above(floors[i], ceil) {
			least[i] = math.Inf(1)
			continue
		}
		var err error
		los, his, err = bound(all[i], s, r.Hi, &c.env, los[:0], his[:0])
		if err != nil {
			return nil, err
		}
		c.view = c.theta.Read()
		most := 0.0
		for j := range los {
			a, b, under := c.bounder.PriceRange(&los[j], &his[j], &c.env, &c.view, least[i], ceil)
			if !under {
				least[i] = math.Inf(1)
				break
			}
			least[i] += a
			most += b
		}
		if !math.IsInf(least[i], 1) {
			ceil = min(ceil, most)
		}
	}
	in := make([]facts.Instance, 0, len(all))
	for i, inst := range all {
		if !(least[i] > ceil) {
			in = append(in, inst)
		}
	}
	return slices.Clip(in), nil
}

// PriceUnder is Price, or false where the price is more than limit (dispatch.BoundEnv).
func (e *env) PriceUnder(inst facts.Instance, limit float64) (motif.Priced, bool, error) {
	f, err := e.Facts(inst)
	if err != nil {
		return motif.Priced{}, false, err
	}
	e.p = op.Problem{Row: e.row, Desc: e.c.q.Desc}
	pr, under, err := e.c.costUnder(&e.p, inst, f, limit)
	if err != nil || !under {
		return motif.Priced{}, false, err
	}
	if !e.priced || pr.device+pr.host < e.least.device+e.least.host {
		e.inst, e.least, e.priced = inst, pr, true
	}
	return motif.Priced{Device: pr.device, Host: pr.host, SM: pr.sm, Launch: pr.front, HostChannel: pr.hostChan, Resource: compose.Resources[pr.res], Class: compose.Classes[pr.class]}, true, nil
}

// worse is the less trusted of a and b (the higher rank; a on a tie).
func worse(a, b kernel.Trust) kernel.Trust {
	if b.Rank > a.Rank {
		return b
	}
	return a
}
