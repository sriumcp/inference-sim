package latencykernel

import (
	"slices"

	"github.com/inference-sim/inference-sim/substrate/contracts/kernel"
	"github.com/inference-sim/inference-sim/substrate/contracts/spec/model"

	"github.com/inference-sim/inference-sim/substrate/kernel/internal/price"
)

// decodeBoundsState is the kernel's answer to DecodeBounds, computed once its plan, layout and
// drafting are settled (the end of newOnce).
type decodeBoundsState struct {
	bounds []kernel.DecodeBound
	ok     bool
	// drafting is whether the totals the kernel prices are a drafting deployment's, which a
	// caller states with their drafter's pass (DraftDecodeBounds).
	drafting bool
}

// DecodeBounds is the bounds this kernel sums over one-token decode requests, the list a
// caller states kernel.DecodeTotals.Bounded against, and whether it can price decodes from
// totals at all.
//
// It can when every per-request term it sums over a decode is a whole number: the context,
// min(ctx, W), ceil(ctx / E) and min(ceil(ctx / E), k). It cannot -- ok is false and a caller
// lists every request in Batch.Reqs -- when a term is not: a compressed read without a stated
// cache (ctx / ratio), a chunked-local layer's position within its chunk, the decode-context and
// prefill-context shards (a rank's share of each request), and the paths that walk requests one
// by one for other reasons (pipeline stages, a drafter, adaptive verification). A drafting
// deployment's totals are read through DraftDecodeBounds instead: under an autoregressive drafter
// (EAGLE, MTP) the verify rows are stated by width (DecodeTotals.Width, Rows) and the drafter's
// passes by their own totals (DecodeTotals.Draft), and the bounds include the drafter's layers'.
// The list may name a bound no step reads; it never omits one a step reads (decodeTerm panics on
// one).
func (k *Kernel) DecodeBounds() (bounds []kernel.DecodeBound, ok bool) {
	if k.decodes.drafting {
		return nil, false
	}
	return k.decodes.bounds, k.decodes.ok
}

// DraftDecodeBounds implements kernel.DraftTotaler: DecodeBounds for a drafting deployment, whose
// caller states its verifies by width totals with the drafter's pass (DecodeTotals.Draft). A
// kernel that does not draft answers as DecodeBounds.
func (k *Kernel) DraftDecodeBounds() (bounds []kernel.DecodeBound, ok bool) {
	return k.decodes.bounds, k.decodes.ok
}

func (k *Kernel) initDecodeBounds() {
	k.decodes = decodeBoundsState{drafting: k.speculating}
	if k.layout.DCP > 1 || k.layout.PCP > 1 || k.adaptive != nil {
		// Pipeline stages (PP > 1) price from totals: every stage reads the one step shape
		// (stagedStepTime), and the stages' layers are the plan's, split.
		return
	}
	d := k.plan.Draft
	if k.speculating && d != nil && d.Drafting != model.DraftingAutoregressive && d.Drafting != model.DraftingParallelBlock {
		return
	}
	if k.speculating && d != nil && d.Drafting == model.DraftingParallelBlock && !headsUnbounded(d) {
		// A parallel-block drafter's pass runs its block of queries (DraftWidth) and its heads the
		// drafts, or one row, only: priceDraft restates the pass's totals at the heads' widths
		// (atWidth), which keeps the count and the context and no bounded term, so a head that
		// reads one cannot be priced from them.
		return
	}
	var bs []kernel.DecodeBound
	add := func(b kernel.DecodeBound) {
		if !slices.Contains(bs, b) {
			bs = append(bs, b)
		}
	}
	// statedReadBytes' terms, per cache.
	cacheBounds := func(caches []price.PlannedCache, topk, window int) {
		for _, c := range caches {
			switch c.Kind {
			case model.CacheWindow:
				add(kernel.DecodeBound{Entry: 1, Cap: max(c.Window, window)})
			case model.CacheKV, model.CacheIndex:
				add(kernel.DecodeBound{Entry: c.EntryTokens(), Cap: topk})
			}
		}
	}
	// layers adds the bounds of a stack priced with kv as its caches' views, and reports whether
	// every term it sums is a whole number.
	layers := func(ls []price.PlannedLayer, kv []layerKV) bool {
		for i := range ls {
			l := &ls[i]
			if l.AttnChunk > 0 {
				return false
			}
			cacheBounds(l.AttnCaches, l.AttnIndexTopK, l.AttnWindow)
			if i < len(kv) && !kv[i].stated && readBounded(l) {
				// selectedKVTokensFor: a whole number only without a compression ratio.
				if l.AttnCompressRatio > 1 {
					return false
				}
				if l.AttnWindow > 0 {
					add(kernel.DecodeBound{Entry: 1, Cap: l.AttnWindow})
				}
				if l.AttnIndexTopK > 0 {
					add(kernel.DecodeBound{Entry: 1, Cap: l.AttnIndexTopK})
				}
			}
			for _, a := range l.Attentions {
				if a.Chunk > 0 {
					return false
				}
				if a.Window > 0 {
					add(kernel.DecodeBound{Entry: 1, Cap: a.Window}) // StepFLOPs' queryKeyPairs
				}
				cacheBounds(a.Caches, 0, 0)
			}
		}
		return true
	}
	if !layers(k.plan.Layers, k.layerKV) {
		return
	}
	if k.speculating && d != nil {
		// The drafter's stacks, priced on the verify's shape (its context stack and first pass)
		// and on its own pass's (DecodeTotals.Draft).
		one := []price.PlannedLayer{d.Embedding, d.Head, d.SequentialHead}
		if !layers(d.Layers, k.draftLayerKV) || !layers(d.Context, k.draftContextKV) || !layers(one, nil) {
			return
		}
	}
	k.decodes.bounds, k.decodes.ok = bs, true
}

// DraftWidth implements kernel.DraftTotaler: the rows a drafter's pass schedules for each request,
// one for an autoregressive drafter and its block of queries (blockQueries, num_query_per_req,
// dflash/config.py:104-107@3b3ffc97) for a parallel-block one; zero for a kernel that does not
// draft.
func (k *Kernel) DraftWidth() int {
	if !k.speculating || k.plan.Draft == nil {
		return 0
	}
	if k.plan.Draft.Drafting == model.DraftingParallelBlock {
		return k.blockQueries()
	}
	return 1
}

// headsUnbounded reports whether the drafter's heads (Head, SequentialHead) run no attention, so
// no bounded term of a decode's context reaches them: their price from totals reads the count,
// the rows and the context only.
func headsUnbounded(d *price.DraftPlan) bool {
	for _, l := range []price.PlannedLayer{d.Head, d.SequentialHead} {
		if l.Count > 0 && (len(l.AttnCaches) > 0 || len(l.Attentions) > 0 || l.AttnWindow > 0 || l.AttnIndexTopK > 0 || l.AttnChunk > 0) {
			return false
		}
	}
	return true
}

// atWidth is totals t restated for rows of width w over the same requests at the same computed
// tokens: the count, and the context and longest context moved by the width's difference. Its
// bounded terms are zero, aligned with t's: only a layer that reads none is priced from it
// (headsUnbounded), and the delta pricing law (TestDeltaBatchesPriceAsTheirFullForms) holds that.
func atWidth(t *kernel.DecodeTotals, w int) kernel.DecodeTotals {
	dw := w - t.RowWidth()
	out := kernel.DecodeTotals{Count: t.Count, Context: t.Context + int64(t.Count*dw), Longest: t.Longest + dw,
		Bounded: make([]int64, len(t.Bounded))}
	if w > 1 {
		out.Width = w
		out.Rows = make([]int64, len(t.Bounded))
	}
	return out
}

// rowTerm is the sum of bound b's Term over every scheduled row of the decodes the step states by
// totals: the row j of a request of computed tokens c reads up to c+1+j (queryKeyPairs' count).
func (s *stepShape) rowTerm(b kernel.DecodeBound) float64 {
	d := s.decodes
	w := d.RowWidth()
	if d.Count == 0 || w == 1 {
		return s.decodeTerm(b)
	}
	if b.Entry == 1 && b.Cap == 0 {
		// The sum over rows c+1 .. c+w of a request whose context is c+w.
		return float64(int64(w)*d.Context - int64(d.Count)*int64(w*(w-1)/2))
	}
	if i := slices.Index(s.decodeBounds, b); i >= 0 && i < len(d.Rows) {
		return float64(d.Rows[i])
	}
	panic("latencykernel: a step reads a decode bound DecodeBounds does not declare")
}

// decodeTerm is the sum of bound b's Term over the decodes the step states by totals.
func (s *stepShape) decodeTerm(b kernel.DecodeBound) float64 {
	if s.decodes.Count == 0 {
		return 0
	}
	if b.Entry == 1 && b.Cap == 0 {
		return float64(s.decodes.Context)
	}
	if i := slices.Index(s.decodeBounds, b); i >= 0 && i < len(s.decodes.Bounded) {
		return float64(s.decodes.Bounded[i])
	}
	panic("latencykernel: a step reads a decode bound DecodeBounds does not declare")
}

// statedReadBytesTotal is statedReadBytes summed over the decodes the step states by totals.
func (k *Kernel) statedReadBytesTotal(s *stepShape, caches []price.PlannedCache, topk, window int) float64 {
	if s.decodes.Count == 0 {
		return 0
	}
	var total float64
	for _, c := range caches {
		switch c.Kind {
		case model.CacheWindow:
			total += s.decodeTerm(kernel.DecodeBound{Entry: 1, Cap: max(c.Window, window)}) * float64(c.EntryBytes)
		case model.CacheKV, model.CacheIndex:
			total += s.decodeTerm(kernel.DecodeBound{Entry: c.EntryTokens(), Cap: topk}) * float64(c.EntryBytes)
		}
	}
	return total
}

// selectedKVTokensTotal is selectedKVTokensFor summed over the decodes the step states by
// totals, for a layer DecodeBounds admits (no chunk, no compression ratio).
func (s *stepShape) selectedKVTokensTotal(l *price.PlannedLayer) float64 {
	var sel float64
	if l.AttnWindow > 0 {
		sel += s.decodeTerm(kernel.DecodeBound{Entry: 1, Cap: l.AttnWindow})
	}
	if l.AttnIndexTopK > 0 {
		sel += s.decodeTerm(kernel.DecodeBound{Entry: 1, Cap: l.AttnIndexTopK})
	}
	return sel
}

// checkDecodes refuses a batch that states decodes by totals this kernel cannot price, or
// states them against a different list of bounds.
func (k *Kernel) checkDecodes(b kernel.Batch) {
	if b.Decodes.Count == 0 {
		return
	}
	bounds, ok := k.DraftDecodeBounds()
	if !ok {
		panic("latencykernel: a batch states decodes by totals to a kernel that declares it cannot price them")
	}
	if b.DecodeThreshold < 1 {
		panic("latencykernel: a batch states one-token decodes with a decode threshold below one, which prices them as prefills")
	}
	d := b.Decodes
	if len(d.Bounded) != len(bounds) || d.RowWidth() > 1 && len(d.Rows) != len(bounds) {
		panic("latencykernel: a batch's decode totals do not align with the kernel's declared bounds")
	}
	if d.RowWidth() > b.DecodeThreshold {
		panic("latencykernel: a batch states decodes by totals wider than its decode threshold, which prices them as prefills")
	}
}
