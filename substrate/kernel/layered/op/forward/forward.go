// Original to blis. EXPERIMENTAL (substrate/registry/experiments/invariance/DESIGN_R4.md §2, Layer 5).

// Package forward is Layer 5 for an engine's Plan.Forward: each entry's Role (plan.ForwardRoles)
// maps to the problems its kernels run, by shape arithmetic over the step's counts and contexts.
// Each role family's package (op/forward/<family>) registers its roles (RegisterRole) and states the round-3 lowering it ports (step/recipes/vllm-0.35.0.py at 3b3ffc97).
package forward

import (
	"fmt"
	"reflect"
	"slices"
	"sort"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan/shapeflag"
	"github.com/inference-sim/inference-sim/substrate/contracts/kernel"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/facts"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/motifs"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/op"
)

// Role is one plan role's lowering: its token-count problems and, for a role that reads the step's
// contexts, its context problems and context class.
type Role struct {
	Counts  func(o *Lowerer, l *plan.LoweredLayer, c *op.Counts, dst []op.Problem) ([]op.Problem, error)
	Context func(o *Lowerer, l *plan.LoweredLayer, s *op.Shape, dst []op.Problem) ([]op.Problem, error)
	Class   func(l *plan.LoweredLayer) int
	// Key, optional, is op.ContextKeyer's key of the role's context problems.
	Key     func(o *Lowerer, l *plan.LoweredLayer, s *op.Shape) (op.ContextKey, bool)
	ordinal int // registration order, from 1: a role's classes never meet another role's
}

var roles = map[string]Role{}

// RegisterRole adds role name's lowering; a family package calls it in init. A second
// registration panics.
func RegisterRole(name string, r Role) {
	if _, dup := roles[name]; dup {
		panic("forward: role " + name + " registered twice")
	}
	r.ordinal = len(roles) + 1
	roles[name] = r
}

// Lowerer is Layer 5 over one plan's Forward.
type Lowerer struct {
	Plan *plan.PoolPlan
	// Aliases are the engine's rows for the launches a role names by another engine's row (EXPERIMENTAL):
	// a role names an auxiliary launch's row (the MLA path's concat, a gated MLP's activation, the
	// Marlin sequence's routing) as the engine it was ported from runs it; an engine whose same
	// launch runs on a row of its own maps that name to its row here. RowFor and Stands read it;
	// nil for an engine whose plan uses the names as they are.
	Aliases map[[2]string][2]string
	// RoleAliases are Aliases that hold for one role's entries only (keyed by plan role), read
	// first by RowIn: the same named row can stand for different launches in different roles.
	RoleAliases map[string]map[[2]string][2]string
	// group is whether the forward dispatches to a data-parallel expert group (a RoleMoEDispatch entry, or experts
	// whose one launch exchanges the group's tokens).
	group bool
	// gathered are the entries that run over the attention data-parallel group's gathered rows, by
	// the group's ranks: those between a RoleDPGather entry and the RoleDPScatter after it.
	gathered map[*plan.LoweredLayer]gather
	// drafter is whether the plan states a drafter's forward (DraftLayers with roles).
	drafter bool
	// context is whether a parallel-block drafter states a context pass (plan.DraftContext).
	context bool
	// tokenClass is each forward entry's token class (classifyTokens).
	tokenClass map[*plan.LoweredLayer]int
	rows       []facts.Row
	rowOf      map[plan.KernelImpl]facts.RowID
	// entryRow is rowOf by the plan's own entries: a step asks it for every problem.
	entryRow map[*plan.LoweredLayer]facts.RowID
	byLV     map[[2]string]facts.RowID
	// ends are the plan's WindowEnds, in the order DecodeBounds states them.
	ends []kernel.DecodeBound
}

var _ op.Lowerer = (*Lowerer)(nil)

// New is the lowerer of p's Forward, refusing an entry whose role has no lowering or whose row is
// incomplete (Layer 5, Layer 2).
func New(p *plan.PoolPlan) (*Lowerer, error) {
	o := &Lowerer{Plan: p, rowOf: map[plan.KernelImpl]facts.RowID{}, byLV: map[[2]string]facts.RowID{}}
	for i := range p.Forward {
		l := &p.Forward[i]
		if l.Role != plan.RoleCompressor || l.Shape.M != shapeflag.TritonCache || l.Shape.Window <= 0 {
			continue
		}
		if b := WindowEnds(l.Shape.Window); !slices.Contains(o.ends, b) {
			o.ends = append(o.ends, b)
		}
	}
	add := func(k plan.KernelImpl) error {
		if _, ok := o.rowOf[k]; ok {
			return nil
		}
		r := facts.Row{Library: k.Library, Version: k.Version, Variant: k.Variant, Arch: k.Arch, CodeHash: k.CodeHash, Toolchain: k.Toolkit}
		if err := r.Validate(); err != nil {
			return err
		}
		id := facts.RowID(len(o.rows))
		o.rows = append(o.rows, r)
		o.rowOf[k] = id
		if _, ok := o.byLV[[2]string{k.Library, k.Variant}]; !ok {
			o.byLV[[2]string{k.Library, k.Variant}] = id
		}
		return nil
	}
	for i := range p.Forward {
		l := &p.Forward[i]
		if _, ok := roles[l.Role]; !ok {
			return nil, fmt.Errorf("layer 5 (operators): plan forward entry %d (layer %d) has role %q, which no operator lowers", i, l.Layer, l.Role)
		}
		if err := add(l.KernelImpl); err != nil {
			return nil, err
		}
		o.group = o.group || l.Role == plan.RoleMoEDispatch || l.Role == plan.RoleExperts && l.Shape.Heads&shapeflag.MegaMoE != 0
	}
	if err := o.gatherRegions(p.Forward); err != nil {
		return nil, err
	}
	// The drafter's forward (Plan.DraftLayers stated by role): its entries run once per drafter pass
	// (Passes) on the rows Padded gives a pass. Draft layers stated by primitive alone (no entry with
	// a lowered role) are not a drafter's forward; one that mixes the two is refused.
	lowered := 0
	for i := range p.DraftLayers {
		if _, ok := roles[p.DraftLayers[i].Role]; ok {
			lowered++
		}
	}
	for i := range p.DraftLayers {
		l := &p.DraftLayers[i]
		if lowered == 0 {
			break
		}
		if _, ok := roles[l.Role]; !ok {
			return nil, fmt.Errorf("layer 5 (operators): plan draft entry %d (layer %d) has role %q, which no operator lowers", i, l.Layer, l.Role)
		}
		if err := add(l.KernelImpl); err != nil {
			return nil, err
		}
		o.drafter = true
	}
	if o.drafter {
		if err := o.gatherRegions(p.DraftLayers); err != nil {
			return nil, err
		}
	}
	if o.drafter && !p.Drafts.Enabled() {
		return nil, fmt.Errorf("layer 5 (operators): the plan states a drafter's forward and no speculation (Plan.Drafts)")
	}
	if o.drafter && (p.Drafts.Chain <= 0 || p.Drafts.TreeTopK > 0 || p.Drafts.BlockQueries > 0 && p.Drafts.BlockQueries < p.Drafts.Chain) {
		return nil, fmt.Errorf("layer 5 (operators): a drafter's forward is lowered for an autoregressive chain or a parallel block (Plan.Drafts %+v)", p.Drafts)
	}
	for i := range p.DraftLayers {
		if d := p.DraftLayers[i].DraftPart; !d.Valid() || d != plan.DraftBlock && p.Drafts.BlockQueries == 0 {
			return nil, fmt.Errorf("layer 5 (operators): plan draft entry %d runs in pass %q, which a drafter of %d block queries does not have", i, d, p.Drafts.BlockQueries)
		}
		o.context = o.context || p.DraftLayers[i].DraftPart == plan.DraftContext
	}
	for _, ls := range [][]plan.LoweredLayer{p.Forward, p.DraftLayers} {
		for i := range ls {
			l := &ls[i]
			if stated := l.When != (plan.StepWhen{}) || l.Ranks != 0; stated && (!l.When.Valid() || l.Ranks < 0 || roles[l.Role].Context != nil) {
				return nil, fmt.Errorf("layer 5 (operators): the %s entry of layer %d runs in steps %+v on 1/%d of the rows, which no operator lowers", l.Role, l.Layer, l.When, l.Ranks)
			}
		}
	}
	for _, k := range p.ForwardRows {
		if err := add(k); err != nil {
			return nil, err
		}
	}
	o.entryRow = map[*plan.LoweredLayer]facts.RowID{}
	for _, ls := range [][]plan.LoweredLayer{p.Forward, p.DraftLayers} {
		for i := range ls {
			if id, ok := o.rowOf[ls[i].KernelImpl]; ok {
				o.entryRow[&ls[i]] = id
			}
		}
	}
	o.classifyTokens()
	return o, nil
}

// gatherRegions records the gathered regions of one forward, the target's or the drafter's: its entries between a
// RoleDPGather and the RoleDPScatter after it, in one layer.
func (o *Lowerer) gatherRegions(layers []plan.LoweredLayer) error {
	var open *gather
	for i := range layers {
		l := &layers[i]
		switch {
		case l.Role == plan.RoleDPGather:
			if open != nil {
				return fmt.Errorf("layer 5 (operators): plan forward entry %d (layer %d) gathers inside a gathered region", i, l.Layer)
			}
			n := 1
			if l.Collective != nil {
				n = l.Collective.Group
			}
			if n < 2 {
				return fmt.Errorf("layer 5 (operators): plan forward entry %d (layer %d) gathers over %d ranks", i, l.Layer, n)
			}
			open = &gather{ranks: n, sampled: l.Shape.M == 1, layer: l.Layer}
			o.group = true
		case l.Role == plan.RoleDPScatter:
			if open == nil {
				return fmt.Errorf("layer 5 (operators): plan forward entry %d (layer %d) scatters with no gather open", i, l.Layer)
			}
			open = nil
		case open != nil:
			if l.Layer != open.layer {
				return fmt.Errorf("layer 5 (operators): the gathered region of layer %d is not scattered before layer %d", open.layer, l.Layer)
			}
			if o.gathered == nil {
				o.gathered = map[*plan.LoweredLayer]gather{}
			}
			o.gathered[l] = *open
		}
	}
	if open != nil {
		return fmt.Errorf("layer 5 (operators): the gathered region of layer %d is never scattered", open.layer)
	}
	return nil
}

// classifyTokens gives entries that differ only in their place in the model one token class: a role's
// Counts read the entry, the plan and the step's counts, and of the entry's place (Layer, Stage) only
// whether it is in a gathered region (gathered). Every other field, one added later included, tells
// two entries apart.
func (o *Lowerer) classifyTokens() {
	o.tokenClass = map[*plan.LoweredLayer]int{}
	var reps []*plan.LoweredLayer
	var gathers []gather
	for _, ls := range [][]plan.LoweredLayer{o.Plan.Forward, o.Plan.DraftLayers} {
		for i := range ls {
			e, g := new(plan.LoweredLayer), o.gathered[&ls[i]]
			*e = ls[i]
			e.Layer, e.Stage, e.Join, g.layer = 0, 0, false, 0
			at := 0
			for at < len(reps) && (gathers[at] != g || reps[at].KernelImpl != e.KernelImpl || !reflect.DeepEqual(reps[at], e)) {
				at++
			}
			if at == len(reps) {
				reps, gathers = append(reps, e), append(gathers, g)
			}
			o.tokenClass[&ls[i]] = at
		}
	}
}

// TokenClass is l's token class (op.TokenClasser).
func (o *Lowerer) TokenClass(l *plan.LoweredLayer) int { return o.tokenClass[l] }

// Rows are the rows the forward names, in first-use order.
func (o *Lowerer) Rows() []facts.Row { return o.rows }

// Handles is the drawn expert load (an expert-parallel experts entry prices its busiest rank, and
// any other refuses a drawn load), a trimmed tail, which the core states as a step of its own, and no other plan
// feature beyond a plain forward: drafts, micro-batching and launch changes are refused by the core. The data-parallel expert
// group's tokens (Batch.GroupTokens) are read by a forward that dispatches to one (RoleMoEDispatch:
// the dispatch, the experts and the combine run over them) or gathers the attention data-parallel
// group's rows (RoleDPGather), and refused by any other.
func (o *Lowerer) Handles() op.Feature {
	f := op.FeatureExpertLoad | op.FeatureTail
	if o.group {
		f |= op.FeatureGroupTokens
	}
	if o.drafter {
		f |= op.FeatureDrafts
	}
	return f
}

// GroupTokens is the tokens the data-parallel expert group of n ranks hands the experts this step:
// the batch's GroupTokens, or n times this rank's launch rows when the ranks run alike (0), never
// below this rank's own (kernel.Batch.GroupTokens).
func (o *Lowerer) GroupTokens(c *op.Counts, n int) int64 {
	t := o.Padded(c)
	if c.GroupTokens <= 0 {
		return int64(max(n, 1)) * t
	}
	return max(int64(c.GroupTokens), t)
}

// DecodeBounds: the operators read decoders' totals (count and context sum) and, where a compressor's kernel runs its work
// only for a token that ends a window (shapeflag.TritonCache), how many do.
func (o *Lowerer) DecodeBounds() ([]kernel.DecodeBound, bool) { return o.ends, true }

// WindowEnds is the bound that counts the tokens which end a window of ratio tokens.
func WindowEnds(ratio int) kernel.DecodeBound { return kernel.DecodeBound{Entry: ratio, Ends: true} }

// Ends is how many tokens of s end a window of ratio tokens. ok is false where the plan states no such bound.
func (o *Lowerer) Ends(s *op.Shape, ratio int) (n int64, ok bool) {
	i := slices.Index(o.ends, WindowEnds(ratio))
	if i < 0 {
		return 0, false
	}
	if i < len(s.Decodes.Bounded) {
		n += s.Decodes.Bounded[i]
	}
	if i < len(s.Verifies.Rows) {
		n += s.Verifies.Rows[i]
	}
	for _, r := range s.Prefill {
		n += int64((r.Computed+r.Scheduled)/ratio - r.Computed/ratio)
	}
	return n, true
}

// Passes: one target pass, no micro-batches; a parallel-block drafter's are its context pass, which
// runs whether or not a request drafts, then its block and its sequential head (op.PassContext to
// op.PassSequential).
func (o *Lowerer) Passes(c *op.Counts) (int, int) {
	if o.drafter && o.Plan.Drafts.BlockQueries > 0 {
		switch {
		case !c.SkipDrafts && (c.DraftRequests > 0 || c.DraftPaddedTokens > 0):
			return op.PassSequential, 0
		case o.context:
			return op.PassContext, 0
		}
		return 0, 0
	}
	if !o.drafter || c.SkipDrafts {
		return 0, 0
	}
	if c.DraftRequests == 0 && c.DraftPaddedTokens == 0 { // no request drafts: only a pass over the scheduled tokens runs
		if o.firstScheduled() {
			return min(o.Plan.Drafts.Chain, 1), 0
		}
		return 0, 0
	}
	return o.Plan.Drafts.Chain, 0
}

// firstScheduled is whether the drafter's first pass runs over the target's scheduled tokens
// (plan.FirstPassScheduled, or a parallel block's context pass), on the target's rows and contexts.
func (o *Lowerer) firstScheduled() bool {
	return o.Plan.Drafts.BlockQueries > 0 || o.Plan.Drafts.FirstPassRows == plan.FirstPassScheduled
}

// Row is the row of entry l.
func (o *Lowerer) Row(l *plan.LoweredLayer) facts.RowID {
	if id, ok := o.entryRow[l]; ok {
		return id
	}
	return o.rowOf[l.KernelImpl] // an entry the plan does not hold: a caller's own copy
}

// RowOK is the row of library and variant among the forward's rows, false where the plan names none.
func (o *Lowerer) RowOK(library, variant string) (facts.RowID, bool) {
	id, ok := o.byLV[[2]string{library, variant}]
	if a, aliased := o.Aliases[[2]string{library, variant}]; !ok && aliased {
		id, ok = o.byLV[a]
	}
	return id, ok
}

// RowFor is RowOK with an error for a row the plan does not name.
func (o *Lowerer) RowFor(library, variant string) (facts.RowID, error) {
	id, ok := o.RowOK(library, variant)
	if !ok {
		return 0, fmt.Errorf("layer 5 (operators): the plan's forward names no row %s %s", library, variant)
	}
	return id, nil
}

// RowIn is RowFor for a launch of entry l: l's role's alias of library and variant first.
func (o *Lowerer) RowIn(l *plan.LoweredLayer, library, variant string) (facts.RowID, error) {
	if a, ok := o.RoleAliases[l.Role][[2]string{library, variant}]; ok {
		if id, ok := o.byLV[a]; ok {
			return id, nil
		}
		return 0, fmt.Errorf("layer 5 (operators): the plan's forward names no row %s %s (the %s role's row for %s %s)", a[0], a[1], l.Role, library, variant)
	}
	return o.RowFor(library, variant)
}

// Stands is whether l's row is library and variant's, or the engine's row Aliases maps them to.
func (o *Lowerer) Stands(l *plan.LoweredLayer, library, variant string) bool {
	if l.KernelImpl.Library == library && l.KernelImpl.Variant == variant {
		return true
	}
	a, ok := o.Aliases[[2]string{library, variant}]
	return ok && a == [2]string{l.KernelImpl.Library, l.KernelImpl.Variant}
}

// gather is a gathered region's group: its ranks, whether it gathers the sampled rows (one a
// request) or the step's tokens, and its layer.
type gather struct {
	ranks   int
	sampled bool
	layer   int
}

// Gathered is the counts an entry of a gathered region runs at: the group's rows in place of this
// rank's (GroupTokens of the ranks, or the ranks' sampled rows, n x Requests), with no pad rows of
// its own; c itself elsewhere.
func (o *Lowerer) Gathered(l *plan.LoweredLayer, c *op.Counts) *op.Counts {
	g, ok := o.gathered[l]
	if !ok {
		return c
	}
	return o.GatheredRows(c, g.ranks, g.sampled)
}

// GatheredRows is c with the rows of an n-rank gather: the group's tokens (GroupTokens), or n x
// Requests sampled rows, each also the step's requests.
func (o *Lowerer) GatheredRows(c *op.Counts, n int, sampled bool) *op.Counts {
	cc := *c
	rows := o.GroupTokens(c, n)
	if sampled {
		rows = int64(n * c.Requests)
	}
	cc.Tokens, cc.Padded, cc.PadTokens, cc.GroupTokens = int(rows), int(rows), 0, 0
	cc.Requests = n * c.Requests
	if c.Pass > 0 {
		cc.DraftRequests, cc.DraftPaddedTokens = int(rows), 0 // Padded reads a drafter's pass's rows here
	}
	return &cc
}

// Counts is l's token-count problems.
func (o *Lowerer) Counts(l *plan.LoweredLayer, c *op.Counts, dst []op.Problem) ([]op.Problem, error) {
	r := roles[l.Role]
	if r.Counts == nil || l.When.FirstPass && c.Pass > 1 || l.When.LaterPasses && c.Pass <= 1 {
		return dst, nil
	}
	if o.replays(c) {
		cc := *c
		cc.Launch = plan.LaunchGraph
		c = &cc
	}
	ranks := c.RowRanks
	if l.Ranks > 1 {
		cc := *c
		cc.RowRanks = l.Ranks
		c = &cc
	}
	block := o.Plan.Drafts.BlockQueries > 0
	if c.Pass > 0 && (!block || c.Pass != op.PassContext) || c.Pass == 0 && c.SampledRows > c.Requests && samples(l) {
		cc := *c
		if c.Pass > 0 {
			cc.Requests = c.DraftRequests // a drafter's pass runs for its drafting requests
			if block {
				if c.Pass == op.PassBlock && sampledRoles[l.Role] {
					cc.Requests *= o.Plan.Drafts.Chain // the head samples a block's draft rows
				}
				cc.GroupTokens, cc.ExpertRankTokens = 0, 0 // the target's rows; the group's ranks draft alike
			} else if o.shares(l) && (c.Pass > 1 || !o.firstScheduled()) {
				cc.GroupTokens = o.groupDrafts(c, c.GroupTokens)
				cc.GroupAlikeTokens = o.groupDrafts(c, c.GroupAlikeTokens)
			}
		} else {
			cc.Requests = c.SampledRows // the head of a verify samples every verified row
		}
		c = &cc
	}
	c = o.Gathered(l, c)
	if l.When != (plan.StepWhen{}) {
		rows := *c // the rows the entry's layer holds: a data-parallel group's where the layer gathers them
		rows.RowRanks = ranks
		if !l.When.Holds(c.Prompt, o.Padded(&rows)) {
			return dst, nil
		}
	}
	n := len(dst)
	dst, err := r.Counts(o, l, c, dst)
	o.lane(l, o.Padded(c), dst[n:])
	if n < len(dst) && l.Linked > 0 && c.Launch == plan.LaunchGraph && o.Padded(c) <= int64(l.Linked) {
		dst[n].Desc.Shape.Linked = true
	}
	return dst, err
}

// replays is whether c is a drafter's pass that replays a graph where the step does not (plan.DraftPolicy.LaterPassesCaptured).
func (o *Lowerer) replays(c *op.Counts) bool {
	return c.Pass > 1 && o.Plan.Drafts.LaterPassesCaptured && c.Launch != plan.LaunchGraph && c.DraftRequests <= int(max(o.Plan.Graphs.Ceiling, o.Plan.Graphs.DrafterCeiling))
}

// sampledRoles are the roles whose rows are the step's sampled rows (op.Counts.SampledRows).
var sampledRoles = map[string]bool{plan.RoleLMHead: true, plan.RoleLogitsGather: true, plan.RoleGreedySampler: true, plan.RoleSampler: true}

// samples is whether l runs over the step's sampled rows: the head's roles, and the gather and scatter of its rows.
func samples(l *plan.LoweredLayer) bool {
	return sampledRoles[l.Role] || (l.Role == plan.RoleDPGather || l.Role == plan.RoleDPScatter) && l.Shape.M == 1
}

// shares is whether l runs over the rows an attention data-parallel group gathers, or gathers or scatters them.
func (o *Lowerer) shares(l *plan.LoweredLayer) bool {
	_, ok := o.gathered[l]
	return ok || l.Role == plan.RoleDPGather || l.Role == plan.RoleDPScatter
}

// groupDrafts is the rows the group brings to a drafter's pass of one row a request, of the t tokens it brought to the
// target's: the other ranks' requests schedule as many tokens each as this rank's.
func (o *Lowerer) groupDrafts(c *op.Counts, t int) int {
	if t <= 0 || c.Tokens <= 0 {
		return t
	}
	return (t*c.DraftRequests + c.Tokens - 1) / c.Tokens
}

// lane puts an entry's problems on its plan stream (plan.LoweredLayer.Stream) when the step's
// padded tokens (at the capture bucket, Padded) are within its StreamMaxTokens; a problem a role already put on a stream keeps it.
func (o *Lowerer) lane(l *plan.LoweredLayer, padded int64, ps []op.Problem) {
	if l.Stream <= 0 || (l.StreamMaxTokens > 0 && padded > int64(l.StreamMaxTokens)) {
		return
	}
	for i := range ps {
		if ps[i].Stream == 0 {
			ps[i].Stream = uint8(l.Stream)
		}
	}
}

// ContextKey is l's role's key of what its context problems read of s (op.ContextKeyer).
func (o *Lowerer) ContextKey(l *plan.LoweredLayer, s *op.Shape) (op.ContextKey, bool) {
	r := roles[l.Role]
	if r.Key == nil {
		return op.ContextKey{}, false
	}
	return r.Key(o, l, s)
}

// classBits are the bits of a role's own class; the role's ordinal is above them, so two roles'
// context problems never share a class.
const classBits = 40

// ContextClass is l's class: by role and the geometry the role's class function reads.
func (o *Lowerer) ContextClass(l *plan.LoweredLayer) int {
	r := roles[l.Role]
	if r.Context == nil {
		return -1
	}
	return r.ordinal<<classBits | r.Class(l)&(1<<classBits-1)
}

// Context is l's context problems.
func (o *Lowerer) Context(l *plan.LoweredLayer, s *op.Shape, dst []op.Problem) ([]op.Problem, error) {
	r := roles[l.Role]
	if r.Context == nil {
		return dst, nil
	}
	if o.replays(&s.Counts) {
		ss := *s
		ss.Launch = plan.LaunchGraph
		s = &ss
	}
	n := len(dst)
	dst, err := r.Context(o, l, s, dst)
	o.lane(l, o.Padded(&s.Counts), dst[n:])
	return dst, err
}

// Padded is the token count the step's graphed launches run at: the padded tokens rounded up to
// the plan's capture bucket for a graphed or piecewise step (DESIGN_R4 §3), else the padded
// tokens.
//
// Under speculation the drafter's passes after one over the scheduled tokens run one row per
// drafting request, or the drafter's agreed width (DraftPaddedTokens) when larger, and a parallel
// block's pass its queries for each; a target pass
// keyed by batch size (plan.GraphByBatch) that verifies (width rows for every drafting request)
// runs width rows for each request of the bucket.
//
// An entry whose rows are split over ranks (Counts.RowRanks) runs its share of that count, rounded up.
func (o *Lowerer) Padded(c *op.Counts) int64 {
	t := o.padded(c)
	if n := int64(c.RowRanks); n > 1 {
		t = (t + n - 1) / n
	}
	return t
}

func (o *Lowerer) padded(c *op.Counts) int64 {
	t, per := int64(c.Padded), int64(1)
	if c.Pass > 0 && (c.Pass != 1 || !o.firstScheduled()) {
		t = int64(max(c.DraftPaddedTokens, c.DraftRequests))
		if q := o.Plan.Drafts.BlockQueries; q > 0 { // the agreed width is the block's, of q rows a request
			t = int64(max((c.DraftPaddedTokens+q-1)/q, c.DraftRequests))
			if c.Pass == op.PassBlock && o.Plan.Graphs.Mode == plan.GraphByBatch {
				per = int64(q)
			} else if c.Pass == op.PassBlock {
				t = max(int64(c.DraftPaddedTokens), t*int64(q))
			}
		}
	} else if w := int64(o.Plan.Drafts.Chain + 1); o.drafter && o.Plan.Graphs.Mode == plan.GraphByBatch && w > 1 && c.DraftRequests > 0 &&
		int64(c.Tokens) == int64(c.DraftRequests)*w && t%w == 0 {
		t, per = t/w, w
	}
	if c.Launch == plan.LaunchEager {
		return t * per
	}
	b := o.Plan.Graphs.Buckets
	if i := sort.Search(len(b), func(i int) bool { return int64(b[i]) >= t }); i < len(b) {
		return int64(b[i]) * per
	}
	return t * per
}

// GraphFlag is motifs.FlagGraph for a launch of l in a step launching as c: an entry marked
// Eager never runs in a graph; the others run in one unless the step is eager.
func GraphFlag(l *plan.LoweredLayer, launch plan.Launch) uint32 {
	if l.Eager || launch == plan.LaunchEager {
		return 0
	}
	return motifs.FlagGraph
}
