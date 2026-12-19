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
// by one for other reasons (pipeline stages, a drafter, adaptive verification). The list may
// name a bound no step reads; it never omits one a step reads (decodeTerm panics on one).
func (k *Kernel) DecodeBounds() (bounds []kernel.DecodeBound, ok bool) {
	return k.decodes.bounds, k.decodes.ok
}

func (k *Kernel) initDecodeBounds() {
	k.decodes = decodeBoundsState{}
	if k.layout.DCP > 1 || k.layout.PCP > 1 || k.layout.PP > 1 || k.adaptive != nil || k.speculating {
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
	for i := range k.plan.Layers {
		l := &k.plan.Layers[i]
		if l.AttnChunk > 0 {
			return
		}
		cacheBounds(l.AttnCaches, l.AttnIndexTopK, l.AttnWindow)
		if i < len(k.layerKV) && !k.layerKV[i].stated && readBounded(l) {
			// selectedKVTokensFor: a whole number only without a compression ratio.
			if l.AttnCompressRatio > 1 {
				return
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
				return
			}
			if a.Window > 0 {
				add(kernel.DecodeBound{Entry: 1, Cap: a.Window}) // StepFLOPs' queryKeyPairs
			}
			cacheBounds(a.Caches, 0, 0)
		}
	}
	k.decodes.bounds, k.decodes.ok = bs, true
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
	bounds, ok := k.DecodeBounds()
	if !ok {
		panic("latencykernel: a batch states decodes by totals to a kernel that declares it cannot price them")
	}
	if b.DecodeThreshold < 1 {
		panic("latencykernel: a batch states one-token decodes with a decode threshold below one, which prices them as prefills")
	}
	if len(b.Decodes.Bounded) != len(bounds) {
		panic("latencykernel: a batch's decode totals do not align with the kernel's declared bounds")
	}
}
