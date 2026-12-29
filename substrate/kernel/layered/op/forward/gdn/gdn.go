// Original to blis. EXPERIMENTAL (substrate/registry/experiments/invariance/DESIGN_R4.md §2, Layer 5).
// The gated-delta-net core of Qwen3.5's linear-attention layers (the custom op qwen_gdn_attention_core,
// vllm/model_executor/layers/mamba/gdn/qwen_gdn_linear_attn.py:3301-3340@3b3ffc97, _forward_core
// :2184-2700), as round 3 lowers it (step/recipes/_arch_qwen_next.py gdn_core_ops at 88021c79a; the
// Go port in the vLLM engine's expstep package, gdn.go, launches and price). The step's rows split as the
// metadata builder splits them (vllm/v1/attention/backends/gdn_attn.py): decode rows (one new token on
// a computed context), speculative verify rows, and prefill rows.
//
//   - decode only: causal_conv1d_update, then the packed recurrent decode (:2212-2225,
//     _forward_core_decode_non_spec);
//   - prefill only: gdn_prefill_conv (conv, q/k/v split and gate prep in one CUDA kernel,
//     :2294-2321), the initial-state gather, the gate cast, FlashInfer's chunked delta rule
//     (_forward_flashinfer_prefill :2724-2806; its CP pipeline at >= 8192 prefill tokens,
//     _FI_GDN_PREFILL_CP_MIN_TOKENS), the final-state scatter;
//   - mixed: causal_conv1d_fn over every row (:2349-2361), fused_post_conv_prep over the prefill
//     rows (:2457-2471), the sigmoid-gated recurrent update over the decode rows (:2532-2550) and its
//     output copy, then the prefill as above;
//   - verifies: priced as the same requests listed as prefill rows (the op.Shape contract), or, where the entry says
//     FusedVerify, by the kernels vLLM launches for them (fusedVerify);
//   - with prefix caching (Window, the mamba block size): one state checkpoint copy per full block
//     a prefill row computes (round 3's prefix term).
//
// The custom op breaks a breakable CUDA graph (eager_break_during_capture): its launches are captured
// only in a full graph (FULL mode runs the op inside the graph, breakable_cudagraph.py:75-115); in a
// piecewise or eager step they launch eagerly and the op's Python work rides on the step's host
// channel (the entry's EagerHost terms, as one host problem).
package gdn

import (
	"fmt"
	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan/shapeflag"
	"math"
	"sync"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/dispatch"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/facts"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif"
	mgdn "github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/gdn"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/motifs"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/op"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/op/forward"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/op/forward/csa"
)

// The rows the role names besides its entry's (the Triton recurrent row; the plan lists these in
// ForwardRows).
var (
	Stable     = csa.Row{Library: "vllm-csrc", Variant: "_C_stable_libtorch[other]"}
	FlashInfer = csa.Row{Library: "flashinfer", Variant: "gdn_prefill.chunk_gated_delta_rule[cute-dsl]"}
	Aten       = csa.Row{Library: "pytorch", Variant: "aten"}
	engineHost = csa.Row{Library: "vllm", Variant: "engine-host"}
)

const (
	headDim = 128 // the kernels' head dim (gdn_prefill_conv_supported, FlashInfer's sm90 kernel)
	bf16    = 2
	fp32    = 4
	// prepOps and prepSFUTenths are fused_post_conv_prep's work per element: 8 CUDA-core
	// operations and 0.1 SFU operations (the l2norm's rsqrt and the gates' exp and softplus per
	// head, over C elements; round 3's lPrep).
	prepOps, prepSFUTenths = 8, 1
)

func row(o *forward.Lowerer, r csa.Row) (facts.RowID, error) { return o.RowFor(r.Library, r.Variant) }

func tagged(r facts.RowID, kind dispatch.ProblemKind, k facts.KernelID, s motif.Shape) op.Problem {
	s.Flags |= mgdn.Tag(k)
	var p op.Problem
	p.Row = r
	p.Desc = dispatch.ProblemDesc{Kind: kind, Shape: s}
	return p
}

// copyEW is a plain torch copy or cast (an ATen elementwise kernel, motifs.Stream's convention).
func copyEW(r facts.RowID, elems, rd, wr int64, g uint32) op.Problem {
	var p op.Problem
	p.Row = r
	p.Desc = dispatch.ProblemDesc{Kind: dispatch.ProblemElementwise, Shape: motif.Shape{M: elems, N: rd, K: wr, Batch: 1, Flags: g}}
	return p
}

// geometry is the core's view of the step: decode rows Bd; prefill rows Bp with Pp tokens and mean
// query length Sqp. A speculative verify (op.Shape.Verifies) is the same request listed as a prefill row
// (the contract op.Shape states: Width rows on its computed context). On vLLM's entry it runs the prefill
// path; on SGLang's (PrefillTriton) it runs the verify kernels (Vn, Vw).
type geometry struct {
	Bd, Bp, Pp, Sqp int64
	// Vn verifies of Vw rows each, on a Triton entry (SGLang: a verify step has no other rows)
	Vn, Vw int64
}

func geometryOf(o *forward.Lowerer, l *plan.LoweredLayer, s *op.Shape) geometry {
	if l.Shape.M&shapeflag.FusedVerify != 0 {
		g := csa.GeometryFor(o, s)
		v := geometry{Bp: g.Bp, Pp: g.Pp, Sqp: g.Sqp, Vn: g.Reqs}
		if v.Vn > 0 {
			v.Vw = max(int64(math.RoundToEven(float64(g.Bd)/float64(v.Vn))), 1)
		}
		return v
	}
	if l.Shape.M&shapeflag.PrefillTriton != 0 {
		// A step that prefills verifies nothing: a request listed at the verify width there is a prompt's last chunk.
		if vn, vw, listed := forward.VerifiesOf(s); vn > 0 && (listed == len(s.Prefill) || vn > int64(listed)) {
			return geometry{Bd: int64(s.Decodes.Count), Bp: int64(len(s.Prefill) - listed), Vn: vn, Vw: vw}
		}
	}
	g := csa.GeometryOf(s)
	// SGLang's step mixes no decodes into a prefill: a prompt's last token beside other chunks is a prefill of one token.
	if l.Shape.M&shapeflag.PrefillTriton != 0 && s.Decodes.Count == 0 && g.Bp > 0 && g.Bd > 0 {
		bp, pp := g.Bp+g.Bd, g.Pp+g.Bd
		return geometry{Bp: bp, Pp: pp, Sqp: int64(math.RoundToEven(float64(pp) / float64(bp)))}
	}
	return geometry{Bd: g.Bd, Bp: g.Bp, Pp: g.Pp, Sqp: g.Sqp}
}

// graphed is FlagGraph when the core's launches run in the step's graph: only a full graph captures
// them (the custom op breaks a breakable graph).
func graphed(l *plan.LoweredLayer, launch plan.Launch) uint32 {
	if !l.Eager && launch == plan.LaunchGraph {
		return motifs.FlagGraph
	}
	return 0
}

// core (plan.RoleGDNCore): entry Shape Heads the value heads and KVHeads the key heads on this rank,
// HeadDim 128, N the conv channels ((2·KVHeads + Heads)·HeadDim), K the conv width, Window the mamba
// block size under prefix caching (0: off), M SGLang's kernels (PrefillTriton and the bits beside it); EagerHost the
// op's Python work outside a full graph.
func core(o *forward.Lowerer, l *plan.LoweredLayer, s *op.Shape, dst []op.Problem) ([]op.Problem, error) {
	hv, hk, c, w := int64(l.Shape.Heads), int64(l.Shape.KVHeads), int64(l.Shape.N), int64(l.Shape.K)
	if hv <= 0 || hk <= 0 || hv%hk != 0 || l.Shape.HeadDim != headDim || c != (2*hk+hv)*headDim || w < 1 || l.Shape.Window < 0 {
		return dst, fmt.Errorf("layer 5 (operators): gdn core entry (layer %d): heads %d/%d, head dim %d, channels %d, conv width %d, block %d",
			l.Layer, hv, hk, l.Shape.HeadDim, c, w, l.Shape.Window)
	}
	g := geometryOf(o, l, s)
	if g.Bd+g.Bp+g.Vn == 0 {
		return dst, nil
	}
	gr := graphed(l, s.Launch)
	tri := o.Row(l)
	beside := (hv*headDim + 2*hv) * bf16 // the gate z, b and a a row's projections carry beside the channels
	if l.Shape.M&shapeflag.FusedProjection != 0 && g.Bd == 0 {
		t := g.Pp + g.Vn*g.Vw
		n := t * (c*bf16 + beside)
		dst = append(dst, tagged(tri, dispatch.ProblemElementwise, mgdn.KernelStream, motif.Shape{M: n / bf16, N: n, K: n, Batch: 1, Flags: gr}))
	}
	switch {
	case l.Shape.M&shapeflag.FusedVerify != 0:
		var err error
		if dst, err = fusedVerify(o, l, g, c, w, hk, hv, gr, dst); err != nil {
			return dst, err
		}
	case g.Vn > 0:
		if g.Bd+g.Bp > 0 {
			return dst, fmt.Errorf("layer 5 (operators): gdn core entry (layer %d): %d verifies beside %d decodes and %d prefills are not lowered", l.Layer, g.Vn, g.Bd, g.Bp)
		}
		dst = verify(l, g, tri, c, w, hk, hv, gr, dst)
	case g.Bp == 0 && g.Bd > 0:
		conv := motif.Shape{M: g.Bd, N: c, K: w, Flags: gr}
		if l.Shape.M&shapeflag.FusedProjection != 0 {
			conv.Batch = 2 * beside // read and written
		}
		step := mgdn.KernelPackedDecode
		if l.Shape.M&shapeflag.DecodeFlashInfer != 0 {
			step = mgdn.KernelCuteDecode
		}
		dst = append(dst, tagged(tri, dispatch.ProblemScan, mgdn.KernelConvUpdate, conv))
		// FlashInfer's one-token kernel takes the pool's states by index at compute capability 10, where they are bf16;
		// at 9 the states are gathered and scattered around it, each in an indexed copy and a mask of the padded rows, and
		// the output is masked too (FlashInferGDNKernel.decode and state_pool_io.py:14-30@c4af57ff).
		around := step == mgdn.KernelCuteDecode && l.Shape.Dtype != plan.DtypeBF16
		copies := func(n, elems, wide int64) {
			for ; n > 0; n-- {
				dst = append(dst, tagged(tri, dispatch.ProblemElementwise, mgdn.KernelStream, motif.Shape{M: elems, N: elems * wide, K: elems * wide, Batch: 1, Flags: gr}))
			}
		}
		if around {
			copies(2, g.Bd*hv*headDim*headDim, fp32)
		}
		dst = append(dst, tagged(tri, dispatch.ProblemScan, step, motif.Shape{M: g.Bd, N: hk, K: hv, In: l.Shape.Dtype, Flags: gr}))
		if around {
			copies(2, g.Bd*hv*headDim*headDim, fp32)
			copies(1, g.Bd*hv*headDim, bf16)
		}
	case l.Shape.M&shapeflag.PrefillTriton != 0:
		var err error
		if dst, err = tritonPrefill(l, g, tri, c, w, hk, hv, gr, dst); err != nil {
			return dst, err
		}
	case g.Bp > 0:
		var err error
		if dst, err = prefill(o, l, g, c, w, hk, hv, gr, dst); err != nil {
			return dst, err
		}
	}
	if gr == 0 {
		var err error
		if dst, err = host(o, l, dst); err != nil {
			return dst, err
		}
	}
	return dst, nil
}

// verify is GDNAttnBackend.forward_extend under target verify (SGLang gdn_backend.py:1042-1172@v0.5.22): the indexed
// convolution over each request's rows, the fused query/key/value split and L2 norm, and the recurrent walk over the
// rows, which keeps the state after each of them.
func verify(l *plan.LoweredLayer, g geometry, tri facts.RowID, c, w, hk, hv int64, gr uint32, dst []op.Problem) []op.Problem {
	rows := g.Vn * g.Vw
	dst = append(dst,
		tagged(tri, dispatch.ProblemElementwise, mgdn.KernelStream,
			motif.Shape{M: rows * c, N: rows * c * bf16, K: rows * c * bf16, Batch: prepOps, Groups: prepSFUTenths, Flags: gr}))
	kind, past := int64(mgdn.KeepStates), int64(0)
	switch {
	case l.Shape.M&shapeflag.VerifyRecordsUpdates != 0:
		kind = mgdn.RecordUpdates
		if l.Shape.Dtype != plan.DtypeBF16 { // folded once the next two verifies might not fit: on average half full
			past = max(forward.ReplayRing-2*g.Vw, 0) / 2
		}
	case l.Shape.M&shapeflag.VerifyRecordsInputs != 0:
		kind = mgdn.RecordInputs
	case l.Shape.M&shapeflag.VerifyFlashInfer != 0:
		return append(dst,
			tagged(tri, dispatch.ProblemScan, mgdn.KernelConvUpdate, motif.Shape{M: g.Vn, N: c * g.Vw, K: w, Flags: gr}),
			tagged(tri, dispatch.ProblemScan, mgdn.KernelCuteDecode, motif.Shape{M: g.Vn, N: hk, K: hv, Batch: g.Vw, In: l.Shape.Dtype, Flags: gr}))
	}
	return append(dst,
		tagged(tri, dispatch.ProblemScan, mgdn.KernelSpecVerify,
			motif.Shape{M: g.Vn, N: g.Vw, K: c, Batch: hk, Groups: hv, Wide: [3]int64{w, kind, past}, In: l.Shape.Dtype, Flags: gr}))
}

// partedCopies are the index_select launches that part the convolution's input and the two gates into the verifies' rows and the
// prompts', and mergedCopies the index_copy_ ones that bring the outputs of both back together.
const partedCopies, mergedCopies = 3, 1

// fusedVerify is vLLM's core under speculation (_forward_core with spec_sequence_masks, qwen_gdn_linear_attn.py:2257-2700
// @3b3ffc97): the convolution's update over each verify's rows and their fused walk (csrc/gdn/fused_gdn_decode_kernel.cu),
// and a prompt's rows as without speculation.
// The walk beside a prompt is a Triton kernel of the same work (fused_sigmoid_gating_delta_rule_update).
func fusedVerify(o *forward.Lowerer, l *plan.LoweredLayer, g geometry, c, w, hk, hv int64, gr uint32, dst []op.Problem) ([]op.Problem, error) {
	at, err := row(o, Aten)
	if err != nil {
		return dst, err
	}
	both := g.Vn > 0 && g.Bp > 0
	parts := [2]int64{g.Vn * g.Vw, g.Pp}
	if both {
		for _, n := range parts {
			for _, wide := range [partedCopies]int64{c, hv, hv} {
				dst = append(dst, copyEW(at, n*wide, n*wide*bf16, n*wide*bf16, gr))
			}
		}
	}
	if g.Vn > 0 {
		dst = append(dst, tagged(o.Row(l), dispatch.ProblemScan, mgdn.KernelSpecVerify,
			motif.Shape{M: g.Vn, N: g.Vw, K: c, Batch: hk, Groups: hv, Wide: [3]int64{w, mgdn.KeepStates}, In: l.Shape.Dtype, Flags: gr}))
	}
	if g.Bp > 0 {
		if dst, err = prefill(o, l, g, c, w, hk, hv, gr, dst); err != nil {
			return dst, err
		}
	}
	if both {
		for _, n := range parts {
			for range mergedCopies {
				dst = append(dst, copyEW(at, n*hv*headDim, n*hv*headDim*bf16, n*hv*headDim*bf16, gr))
			}
		}
	}
	return dst, nil
}

// tritonPrefill is GDNAttnBackend.forward_extend with the Triton dispatcher (SGLang python/sglang/srt/layers/attention/
// linear/gdn_backend.py:378-560 and gdn_flashinfer.py, v0.5.14): causal_conv1d_fn, the fused query/key/value split and
// L2 norm, the fused gating (sigmoid and softplus, fp32), then the chunked delta rule, Triton's or FlashInfer's. A step
// mixes no decode rows.
func tritonPrefill(l *plan.LoweredLayer, g geometry, tri facts.RowID, c, w, hk, hv int64, gr uint32, dst []op.Problem) ([]op.Problem, error) {
	if g.Bd > 0 {
		return dst, fmt.Errorf("layer 5 (operators): gdn core entry (layer %d): the Triton prefill beside %d decode rows", l.Layer, g.Bd)
	}
	if l.Shape.Window == shapeflag.TrackEach {
		n := g.Bp * (hv*headDim*headDim + c*(w-1))
		wide := int64(fp32)
		if l.Shape.Dtype == plan.DtypeBF16 {
			wide = bf16
		}
		dst = append(dst, tagged(tri, dispatch.ProblemElementwise, mgdn.KernelStream, motif.Shape{M: n, N: n * wide, K: n * wide, Batch: 1, Flags: gr}))
	}
	dst = append(dst,
		tagged(tri, dispatch.ProblemScan, mgdn.KernelConvMixed, motif.Shape{N: g.Bp, K: g.Sqp, Batch: g.Pp, Groups: c, Wide: [3]int64{w}, Flags: gr}),
		tagged(tri, dispatch.ProblemElementwise, mgdn.KernelStream,
			motif.Shape{M: g.Pp * c, N: g.Pp * c * bf16, K: g.Pp * c * bf16, Batch: prepOps, Groups: prepSFUTenths, Flags: gr}),
		tagged(tri, dispatch.ProblemElementwise, mgdn.KernelStream,
			motif.Shape{M: g.Pp * hv * 2, N: g.Pp * hv * 2 * bf16, K: g.Pp * hv * 2 * fp32, Batch: prepOps, Groups: 10 * prepSFUTenths, Flags: gr}))
	rule := motif.Shape{M: g.Bp, N: g.Sqp, K: g.Pp, Batch: hk, Groups: hv, In: l.Shape.Dtype, Flags: gr}
	if l.Shape.M&shapeflag.PrefillFlashInfer != 0 {
		return flashInferExtend(l, tri, rule, dst), nil
	}
	return append(dst, tagged(tri, dispatch.ProblemScan, mgdn.KernelTritonChunk, rule)), nil
}

// flashInferExtend is FlashInferGDNKernel.extend (linear/kernels/gdn_flashinfer.py@v0.5.19): the norms of q and k
// (one launch each at v0.5.20 too, whose gdn_prefill_qkv_prepare_fwd merges them for a strided input alone), the decay's exponential, the states gathered from the pool, FlashInfer's chunked delta rule and the states written back.
func flashInferExtend(l *plan.LoweredLayer, tri facts.RowID, rule motif.Shape, dst []op.Problem) []op.Problem {
	hk, hv, t := rule.Batch, rule.Groups, rule.K
	ew := func(elems, rd, wr, ops, sfu int64) {
		dst = append(dst, tagged(tri, dispatch.ProblemElementwise, mgdn.KernelStream, motif.Shape{M: elems, N: rd, K: wr, Batch: ops, Groups: sfu, Flags: rule.Flags}))
	}
	qk := t * hk * headDim
	ew(qk, qk*bf16, qk*bf16, prepOps, prepSFUTenths)
	ew(qk, qk*bf16, qk*bf16, prepOps, prepSFUTenths)
	ew(t*hv, t*hv*fp32, t*hv*fp32, 1, 10*prepSFUTenths)
	state, wide := rule.M*hv*headDim*headDim, int64(fp32)
	if l.Shape.Dtype == plan.DtypeBF16 {
		wide = bf16
	}
	ew(state, state*wide, state*wide, 1, 0)
	if l.Shape.Window == shapeflag.TrackEach {
		rule.Wide[0] = 1 // the tracked state is a checkpoint of the kernel's
	}
	dst = append(dst, tagged(tri, dispatch.ProblemScan, mgdn.KernelChunk, rule))
	ew(state, state*wide, state*wide, 1, 0)
	return dst
}

// prefill is the core's launches for a step with prefill rows (round 3's launches, bp > 0).
func prefill(o *forward.Lowerer, l *plan.LoweredLayer, g geometry, c, w, hk, hv int64, gr uint32, dst []op.Problem) ([]op.Problem, error) {
	tri := o.Row(l)
	st, err := row(o, Stable)
	if err != nil {
		return dst, err
	}
	fi, err := row(o, FlashInfer)
	if err != nil {
		return dst, err
	}
	at, err := row(o, Aten)
	if err != nil {
		return dst, err
	}
	if g.Bd == 0 {
		dst = append(dst, tagged(st, dispatch.ProblemScan, mgdn.KernelPrefillConv,
			motif.Shape{M: g.Bp, N: g.Sqp, K: g.Pp, Batch: c, Groups: hv, Wide: [3]int64{w}, Flags: gr}))
	} else {
		dst = append(dst,
			tagged(tri, dispatch.ProblemScan, mgdn.KernelConvMixed,
				motif.Shape{M: g.Bd, N: g.Bp, K: g.Sqp, Batch: g.Pp, Groups: c, Wide: [3]int64{w}, Flags: gr}),
			tagged(tri, dispatch.ProblemElementwise, mgdn.KernelStream,
				motif.Shape{M: g.Pp * c, N: g.Pp * (c*bf16 + hv*fp32), K: g.Pp * (c*bf16 + hv*2*fp32), Batch: prepOps, Groups: prepSFUTenths, Flags: gr}),
			tagged(tri, dispatch.ProblemScan, mgdn.KernelSigmoidDec, motif.Shape{M: g.Bd, N: hk, K: hv, Flags: gr}),
			copyEW(at, g.Bd*hv*headDim, g.Bd*hv*headDim*bf16, g.Bd*hv*headDim*bf16, gr))
	}
	state := hv * headDim * headDim
	dst = append(dst,
		copyEW(at, g.Bp*state, g.Bp*state*fp32, g.Bp*state*fp32, gr),
		copyEW(at, g.Pp*hv*2, g.Pp*hv*2*bf16, g.Pp*hv*2*fp32, gr),
		tagged(fi, dispatch.ProblemScan, mgdn.KernelChunk, motif.Shape{M: g.Bp, N: g.Sqp, K: g.Pp, Batch: hk, Groups: hv, Flags: gr}),
		copyEW(at, g.Bp*state, g.Bp*state*fp32, g.Bp*state*fp32, gr))
	if blk := int64(l.Shape.Window); blk > 0 {
		if n := g.Bp * (g.Sqp / blk); n > 0 {
			dst = append(dst, copyEW(at, n*state, n*state*fp32, n*state*fp32, gr))
		}
	}
	return dst, nil
}

// host is the op's Python work in a step outside a full graph: the entry's EagerHost terms that
// hold (with no token or row conditions here: the op's work is per call), on the step's host channel.
func host(o *forward.Lowerer, l *plan.LoweredLayer, dst []op.Problem) ([]op.Problem, error) {
	var n plan.HostCount
	for _, t := range l.EagerHostTerms() {
		n = n.Add(t.Count)
	}
	if n.Ops+n.Views+n.Frames == 0 {
		return dst, nil
	}
	h, err := row(o, engineHost)
	if err != nil {
		return dst, err
	}
	var p op.Problem
	p.Row = h
	p.Desc = dispatch.ProblemDesc{Kind: dispatch.ProblemNone, Shape: motif.Shape{M: int64(math.Round(n.Ops)), HostViews: int64(math.Round(n.Views)),
		HostFrames: int64(math.Round(n.Frames)), Groups: motif.HostStep}}
	return append(dst, p), nil
}

// key: everything core reads of a step (geometryOf) and the padded tokens.
func key(o *forward.Lowerer, l *plan.LoweredLayer, s *op.Shape) (op.ContextKey, bool) {
	g := geometryOf(o, l, s)
	return op.ContextKey{g.Bd, g.Bp, g.Pp, g.Sqp, g.Vn, g.Vw}, true
}

// class: entries with the same Shape and host terms share their context prices.
func class(l *plan.LoweredLayer) int {
	mu.Lock()
	defer mu.Unlock()
	k := fmt.Sprint(l.Shape, l.Eager, l.EagerHostTerms())
	c, ok := classes[k]
	if !ok {
		c = len(classes)
		classes[k] = c
	}
	return c
}

var (
	mu      sync.Mutex
	classes = map[string]int{}
)

// PerRequest is a gdn_stream entry's HeadDim when it counts requests, not tokens.
const PerRequest = 1

// stream (plan.RoleGDNStream): one streaming kernel over the step's padded tokens whose SFU work is
// fractional (the gated norms' 0.1 per element). Entry Shape N elements, K bytes read and M bytes
// written per token, Heads CUDA-core operations and KVHeads SFU operations in tenths per element;
// HeadDim PerRequest counts the step's requests instead of its padded tokens (a per-request kernel:
// the model runner's mamba prefix-cache align kernel).
func stream(o *forward.Lowerer, l *plan.LoweredLayer, c *op.Counts, dst []op.Problem) ([]op.Problem, error) {
	n, rd, wr := int64(l.Shape.N), int64(l.Shape.K), int64(l.Shape.M)
	if n <= 0 || rd < 0 || wr < 0 || l.Shape.Heads < 0 || l.Shape.KVHeads < 0 || (l.Shape.HeadDim != 0 && l.Shape.HeadDim != PerRequest) {
		return dst, fmt.Errorf("layer 5 (operators): gdn stream entry (layer %d): %d elements, %d read, %d written per token, head dim %d",
			l.Layer, n, rd, wr, l.Shape.HeadDim)
	}
	t := max(o.Padded(c), 1)
	if l.Shape.HeadDim == PerRequest {
		t = max(int64(c.Requests), 1)
	}
	return append(dst, tagged(o.Row(l), dispatch.ProblemElementwise, mgdn.KernelStream, motif.Shape{M: t * n, N: t * rd, K: t * wr,
		Batch: int64(l.Shape.Heads), Groups: int64(l.Shape.KVHeads), Flags: forward.GraphFlag(l, c.Launch)})), nil
}

func init() {
	forward.RegisterRole(plan.RoleGDNCore, forward.Role{Context: core, Class: class, Key: key})
	forward.RegisterRole(plan.RoleGDNStream, forward.Role{Counts: stream})
}
