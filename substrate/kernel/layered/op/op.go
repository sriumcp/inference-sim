// Original to blis. EXPERIMENTAL (substrate/registry/experiments/invariance/DESIGN_R4.md §2,
// Layer 5, §3). Reworked after the W2 review (findings 2, 3, 4, 5, 6, 11): the step's counts carry
// every batch field an operator may read, problems name their own kernel row, and the plan's
// draft passes, micro-batches and launch changes reach the operators or are refused.

// Package op is Layer 5 of the layered step-pricing core: operators. It turns one of the plan's
// lowered layers (plan.LoweredLayer) and the step into the problems the layer's kernels run, each
// on a stream and naming its kernel_impls row. Shape arithmetic only: no time, no θ, no engine
// vocabulary.
package op

import (
	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/contracts/kernel"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/dispatch"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/facts"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif"
)

// Counts are the step as a token-count operator sees it: every count the batch states and the
// core derives, and nothing per request. It is comparable, and it is the whole key of the step's
// token-count prices (a token-count problem's descriptor is a function of Counts and its layer
// alone), so a field an operator reads that is missing here would be a memo defect; the key
// perturbation test enumerates kernel.Batch's fields against it (DESIGN_R4 §2.5.3).
type Counts struct {
	// Tokens is the batch's scheduled tokens (kernel.Batch.Tokens), Padded the count the
	// launches run at (kernel.Batch.PaddedTokens: Tokens plus PadTokens), Requests its requests.
	Tokens, Padded, Requests int
	// PadTokens are the data-parallel lockstep's pad rows (kernel.Batch.PadTokens).
	PadTokens int
	// GroupTokens is the tokens the data-parallel group hands the shared experts
	// (kernel.Batch.GroupTokens; 0: the ranks run alike).
	GroupTokens int
	// GroupAlikeTokens are the group's rows that route alike, one pattern
	// (kernel.Batch.GroupAlikeTokens; 0: none).
	GroupAlikeTokens int
	// ExpertRankTokens is the drawn most-loaded expert rank's tokens (kernel.Batch.ExpertRankTokens:
	// drawn upstream from a named stream, never by the core; 0: evenly loaded).
	ExpertRankTokens int
	// DraftPaddedTokens and SkipDrafts are the drafter's launch width and whether it proposes.
	DraftPaddedTokens int
	SkipDrafts        bool
	// DraftRequests is the requests the drafter's passes run for this step (the core's count of the
	// decoders and the listed requests that draft; 0 when the plan does not speculate).
	DraftRequests int
	// SampledRows is the rows the head samples when more than one a request: a speculative verify
	// samples every row it verifies (0: one a request).
	SampledRows int
	// Prompt is whether the step runs prompt tokens, stated only for a plan whose entries ask
	// (plan.LoweredLayer.When); RowRanks above 1 is the ranks an operator's rows are split over
	// (plan.LoweredLayer.Ranks), which the lowerer sets for the entry and the core never does.
	Prompt   bool
	RowRanks int
	// TailFrom is the first layer of the trimmed tail (0: none); TailTokens the rows the tail runs
	// (each request's TailRows, or Scheduled where it states none); TailPadTokens its pad.
	TailFrom, TailTokens, TailPadTokens int
	// SMBudget is the SMs the step may use (kernel.Batch.SMBudget; 0: the chip's).
	SMBudget int
	// Launch is how this step launches (the plan's graph policy applied to it), and LaunchDelta
	// the per-layer launch change the plan's fused kernels make at this step's size
	// (plan.LaunchChange.PerLayer; 0: none).
	Launch      plan.Launch
	LaunchDelta int
	// Pass is 0 for the target's forward and p >= 1 for the drafter's p-th pass; Microbatch is
	// the micro-batch (0 to Microbatches-1) of a micro-batched step (Microbatches 0 or 1: none).
	Pass, Microbatch, Microbatches int
}

// The passes (Counts.Pass) of a drafter that drafts a block in parallel (plan.DraftPolicy.BlockQueries):
// PassContext runs its plan.DraftContext entries over the target's scheduled tokens, PassBlock its
// block's, and PassSequential its plan.DraftSequential ones, Chain times.
const (
	PassContext = 1 + iota
	PassBlock
	PassSequential
)

// Shape is the step as a context operator (attention) sees it: its counts, the decode
// classifier, and the contexts as exact totals. Decodes holds the batch's steady decoders and
// every listed one-token decode, folded in by the core, so a decoder prices the same listed or
// as totals; Prefill holds the other listed requests. Both share the core's scratch: read-only.
type Shape struct {
	Counts
	// DecodeThreshold selects a request's attention kernel (kernel.Batch.DecodeThreshold).
	DecodeThreshold int
	Decodes         kernel.DecodeTotals
	Prefill         []kernel.ReqShape
	// Verifies are the batch's speculative verifies stated by width totals (kernel.Batch.Decodes at
	// a RowWidth above one): Count requests each scheduling Width rows on a context it has computed,
	// Context the sum of their contexts after the verify, Longest the longest. An operator prices
	// them exactly as it prices the same requests listed in Prefill (Scheduled Width, Computed the
	// context less Width): its sums over Prefill are order-free whole numbers, so the two agree bit
	// for bit. Only Count, Width, Context and Longest are meaningful; Bounded, Rows and Draft are not
	// read by any operator (a listed verify reads no bound). Zero Count: none.
	Verifies kernel.DecodeTotals
}

// ContextKey summarizes what a layer's context problems read of a step's Shape.
type ContextKey [10]int64

// ContextKeyer is an optional Lowerer: ContextKey is, where it has one, a key of everything l's
// context problems read of s besides the step's dispatch context (launch, SMs, options): two
// shapes with equal keys give equal Context(l, s). The core then remembers a class's priced terms
// across steps by key, exactly, in a bounded table; without a key the class is lowered and priced
// every step (DESIGN_R4 §3).
type ContextKeyer interface {
	ContextKey(l *plan.LoweredLayer, s *Shape) (ContextKey, bool)
}

// TokenClasser is an optional Lowerer: two entries of equal TokenClass have equal Counts at every
// step, problem for problem, so the core lowers and prices a class once a step whatever the plan's
// depth. Without it every entry is a class of its own.
type TokenClasser interface {
	TokenClass(l *plan.LoweredLayer) int
}

// Problem is one problem a layer runs: its kernel_impls row (an index into Lowerer.Rows), its
// descriptor (the dispatch and token-price key), what it reads of the contexts (context problems
// only), and the device stream it runs on (streams of one model layer overlap: the composer's
// lanes). A price's host share (launches, framework ops) runs on the step's host channel
// (DESIGN_R4 §4), not on a stream.
type Problem struct {
	Row    facts.RowID
	Desc   dispatch.ProblemDesc
	Load   motif.Load
	Stream uint8
}

// Feature is a plan or batch feature a step may use that only operators can price. A plan that
// uses a feature the operators do not handle is refused at construction, naming Layer 5; a batch
// that does, at step time. Nothing is skipped silently.
type Feature uint32

// The features.
const (
	// FeatureDrafts: the plan's drafter (Drafts, DraftLayers) and the batch's draft fields.
	FeatureDrafts Feature = 1 << iota
	// FeatureMicrobatch: the plan's micro-batching (two-batch overlap).
	FeatureMicrobatch
	// FeatureLaunches: the plan's launch changes (Launches).
	FeatureLaunches
	// FeatureTail: the batch's trimmed tail (TailFrom, TailPadTokens, TailRows).
	FeatureTail
	// FeatureGroupTokens: the batch's data-parallel expert group count (GroupTokens).
	FeatureGroupTokens
	// FeatureExpertLoad: the batch's drawn expert load (ExpertRankTokens).
	FeatureExpertLoad
)

// Lowerer is Layer 5's interface. Its problems are split by what their descriptors depend on:
// Counts lowers the token-count problems (a function of the layer and the counts alone, memoized
// per step), Context the problems that read the contexts (priced every step, DESIGN_R4 §3).
// Problems are appended to dst in launch order. A primitive with no rule is an error naming
// Layer 5.
type Lowerer interface {
	// Rows are the kernel_impls rows the problems name, in RowID order (the engine's table,
	// Layer 6 data). Each is a launch's own row: a layer's rotary, KV write and norm name theirs.
	Rows() []facts.Row
	// Handles is the features the operators price.
	Handles() Feature
	// DecodeBounds are the bounds the context problems sum over decoders (kernel.DecodeTotaler),
	// and whether they can price decoders from totals.
	DecodeBounds() ([]kernel.DecodeBound, bool)
	// Passes is how many drafter passes and micro-batches a step of these counts runs (0 and 1
	// where the plan has neither): the operators read the plan's drafter and its micro-batch rule.
	Passes(c *Counts) (draftPasses, microbatches int)
	Counts(l *plan.LoweredLayer, c *Counts, dst []Problem) ([]Problem, error)
	// ContextClass is l's context class, or -1 when l has no context problems (read once, at
	// construction). Layers of one class have the same context problems for every step:
	// Context(l1, s) equals Context(l2, s) for every s, so the core lowers and prices a class once a
	// step (and pass and micro-batch) and gives its terms to every layer of the class. An operator
	// whose context problems read anything of the layer beyond what the class fixes (its index,
	// against s.TailFrom) gives such layers classes of their own.
	ContextClass(l *plan.LoweredLayer) int
	Context(l *plan.LoweredLayer, s *Shape, dst []Problem) ([]Problem, error)
}
