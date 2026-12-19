// Original to blis. EXPERIMENTAL (substrate/registry/experiments/invariance/DESIGN_R4.md §2, Layer 5).

// Package op is Layer 5 of the layered step model: operators. The set is closed (GEMM, MoE
// stages, attention families, norm and elementwise fusions, embedding, LM head, sampling,
// collectives); Lower(op, OpShape) -> []ProblemDesc is shape arithmetic, one problem per
// launch, in stream order. An operator the set lacks is refused at construction, naming it.
//
// Attention is the one operator whose cost depends on every request of a batch. Its shape is not
// the batch but the sufficient statistics its motif declares (Stats): exact integer totals the
// engine maintains from batch deltas (DESIGN_R4 §3.2). Bucketing that changes a value is not
// allowed; a cost that needs per-request detail declares a per-request statistic instead.
package op

import (
	"github.com/inference-sim/inference-sim/substrate/kernel/v2/dispatch"
	"github.com/inference-sim/inference-sim/substrate/kernel/v2/facts"
)

// Kind is an operator of the closed set.
type Kind uint8

// The operators.
const (
	KindNone Kind = iota
	KindGEMM
	KindGroupedGEMM
	KindMoERoute
	KindMoEDispatch
	KindMoEExperts
	KindMoECombine
	KindAttention
	KindNormFusion
	KindElementwise
	KindEmbedding
	KindLMHead
	KindSampling
	KindCollective
	KindPrepare
	numKinds
)

// Valid reports whether k is an operator of the set.
func (k Kind) Valid() bool { return k > KindNone && k < numKinds }

// Keying is what an operator's cost depends on besides its constants, which decides its memo
// (DESIGN_R4 §3.2): the step's token count, its request count, or the attention statistics.
type Keying uint8

// The keyings.
const (
	ByTokens Keying = iota
	ByRequests
	ByStats
)

// Dims are an operator's constants: model dimensions (hidden, intermediate, heads, KV heads, head
// size, experts, top-k, ...) as its lowering reads them, by position. Comparable.
type Dims [8]int64

// Op is one operator instance of a step program.
type Op struct {
	Kind   Kind
	Keying Keying
	Dims   Dims
	// Variant is a per-kind form (a fused-norm pattern, an attention family) as Layer 5 numbers it.
	Variant uint16
}

// Stat names one exact integer statistic of a batch.
type Stat uint8

// The statistics an attention motif may declare.
const (
	StatRequests Stat = iota
	StatTokens
	StatDecodeRequests
	StatDecodeTokens
	StatPrefillRequests
	StatPrefillTokens
	StatSumContext
	StatSumPrefillContext
	StatMaxContext
	StatSumCTAs
	NumStats
)

// Stats are a batch's sufficient statistics, by Stat. Comparable (a memo key once masked to the
// statistics an operator declares).
type Stats [NumStats]int64

// Mask keeps the statistics in decl and zeroes the rest, so two batches equal on what an
// operator reads share its memo entry.
func (s Stats) Mask(decl []Stat) Stats {
	var out Stats
	for _, d := range decl {
		out[d] = s[d]
	}
	return out
}

// OpShape is what an operator is lowered at: the step's token and request counts and, for a
// ByStats operator, its masked statistics.
type OpShape struct {
	T, B  int64
	Stats Stats
}

// Problem is one launch of a lowered operator: the library and stream it runs on and the problem.
type Problem struct {
	Lib    facts.Lib
	Stream uint8
	Desc   dispatch.ProblemDesc
}

// Lowerer is Layer 5's interface: Lower(op, OpShape) -> []ProblemDesc, per stream, in order.
// It appends to dst and returns it, so the caller owns the buffer. Declares names the statistics
// a ByStats operator reads (nil for the others).
type Lowerer interface {
	Lower(o Op, s OpShape, dst []Problem) ([]Problem, error)
	Declares(o Op) []Stat
}

// Only keeps the count a keying reads (T for ByTokens, B for ByRequests) and zeroes the rest, so
// the shape an operator is lowered at is exactly its memo key.
func (s OpShape) Only(k Keying) OpShape {
	switch k {
	case ByTokens:
		return OpShape{T: s.T}
	case ByRequests:
		return OpShape{B: s.B}
	}
	return OpShape{Stats: s.Stats}
}
