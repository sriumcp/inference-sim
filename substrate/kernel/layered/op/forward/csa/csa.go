// Original to blis. EXPERIMENTAL (substrate/registry/experiments/invariance/DESIGN_R4.md §2, Layer 5).
// Ports round 3's DeepSeek-V4 layer builder (step/recipes/_arch_deepseek_v4.py layers_deepseek_v4, the
// v0.25.1 branch, and breadth/lower_sparse.py _lens/_attn_context_gather, 88021c79a): the hyper-connection
// mix, the per-token streaming kernels, the KV compressors, the sparse indexer, FlashMLA sparse attention,
// the grouped output projection, the plain all-reduce and the per-step metadata. Shape arithmetic only.
//
// Package csa registers the compressed-sparse-attention and hyper-connection roles. Each role's entry
// convention (the plan.PrimitiveShape fields Layer 6 fills) is stated at its function. Problems name
// their kernel with a motif/csa tag (csa.Tag), which the engine's Layer 4 reads.
package csa

import (
	"fmt"
	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan/shapeflag"
	"math"
	"sync"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/dispatch"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/facts"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif"
	mcoll "github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/coll"
	mcsa "github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/csa"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/motifs"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/op"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/op/forward"
	fcoll "github.com/inference-sim/inference-sim/substrate/kernel/layered/op/forward/coll"
)

// Row is a kernel row's library and variant.
type Row struct{ Library, Variant string }

// The rows the roles name besides their entry's (the plan lists them in ForwardRows).
var (
	TileLang = Row{"vllm-csrc", "mhc.tilelang[jit]"}
	DeepGEMM = Row{"deep_gemm", "fp8_gemm_nt[jit]"}
	FlashMLA = Row{"flashmla", "flash_mla_with_kvcache"}
	Triton   = Row{"vllm-csrc", "triton.elementwise[jit]"}
	Stable   = Row{"vllm-csrc", "_C_stable_libtorch[other]"}
	Aten     = Row{"pytorch", "aten"}
)

// Counts of the kernels' launchers as round 3 reads them.
const (
	queryWidth   = 1  // the decode classifier's query width without speculation (round 3's q)
	fusedMax     = 16 // mhc_fused_post_pre: T <= 16 runs mhc_fused_tilelang (V25 mhc/tilelang.py:326-554)
	fusedMaxMix  = 32 // under shapeflag.FusedMix
	coopMaxRows  = 32 // cooperative_topk for <= 32 decode rows (V25 sparse_attn_indexer.py:496-646)
	coopWide     = 8  // its cluster: 8 CTAs at <= 8 rows, else 4 (cooperative_topk.cu:94-101)
	indexRatio   = 4  // tokens an indexer key covers where the entry states no ratio
	chunkReqs    = 4  // FlashMLA prefill chunks of 4 requests (PREFILL_CHUNK_SIZE, V25 attention.py:123)
	recordSlack  = 1024
	lensSamples  = 16 // _lens' midpoint samples over a request's new tokens (lower_sparse.NS)
	topkMetaCols = 64 // build_c128a_topk_metadata's width (guessed in round 3)
	bf16         = 2
	fp32         = 4
)

func row(o *forward.Lowerer, r Row) (facts.RowID, error) { return o.RowFor(r.Library, r.Variant) }

// div is a / b as a float (no float constant meets the arithmetic: P1).
func div(a, b int64) float64 { return float64(a) / float64(b) }

// tokBlock is FlashMLA's 64-token block (top-k lengths round up to it); samples is lensSamples. Both
// are variables so a float never meets a numeric constant (P1).
var tokBlock, samples int64 = 64, lensSamples

// tagged is a problem of kind on row naming kernel k by its tag.
func tagged(r facts.RowID, kind dispatch.ProblemKind, k facts.KernelID, s motif.Shape) op.Problem {
	s.Flags |= mcsa.Tag(k)
	var p op.Problem
	p.Row = r
	p.Desc = dispatch.ProblemDesc{Kind: kind, Shape: s}
	return p
}

// ew is a streaming elementwise problem (motifs.Stream's convention) on row r.
func ew(r facts.RowID, elems, rd, wr, cc, sfu int64, g uint32) op.Problem {
	return tagged(r, dispatch.ProblemElementwise, motifs.KernelStream, motif.Shape{M: elems, N: rd, K: wr, Batch: cc, Groups: sfu, Flags: g})
}

// attnGraph is FlagGraph when the attention-side kernels run in the step's graph: only a full graph
// captures them (round 3's agraph).
func attnGraph(l *plan.LoweredLayer, launch plan.Launch) uint32 {
	if !l.Eager && launch == plan.LaunchGraph {
		return motifs.FlagGraph
	}
	return 0
}

// Geometry is the step as round 3's geometry states it (step/recipes/vllm-0.35.0.py:248-281): decode
// rows (the tokens of the requests with at most a decode width of new tokens on a computed context), their
// mean keys and the requests they belong to; prefill rows, their tokens and mean query, key and prefix
// lengths (rounded half to even). Without speculation a decoding request has one row, so Reqs is Bd.
type Geometry struct {
	Bd, Ctxd, Bp, Pp, Sqp, Skp, Pfx int64
	Reqs                            int64
}

// GeometryOf is s's geometry at a decode width of one token.
func GeometryOf(s *op.Shape) Geometry { return geometryAt(s, queryWidth) }

// geometryFor is s's geometry under o's plan. Under speculation vLLM counts a request scheduling up to one token more
// than the draft length as a decode (sparse_swa.py, sparse_attn_indexer.py and flashmla_sparse.py, reorder_batch_to_split_
// decodes_and_prefills with decode_threshold 1 + num_speculative_tokens), and FlashMLA's sparse decode takes each of its
// tokens as a query row of its own (flashmla_sparse.py _forward_decode: q.unsqueeze(1)).
func geometryFor(o *forward.Lowerer, s *op.Shape) Geometry { return GeometryFor(o, s) }

// GeometryFor is geometryFor, for the other families' operators.
func GeometryFor(o *forward.Lowerer, s *op.Shape) Geometry {
	return geometryAt(s, queryWidth+int64(max(o.Plan.Drafts.Chain, 0)))
}

// geometryAt is s's geometry where a request of at most width new tokens on a computed context is a decode.
func geometryAt(s *op.Shape, width int64) Geometry {
	bd, kd := int64(s.Decodes.Count), s.Decodes.Context
	reqs := bd
	var g Geometry
	var qp, kp, cp int64
	for _, r := range s.Prefill {
		n, c := int64(r.Scheduled), int64(r.Computed)
		if n <= width && c > 0 {
			rows := max(n, 1) // the j-th token of the request reads c + j keys
			bd, kd, reqs = bd+rows, kd+rows*c+n*(n+1)/2, reqs+1
			continue
		}
		g.Bp, qp, kp, cp = g.Bp+1, qp+n, kp+c+n, cp+c
	}
	// verifies stated by width totals are the same requests listed (op.Shape.Verifies)
	if v := &s.Verifies; v.Count > 0 && int64(v.RowWidth()) <= width {
		n, w := int64(v.Count), int64(v.RowWidth())
		bd, kd, reqs = bd+n*w, kd+w*int64(v.Context)-n*w*(w-1)/2, reqs+n
	} else if v.Count > 0 {
		q := int64(v.Count) * int64(v.RowWidth())
		g.Bp, qp, kp, cp = g.Bp+int64(v.Count), qp+q, kp+int64(v.Context), cp+int64(v.Context)-q
	}
	g.Bd, g.Pp, g.Reqs = bd, qp, reqs
	if bd > 0 {
		g.Ctxd = mean(kd, bd)
	}
	if g.Bp > 0 {
		g.Sqp, g.Skp, g.Pfx = mean(qp, g.Bp), mean(kp, g.Bp), mean(cp, g.Bp)
	}
	return g
}

func mean(sum, n int64) int64 { return int64(math.RoundToEven(float64(sum) / float64(n))) }

// EmitTimesRatio is the records a compressor of ratio emits this step, times the ratio: a decode
// token crosses a boundary with probability 1/ratio; a prefill chunk of Sqp tokens after Pfx emits
// floor((Pfx+Sqp)/ratio) - floor(Pfx/ratio) (_arch_deepseek_v4.py n_emit).
func (g Geometry) EmitTimesRatio(ratio int64) int64 {
	e := g.Bd
	if g.Bp > 0 {
		e += ratio * g.Bp * ((g.Pfx+g.Sqp)/ratio - g.Pfx/ratio)
	}
	return e
}

// hyperConn (_mhc_post_pre): entry Shape N the hidden size, K the hc multiplier, M the sinkhorn
// iterations, Heads FirstBlock, SeparateMix or FusedMix, Window NormFused or 0. Row: the TileLang mHC row; the prenorm GEMM runs on DeepGEMM's.
func hyperConn(o *forward.Lowerer, l *plan.LoweredLayer, c *op.Counts, dst []op.Problem) ([]op.Problem, error) {
	h, m, it := int64(l.Shape.N), int64(l.Shape.K), int64(l.Shape.M)
	if h <= 0 || m <= 0 || it <= 0 {
		return dst, fmt.Errorf("layer 5 (operators): hyper-connection entry (layer %d): hidden %d, hc %d, iterations %d", l.Layer, h, m, it)
	}
	t := max(o.Padded(c), 1)
	g := forward.GraphFlag(l, c.Launch)
	dg, err := row(o, DeepGEMM)
	if err != nil {
		return dst, err
	}
	tl := o.Row(l)
	s := motif.Shape{M: t, N: h, K: m, Flags: g}
	prenorm := tagged(dg, dispatch.ProblemGEMM, mcsa.KernelHCPrenorm, motif.Shape{M: t, N: (2 + m) * m, K: m * h, In: plan.DtypeFP32, Out: plan.DtypeFP32, Flags: g})
	fuse := motif.Shape{M: t, N: h, K: m, Batch: it, Flags: g}
	if l.Shape.Window == shapeflag.NormFused {
		fuse.Flags |= mcsa.FlagNormFused
	}
	fused := int64(fusedMax)
	if l.Shape.Heads == shapeflag.FusedMix {
		fused = fusedMaxMix
	}
	switch {
	case l.Shape.Heads == shapeflag.FirstBlock:
		dst = append(dst, prenorm)
	case t <= fused && l.Shape.Heads != shapeflag.SeparateMix:
		dst = append(dst, tagged(tl, dispatch.ProblemReduction, mcsa.KernelMHCFused, s))
		fuse.Flags |= mcsa.FlagAfterFused
	default:
		dst = append(dst, tagged(tl, dispatch.ProblemElementwise, mcsa.KernelMHCPost, s), prenorm)
	}
	dst = append(dst, tagged(tl, dispatch.ProblemReduction, mcsa.KernelMHCBigFuse, fuse))
	if l.Shape.Window != 1 {
		dst = append(dst, ew(tl, t*h, t*h*bf16, t*h*bf16, 5, 0, g)) // the separate attn/ffn RMSNorm
	}
	return dst, nil
}

// hyperHead (step_hc_stream_and_head, once a step): the embedding's repeat to hc streams, the final
// mhc_post, the MTP hidden-buffer copy and the hc head mix. Entry Shape N hidden, K hc, M the part a
// drafter's entry runs (0: all of it); row TileLang; the copies on PyTorch's.
func hyperHead(o *forward.Lowerer, l *plan.LoweredLayer, c *op.Counts, dst []op.Problem) ([]op.Problem, error) {
	h, m := int64(l.Shape.N), int64(l.Shape.K)
	if h <= 0 || m <= 0 {
		return dst, fmt.Errorf("layer 5 (operators): hyper-connection head entry: hidden %d, hc %d", h, m)
	}
	t := max(o.Padded(c), 1)
	g := forward.GraphFlag(l, c.Launch)
	at, err := row(o, Aten)
	if err != nil {
		return dst, err
	}
	s := motif.Shape{M: t, N: h, K: m, Flags: g}
	switch l.Shape.M {
	case shapeflag.HeadFinalPost:
		return append(dst, tagged(o.Row(l), dispatch.ProblemElementwise, mcsa.KernelMHCPostFinal, s)), nil
	case shapeflag.HeadSampled:
		s.M = max(int64(c.Requests), 1)
		return append(dst, tagged(o.Row(l), dispatch.ProblemReduction, mcsa.KernelHCHead, s),
			ew(o.Row(l), s.M*h, s.M*h*bf16, s.M*h*bf16, 5, 0, g)), nil
	}
	return append(dst,
		ew(at, t*m*h, t*h*bf16, t*m*h*bf16, 0, 0, g),
		tagged(o.Row(l), dispatch.ProblemElementwise, mcsa.KernelMHCPostFinal, s),
		ew(at, t*m*h, t*m*h*bf16, t*m*h*bf16, 0, 0, g),
		tagged(o.Row(l), dispatch.ProblemReduction, mcsa.KernelHCHead, s)), nil
}

// allReduce: a hidden-state all-reduce with no fused norm (CudaCommunicator's order). Entry Shape N
// the hidden size, Window the tokens the message is padded to a multiple of (0: none), Heads shapeflag.SummedInPlace where the
// rows already stand in the buffer it runs in, Collective the group; row vLLM's custom all-reduce, whose Layer 4 rule picks the
// backend by size.
func allReduce(o *forward.Lowerer, l *plan.LoweredLayer, c *op.Counts, dst []op.Problem) ([]op.Problem, error) {
	if l.Collective == nil || l.Collective.Group <= 1 {
		return dst, nil
	}
	rows := o.Padded(c)
	if m := int64(l.Shape.Window); m > 1 {
		rows = (rows + m - 1) / m * m
	}
	flags := forward.GraphFlag(l, c.Launch)
	if l.Shape.Heads == shapeflag.SummedInPlace {
		flags |= mcoll.FlagInPlace
	}
	from := len(dst)
	dst = fcoll.AppendAllReduce(dst, o.Row(l), rows, int64(l.Shape.N), l.Collective.Group, flags)
	if len(dst) > from {
		dst[from].Desc.Shape.Within = l.Shape.M == shapeflag.SameLaunch
	}
	return dst, nil
}

// tokenStream: one streaming kernel over the step's padded tokens. Entry Shape N elements, K bytes
// read and M bytes written per token, Heads CUDA-core and KVHeads SFU operations per element.
func tokenStream(o *forward.Lowerer, l *plan.LoweredLayer, c *op.Counts, dst []op.Problem) ([]op.Problem, error) {
	n, rd, wr := int64(l.Shape.N), int64(l.Shape.K), int64(l.Shape.M)
	if n <= 0 || rd < 0 || wr < 0 {
		return dst, fmt.Errorf("layer 5 (operators): token stream entry (layer %d): %d elements, %d read, %d written per token", l.Layer, n, rd, wr)
	}
	t := max(o.Padded(c), 1)
	x := ew(o.Row(l), t*n, t*rd, t*wr, int64(l.Shape.Heads), int64(l.Shape.KVHeads), forward.GraphFlag(l, c.Launch))
	x.Desc.Shape.Within = l.Shape.Window == shapeflag.SameLaunch
	return append(dst, x), nil
}

// compressor (attn_impl's compressor): save_partial_states (Triton, grid T) and the compress/store
// of the records the step emits. Entry Shape HeadDim the compressed head, N the saved-state bytes per
// token, K the bytes per emitted record, Window the ratio, M
// shapeflag.TritonCache or 0; row the compress kernel's.
func compressor(o *forward.Lowerer, l *plan.LoweredLayer, s *op.Shape, dst []op.Problem) ([]op.Problem, error) {
	hd, save, rec, r := int64(l.Shape.HeadDim), int64(l.Shape.N), int64(l.Shape.K), int64(l.Shape.Window)
	if hd <= 0 || save <= 0 || rec <= 0 || r <= 0 {
		return dst, fmt.Errorf("layer 5 (operators): compressor entry (layer %d): head %d, state %d, record %d, ratio %d", l.Layer, hd, save, rec, r)
	}
	tr, err := row(o, Triton)
	if err != nil {
		return dst, err
	}
	t := max(o.Padded(&s.Counts), 1)
	g := attnGraph(l, s.Launch)
	geo := geometryFor(o, s)
	store := motif.Shape{M: t, N: hd, K: rec, Batch: geo.EmitTimesRatio(r), Groups: r, Flags: g}
	if l.Shape.M == shapeflag.TritonCache {
		store.Flags |= mcsa.FlagTriton
		// The kernel's programs return at once unless their token ends a window, so a step where none does skips the work.
		ends, ok := o.Ends(s, l.Shape.Window)
		if !ok {
			return dst, fmt.Errorf("layer 5 (operators): compressor entry (layer %d): no count of the tokens that end a window of %d", l.Layer, r)
		}
		store.Batch, store.Coll.Bytes = ends*r, mcsa.Bits(float64(min(ends, 1)))
	}
	return append(dst,
		ew(tr, t*hd*2, t*save/2, t*save/2, 4, 0, g),
		tagged(o.Row(l), dispatch.ProblemElementwise, mcsa.KernelCompressStore, store)), nil
}

// indexerQuery: fused_indexer_q_rope_quant (grid T x heads). Entry Shape Heads the indexer heads,
// HeadDim its head dim.
func indexerQuery(o *forward.Lowerer, l *plan.LoweredLayer, c *op.Counts, dst []op.Problem) ([]op.Problem, error) {
	nh, hd := int64(l.Shape.Heads), int64(l.Shape.HeadDim)
	if nh <= 0 || hd <= 0 {
		return dst, fmt.Errorf("layer 5 (operators): indexer query entry (layer %d): heads %d, head dim %d", l.Layer, nh, hd)
	}
	t := max(o.Padded(c), 1)
	return append(dst, tagged(o.Row(l), dispatch.ProblemElementwise, mcsa.KernelIndexerQ,
		motif.Shape{M: t, N: nh, K: hd, Flags: attnGraph(l, c.Launch)})), nil
}

// splitKeys is the flag of an entry whose paged logits run on DeepGEMM's later Blackwell kernel.
func splitKeys(l *plan.LoweredLayer) uint32 {
	if l.Shape.Window&shapeflag.SplitKeys != 0 {
		return mcsa.FlagSplitKeys
	}
	return 0
}

// sparseIndexer (SparseAttnIndexer): the top-k buffer's clear; prefill rows: the indexer key gather,
// DeepGEMM's ragged fp8 logits and top_k_per_row_prefill; decode rows: DeepGEMM's paged fp8 logits and
// cooperative_topk (<= 32 rows) or persistent_topk. Entry Shape Heads the indexer heads, HeadDim its
// head dim, M the top-k, K the tokens a key covers (0: indexRatio), Format a 4-bit key's (FP4Keys), Window PairedRows where the logits
// kernel takes a verify's rows together and SplitKeys where it is DeepGEMM's later one, KVHeads TokenRows or PromptRows; row DeepGEMM's.
func sparseIndexer(o *forward.Lowerer, l *plan.LoweredLayer, s *op.Shape, dst []op.Problem) ([]op.Problem, error) {
	nh, hd, k := int64(l.Shape.Heads), int64(l.Shape.HeadDim), int64(l.Shape.M)
	if nh <= 0 || hd <= 0 || k <= 0 {
		return dst, fmt.Errorf("layer 5 (operators): sparse indexer entry (layer %d): heads %d, head dim %d, top-k %d", l.Layer, nh, hd, k)
	}
	at, err := row(o, Aten)
	if err != nil {
		return dst, err
	}
	st, err := row(o, Stable)
	if err != nil {
		return dst, err
	}
	dg := o.Row(l)
	t := max(o.Padded(&s.Counts), 1)
	g := attnGraph(l, s.Launch)
	if l.Shape.KVHeads == shapeflag.TokenRows {
		return append(dst, tokenRowsIndex(s, dg, st, motif.Shape{N: nh, K: hd, Flags: g}, keysFlag(l), splitKeys(l), k)...), nil
	}
	if l.Shape.KVHeads == shapeflag.PromptRows {
		tr, err := row(o, Triton)
		if err != nil {
			return dst, err
		}
		rows, prompts := parted(o, s, k*indexRatio)
		if rows != nil {
			dst = append(dst, tokenRowsIndex(rows, dg, st, motif.Shape{N: nh, K: hd, Flags: g}, keysFlag(l), splitKeys(l), k)...)
		}
		return append(dst, promptIndex(prompts, s.Launch == plan.LaunchEager, tr, dg, st, motif.Shape{N: nh, K: hd, Flags: g}, keysFlag(l), k)...), nil
	}
	geo := geometryFor(o, s)
	r := indexKeyTokens(l)
	keys := keysFlag(l)
	record := keyRecord(hd, keys)
	dst = append(dst, ew(at, t*k, 0, t*k*fp32, 0, 0, g))
	if geo.Bp > 0 {
		vis := visibleKeys(geo, r)
		kvu := div(geo.Bp*geo.Skp, r)
		gath := geo.Bp * geo.Skp * record / r
		dst = append(dst,
			ew(st, gath, gath, gath, 1, 0, g),
			tagged(dg, dispatch.ProblemAttention, mcsa.KernelMQARagged, motif.Shape{M: geo.Pp, N: nh, K: hd,
				Batch: mcsa.Bits(vis), Groups: mcsa.Bits(kvu), Flags: g | keys}),
			tagged(st, dispatch.ProblemReduction, mcsa.KernelTopKPerRow, motif.Shape{M: geo.Pp, N: k, Batch: mcsa.Bits(vis), Flags: g}))
	}
	if geo.Bd > 0 {
		length := max(geo.Ctxd/r, 1)
		paged := motif.Shape{M: geo.Bd, N: nh, K: hd, Batch: length, Flags: g | keys}
		if geo.Reqs < geo.Bd { // a verify's rows read one request's keys
			paged.Groups = geo.Reqs
			if l.Shape.Window&shapeflag.PairedRows != 0 {
				paged.Flags |= mcsa.FlagPairedRows
			}
		}
		paged.Flags |= splitKeys(l)
		dst = append(dst, tagged(dg, dispatch.ProblemAttention, mcsa.KernelMQAPaged, paged))
		if geo.Bd <= coopMaxRows {
			cs := int64(4)
			if geo.Bd <= 8 {
				cs = coopWide
			}
			dst = append(dst, tagged(st, dispatch.ProblemReduction, mcsa.KernelTopKCoop, motif.Shape{M: geo.Bd, N: k, K: length, Batch: cs, Flags: g}))
		} else {
			dst = append(dst, tagged(st, dispatch.ProblemReduction, mcsa.KernelTopKPerRow, motif.Shape{M: geo.Bd, N: k, Batch: mcsa.Bits(float64(length)), Flags: g}))
		}
	}
	return dst, nil
}

// keysFlag is the motifs' flag of an indexer entry's cached keys.
func keysFlag(l *plan.LoweredLayer) uint32 {
	if l.Shape.Format.PayloadBits == 4 {
		return mcsa.FlagFP4Keys
	}
	return 0
}

// keyRecord is a cached key of hd values in bytes: its payload and its scales, 4 bytes in either format.
func keyRecord(hd int64, keys uint32) int64 {
	if keys&mcsa.FlagFP4Keys != 0 {
		return hd/2 + fp32
	}
	return hd + fp32
}

// indexKeyTokens is the tokens one key of a sparse indexer entry covers.
func indexKeyTokens(l *plan.LoweredLayer) int64 {
	if l.Shape.K > 0 {
		return int64(l.Shape.K)
	}
	return indexRatio
}

// visibleKeys is the mean number of keys a prompt token scores: those of half its own chunk and all before it.
func visibleKeys(geo Geometry, r int64) float64 { return math.Max(div(2*geo.Skp-geo.Sqp, 2*r), 1) }

// candidateBlocks is the restriction of later indexer layers to the blocks of keys an earlier one found best. Both kinds
// stream over the logits rows. A decode row is as wide as the longest context the engine serves, whatever the request's own;
// a prompt's rows are packed. Entry Shape Heads the kind, K the tokens a key covers, N the keys of a block, M the blocks
// kept, Window the longest context; row Triton's, the choice of the blocks on the per-row top-k's.
func candidateBlocks(o *forward.Lowerer, l *plan.LoweredLayer, s *op.Shape, dst []op.Problem) ([]op.Problem, error) {
	r, block, kept, longest := indexKeyTokens(l), int64(l.Shape.N), int64(l.Shape.M), int64(l.Shape.Window)
	kind := l.Shape.Heads
	if block <= 0 || longest <= 0 || kind != shapeflag.CandidateScores && kind != shapeflag.CandidateMask || kind == shapeflag.CandidateScores && kept <= 0 {
		return dst, fmt.Errorf("layer 5 (operators): candidate blocks entry (layer %d): kind %d, block %d, blocks kept %d, longest context %d", l.Layer, kind, block, kept, longest)
	}
	st, err := row(o, Stable)
	if err != nil {
		return dst, err
	}
	g := attnGraph(l, s.Launch)
	geo := geometryFor(o, s)
	pass := func(rows int64, keys float64, width int64) { // rows of keys scored each, in rows of width
		if rows <= 0 {
			return
		}
		if kind == shapeflag.CandidateMask {
			cells := rows * width
			dst = append(dst, ew(o.Row(l), cells, cells/8, cells*fp32, 2, 0, g))
			return
		}
		scored := int64(math.Ceil(float64(rows) * keys))
		dst = append(dst, ew(o.Row(l), scored, scored*fp32, rows*width/block*fp32, 1, 0, g),
			tagged(st, dispatch.ProblemReduction, mcsa.KernelTopKPerRow, motif.Shape{M: rows, N: kept, Batch: mcsa.Bits(math.Max(keys/float64(block), 1)), Flags: g}))
	}
	vis := visibleKeys(geo, r)
	pass(geo.Bd, float64(max(geo.Ctxd/r, 1)), max(longest/r, 1))
	pass(geo.Pp, vis, int64(math.Ceil(vis)))
	return dst, nil
}

func rup64(x float64) float64 { b := float64(tokBlock); return math.Max(math.Ceil(x/b), 1) * b }

// lens is lower_sparse._lens for one request: the means over its query positions (midpoint rule,
// lensSamples points) of the window and extra (compressed) lengths it attends.
func lens(pfx, isl, r, k, w int64) (swa, extra float64) {
	for i := range int64(lensSamples) {
		p := float64(pfx + 1)
		if isl != 1 {
			p += div((2*i+1)*isl, 2*lensSamples)
		}
		swa += math.Min(float64(w), p)
		if r == 0 {
			continue
		}
		c := math.Floor(p / float64(r))
		if k > 0 {
			c = math.Min(float64(k), c)
		}
		extra += c
	}
	return swa / float64(samples), extra / float64(samples)
}

// sparseMLA (FlashMLA sparse: decode and prefill). Entry Shape Heads the padded query heads (64 or
// 128), HeadDim the qk head dim, Window the sliding window, K the compression ratio (0: a layer that attends
// its window alone), M the indexer's
// top-k (0: no indexer, the compressed tokens are attended whole), N the cache bytes per token, KVHeads TokenRows, PromptRows or TritonCache; row
// FlashMLA's; the index remap, gathers and index combine run on Triton's.
func sparseMLA(o *forward.Lowerer, l *plan.LoweredLayer, s *op.Shape, dst []op.Problem) ([]op.Problem, error) {
	hp, d, w, r, k, bpt := int64(l.Shape.Heads), int64(l.Shape.HeadDim), int64(l.Shape.Window), int64(l.Shape.K), int64(l.Shape.M), int64(l.Shape.N)
	if d <= 0 || w <= 0 || r < 0 || r == 0 && k > 0 || bpt <= 0 || (hp != 64 && hp != 128) {
		return dst, fmt.Errorf("layer 5 (operators): sparse MLA entry (layer %d): heads %d, head dim %d, window %d, ratio %d, bytes %d", l.Layer, hp, d, w, r, bpt)
	}
	tr, err := row(o, Triton)
	if err != nil {
		return dst, err
	}
	fm := o.Row(l)
	g := attnGraph(l, s.Launch)
	if l.Shape.KVHeads == shapeflag.TokenRows {
		return append(dst, tokenRowsAttention(s, fm, motif.Shape{K: d, Groups: hp, Batch: bpt, Flags: g}, w, r, k)...), nil
	}
	geo, perChunk, combines := geometryFor(o, s), int64(chunkReqs), true
	if l.Shape.KVHeads == shapeflag.PromptRows {
		if rows, _ := parted(o, s, 0); rows != nil {
			dst = append(dst, tokenRowsAttention(rows, fm, motif.Shape{K: d, Groups: hp, Batch: bpt, Flags: g}, w, r, k)...)
		}
		// One call takes every request of the step, and a layer without an index reads the list the step made once.
		geo.Bd, perChunk, combines = 0, max(geo.Bp, 1), k > 0
	}
	c4 := k > 0
	whole := func(tokens int64) int64 { // the compressed records of a context
		if r == 0 {
			return 0
		}
		return tokens / r
	}
	if geo.Bd > 0 {
		lc := geo.Ctxd
		swa := min(w, lc)
		ext := whole(lc)
		if c4 {
			ext = min(k, whole(lc))
			dst = append(dst, tagged(tr, dispatch.ProblemElementwise, mcsa.KernelConvertIndex, motif.Shape{M: geo.Bd, N: k, Flags: g}))
		}
		kt := int64(rup64(float64(swa)))
		if ext > 0 {
			kt += int64(rup64(float64(ext)))
		}
		dst = append(dst, tagged(fm, dispatch.ProblemAttention, mcsa.KernelFMLADecode, motif.Shape{M: geo.Bd, N: kt, K: d, Groups: hp, Batch: bpt,
			Coll: motif.Collective{Bytes: min(geo.Reqs*w+geo.Bd-geo.Reqs, geo.Reqs*lc) + geo.Reqs*whole(lc)}, Flags: g}))
	}
	if geo.Bp > 0 {
		swa, extra := lens(geo.Pfx, geo.Sqp, r, k, w)
		nch := (geo.Bp + perChunk - 1) / perChunk
		lt := geo.Pfx + geo.Sqp
		comp := float64(geo.Bp * whole(lt) * (bpt + recordSlack))
		win := float64(geo.Bp * min(lt, geo.Sqp+w) * (bpt + recordSlack))
		kk := rup64(swa + extra)
		chunk := func(bytes float64, eb int64) op.Problem {
			return tagged(tr, dispatch.ProblemElementwise, mcsa.KernelChunkStream, motif.Shape{M: nch, N: mcsa.Bits(bytes), K: eb, Flags: g})
		}
		gather := func(bytes float64, rows int64) op.Problem {
			p := chunk(bytes, bf16)
			if l.Shape.KVHeads == shapeflag.TritonCache {
				p.Desc.Shape.Flags |= mcsa.FlagTriton
				p.Desc.Shape.Batch, p.Desc.Shape.Groups = (geo.Bp+nch-1)/nch, rows
			}
			return p
		}
		if r > 0 {
			dst = append(dst, gather(comp, whole(lt)))
		}
		dst = append(dst, gather(win, min(lt, geo.Sqp+w)))
		if combines {
			dst = append(dst, chunk(kk*float64(geo.Pp*8), fp32))
		}
		dst = append(dst,
			tagged(fm, dispatch.ProblemAttention, mcsa.KernelFMLAPrefill, motif.Shape{M: nch, N: geo.Pp, K: d, Groups: hp,
				Batch: mcsa.Bits(kk), Coll: motif.Collective{Bytes: mcsa.Bits(swa + extra)}, Flags: g}))
	}
	return dst, nil
}

// tornPackLaunches is DeepGEMM's packing of scales that do not lie contiguous, done by PyTorch.
const tornPackLaunches = 5

// groupedOProj (o_proj): the fused inverse rope and fp8 group quantization, then DeepGEMM's fp8 einsum
// 'bhr,hdr->bhd' over the local groups (the wo_b linear is its own entry). Entry Shape Heads the local
// heads, HeadDim the head dim, Experts the local groups, N the o_lora rank; row DeepGEMM's; the quant on
// Triton's. KVHeads, where stated, is the heads of the buffer the output lies in, of an engine whose quantization is a plain one
// (SGLang's): from the second row on, the padded output is first copied dense, and DeepGEMM packs the fp32 scales itself
// (get_mn_major_tma_aligned_packed_ue8m0_tensor, smxx_layout.hpp:174-225@v0.1.3): in one kernel while the scales, permuted to
// groups by rows, are contiguous (one row or one group), else in PyTorch's five launches (a shift, a cast, a fill, two copies).
func groupedOProj(o *forward.Lowerer, l *plan.LoweredLayer, c *op.Counts, dst []op.Problem) ([]op.Problem, error) {
	hl, d, gl, ol := int64(l.Shape.Heads), int64(l.Shape.HeadDim), int64(l.Shape.Experts), int64(l.Shape.N)
	if hl <= 0 || d <= 0 || gl <= 0 || ol <= 0 || hl%gl != 0 {
		return dst, fmt.Errorf("layer 5 (operators): grouped o_proj entry (layer %d): heads %d, head dim %d, groups %d, rank %d", l.Layer, hl, d, gl, ol)
	}
	tr, err := row(o, Triton)
	if err != nil {
		return dst, err
	}
	t := max(o.Padded(c), 1)
	g := forward.GraphFlag(l, c.Launch)
	hpg := hl / gl
	if padded := int64(l.Shape.KVHeads); padded > 0 {
		if t > 1 && padded != hl {
			dst = append(dst, ew(tr, t*hl*d, t*hl*d*bf16, t*hl*d*bf16, 1, 0, g))
		}
		scales, launches := t*hl*d/128, 1
		if t > 1 && gl > 1 {
			launches = tornPackLaunches
		}
		for range launches {
			dst = append(dst, ew(tr, scales, scales*fp32, scales*fp32, 1, 0, g))
		}
	}
	return append(dst,
		ew(tr, t*hl*d, t*hl*d*bf16, t*hl*d+t*gl*(hpg*d/128)*fp32, 6, 0, g),
		tagged(o.Row(l), dispatch.ProblemGEMM, mcsa.KernelFP8BatchedGEMM, motif.Shape{M: t, N: ol, K: hpg * d, Batch: gl,
			In: plan.DtypeFP8, Out: plan.DtypeBF16, Flags: g})), nil
}

// sparseMetadata (step_attn_metadata, once a step, built eagerly): the window indices of decode and
// prefill rows, DeepGEMM's paged-MQA schedule, FlashMLA's tile planner per compressed layer type
// (inside the forward: in the graph), the prefill metadata and the C128 top-k metadata. Entry Shape
// Window the sliding window, M the compressed layer types, Heads 1 for a drafter whose layer attends its
// window alone (the window's indices, the prefill metadata and one planner, outside any graph), KVHeads TokenRows or PromptRows; row Triton's.
func sparseMetadata(o *forward.Lowerer, l *plan.LoweredLayer, s *op.Shape, dst []op.Problem) ([]op.Problem, error) {
	w, types := int64(l.Shape.Window), l.Shape.M
	if w <= 0 {
		return dst, fmt.Errorf("layer 5 (operators): sparse metadata entry: window %d", w)
	}
	dg, err := row(o, DeepGEMM)
	if err != nil {
		return dst, err
	}
	fm, err := row(o, FlashMLA)
	if err != nil {
		return dst, err
	}
	tr := o.Row(l)
	geo := geometryFor(o, s)
	windowOnly := l.Shape.Heads == 1
	ag := uint32(0)
	if s.Launch == plan.LaunchGraph && !windowOnly {
		ag = motifs.FlagGraph
	}
	td, tp := geo.Bd, geo.Pp
	switch l.Shape.KVHeads {
	case shapeflag.TokenRows:
		td, tp = rowsOf(s).rows, 0
	case shapeflag.PromptRows:
		td = 0
		if rows, _ := parted(o, s, 0); rows != nil {
			td = rowsOf(rows).rows
		}
	}
	if td > 0 {
		dst = append(dst, ew(tr, td*w, td*16, td*w*fp32, 2, 0, 0))
		if !windowOnly {
			dst = append(dst, tagged(dg, dispatch.ProblemScan, mcsa.KernelPagedMQASched, motif.Shape{M: td}))
		}
		for range types {
			dst = append(dst, tagged(fm, dispatch.ProblemScan, mcsa.KernelFMLAPlanner, motif.Shape{M: td, Flags: ag}))
		}
	}
	if tp > 0 {
		dst = append(dst, ew(tr, tp*w, tp*16, tp*w*fp32, 2, 0, 0),
			tagged(tr, dispatch.ProblemScan, mcsa.KernelPrefillMeta, motif.Shape{M: geo.Bp}))
	}
	if windowOnly {
		return dst, nil
	}
	n := td + tp
	return append(dst, ew(tr, n*topkMetaCols, n*16, n*topkMetaCols*fp32, 2, 0, 0)), nil
}

// The family's context keys (op.ContextKeyer): what each context role reads of a step besides
// the launch (the dispatch context, outside the key). Unread fields stay zero, so a step that
// moves only what a role does not read reuses its priced terms.

// compressorKey: the padded tokens and the records emitted (EmitTimesRatio).
func compressorKey(o *forward.Lowerer, l *plan.LoweredLayer, s *op.Shape) (op.ContextKey, bool) {
	g := geometryFor(o, s)
	ends, _ := o.Ends(s, l.Shape.Window)
	return op.ContextKey{o.Padded(&s.Counts), g.Bd, g.Bp, g.Sqp, g.Pfx, ends}, true
}

// indexerKey: the padded tokens, the decode rows, their requests and their compressed length, the prefill rows.
func indexerKey(o *forward.Lowerer, l *plan.LoweredLayer, s *op.Shape) (op.ContextKey, bool) {
	switch l.Shape.KVHeads {
	case shapeflag.TokenRows:
		return tokenRowsKey(l, s), true
	case shapeflag.PromptRows:
		return promptRowsKey(o, l, s)
	}
	g := geometryFor(o, s)
	return op.ContextKey{o.Padded(&s.Counts), g.Bd, max(g.Ctxd/indexKeyTokens(l), 1), g.Bp, g.Pp, g.Sqp, g.Skp, g.Reqs}, true
}

// geometryKey: the whole Geometry.
func geometryKey(o *forward.Lowerer, l *plan.LoweredLayer, s *op.Shape) (op.ContextKey, bool) {
	switch l.Shape.KVHeads {
	case shapeflag.TokenRows:
		return tokenRowsKey(l, s), true
	case shapeflag.PromptRows:
		return promptRowsKey(o, l, s)
	}
	g := geometryFor(o, s)
	return op.ContextKey{g.Bd, g.Ctxd, g.Bp, g.Pp, g.Sqp, g.Skp, g.Pfx, g.Reqs}, true
}

// metadataKey: the decode and prefill rows and the prefill tokens.
func metadataKey(o *forward.Lowerer, l *plan.LoweredLayer, s *op.Shape) (op.ContextKey, bool) {
	switch l.Shape.KVHeads {
	case shapeflag.TokenRows:
		return tokenRowsKey(l, s), true
	case shapeflag.PromptRows:
		return promptRowsKey(o, l, s)
	}
	g := geometryFor(o, s)
	return op.ContextKey{g.Bd, g.Bp, g.Pp}, true
}

// classOf: the entries of one role with the same Shape share their context prices (dense classes of
// the distinct shapes, assigned in first-seen order).
func classOf(l *plan.LoweredLayer) int {
	shapeMu.Lock()
	defer shapeMu.Unlock()
	c, ok := shapeClass[l.Shape]
	if !ok {
		c = len(shapeClass)
		shapeClass[l.Shape] = c
	}
	return c
}

var (
	shapeMu    sync.Mutex
	shapeClass = map[plan.PrimitiveShape]int{}
)

func init() {
	forward.RegisterRole(plan.RoleHyperConn, forward.Role{Counts: hyperConn})
	forward.RegisterRole(plan.RoleHyperHead, forward.Role{Counts: hyperHead})
	forward.RegisterRole(plan.RoleAllReduce, forward.Role{Counts: allReduce})
	forward.RegisterRole(plan.RoleTokenStream, forward.Role{Counts: tokenStream})
	forward.RegisterRole(plan.RoleGroupedOProj, forward.Role{Counts: groupedOProj})
	// The context roles: a layer's class is its geometry (ratio, window, top-k, heads), so the layers
	// of one compressed type share their prices.
	forward.RegisterRole(plan.RoleCompressor, forward.Role{Context: compressor, Class: classOf, Key: compressorKey})
	forward.RegisterRole(plan.RoleIndexerQuery, forward.Role{Counts: indexerQuery})
	forward.RegisterRole(plan.RoleSparseIndexer, forward.Role{Context: sparseIndexer, Class: classOf, Key: indexerKey})
	forward.RegisterRole(plan.RoleCandidateBlocks, forward.Role{Context: candidateBlocks, Class: classOf, Key: indexerKey})
	forward.RegisterRole(plan.RoleSparseMLA, forward.Role{Context: sparseMLA, Class: classOf, Key: geometryKey})
	forward.RegisterRole(plan.RoleSparseMetadata, forward.Role{Context: sparseMetadata, Class: classOf, Key: metadataKey})
}
