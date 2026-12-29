// Original to blis. EXPERIMENTAL (substrate/registry/experiments/invariance/DESIGN_R4.md §2, Layer 5).
// Ports round 3's dense latent-attention layer at vLLM 3b3ffc97 (88021c79a): step/recipes/_arch_kimi.py
// _mla_split (:102-114, the decode/prefill split at FLASH_ATTN_MLA's reorder threshold), dec (:178-202),
// pre (:205-245), qkv_a_norms (:160-164), shared (:259-266) and the dense layer-0 mlp (:268-274). vLLM
// sources (cited there): vllm/model_executor/layers/attention/mla_attention.py:1521-1560 (W_UK_T bmm into
// the q concat), :1784-1830 (W_UV bmm), :3262-3380 (chunked context), :3541-3618 (forward_mha);
// vllm/v1/attention/backends/mla/flashattn_mla.py:123-126 (reorder 512), :227-232 (split bound),
// :348-395 (FA3 varlen with q_v); vllm/model_executor/models/deepseek_v2.py:247-292, 362-375.

// Package mla registers the latent-attention roles: plan.RoleMLAAttention, plan.RoleMLANorms and
// plan.RoleGatedMLP.
//
// RoleMLAAttention entry convention (Layer 6 emits): KernelImpl the FA3 row; Shape.Heads the query
// heads on this rank, HeadDim the latent width (kv_lora_rank), N the no-rope q/k dim, K the rope dim,
// M the value head dim, Window the backend's reorder threshold (a request scheduling at most this many
// tokens runs the absorbed decode path). The plan's ForwardRows list cuBLAS (the bmm and kv_b_proj),
// PyTorch aten (the concats and the output copy) and the attention auxiliaries (gather, merge).
package mla

import (
	"fmt"
	"math"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan/shapeflag"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/dispatch"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/facts"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif"
	mgemm "github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/gemm"
	mm "github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/mla"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/motifs"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/op"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/op/forward"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/op/forward/linear"
)

// The rows the roles run beside their entries' own.
var (
	Cublas = [2]string{"cublas", "cublasLtMatmul[precompiled]"}
	Aten   = [2]string{"pytorch", "aten"}
	Aux    = [2]string{"vllm-csrc", "_C.attention_aux"}
	// Inductor is the gated MLP's activation row (silu_and_mul compiled by Inductor).
	Inductor = [2]string{"pytorch", "inductor[triton-jit]"}
	// FA4 is FlashAttention 4, vLLM's latent prefill on compute capability 10.
	FA4 = [2]string{"vllm-flash-attn", "cute.flash_attn_varlen_func[jit]"}
	// SGLangFA3 is FlashAttention 3 as SGLang runs it, its latent prefill on compute capability 9.
	SGLangFA3 = [2]string{"sgl-flash-attn3", "flash_attn_varlen_func"}
)

// Row is a kernel row's library and variant.
type Row struct{ Library, Variant string }

// TRTRow is FlashInfer's generated attention.
var TRTRow = Row{"flashinfer", "BatchPrefillWithPagedKVCacheWrapper[fa2]"}

// PlannedFA2 is FlashInfer's planned latent attention where its FA2 path stands, which takes the query's parts apart: what a
// captured prefill runs beside the generated decode, whose kernels no captured graph feeds a prefill to (SGLang's
// TRTLLMMLABackend.init_forward_metadata, fallback_to_flashinfer_impl@c4af57ff).
var PlannedFA2 = Row{"flashinfer", "BatchMLAPagedAttentionWrapper[fa2]"}

const bf16 int64 = 2

// Operations per element of the streaming launches round 3 states: the concats and copies 1, the
// RMSNorms 5, silu-and-mul 4 and 1 SFU, the merge of states 6 and 1 SFU.
const (
	ccCopy   = 1
	ccRotate = 4 // misc.rotary's
	ccNorm   = 5
	ccAct    = 4
	sfuAct   = 1
	ccMerge  = 6
	sfuMrg   = 1
	lseF32   = 8 // the two fp32 LSEs read per (token, head) by the merge
)

func rowOf(o *forward.Lowerer, r [2]string) (facts.RowID, error) { return o.RowFor(r[0], r[1]) }

func ew(row facts.RowID, elems, rd, wr, cc, sfu int64, flags uint32) op.Problem {
	var p op.Problem
	p.Row = row
	p.Desc = dispatch.ProblemDesc{Kind: dispatch.ProblemElementwise, Shape: motif.Shape{M: elems, N: rd, K: wr, Batch: cc, Groups: sfu, Flags: flags}}
	return p
}

func gemm(row facts.RowID, m, n, k int64, flags uint32) op.Problem {
	var p op.Problem
	p.Row = row
	p.Desc = dispatch.ProblemDesc{Kind: dispatch.ProblemGEMM, Shape: motif.Shape{M: m, N: n, K: k, In: plan.DtypeBF16, Out: plan.DtypeBF16, Flags: flags}}
	return p
}

func bmm(row facts.RowID, m, n, k, heads int64, flags uint32) op.Problem {
	p := gemm(row, m, n, k, flags|mm.FlagMLA)
	p.Desc.Shape.Batch = heads
	return p
}

func attn(row facts.RowID, s motif.Shape) op.Problem {
	var p op.Problem
	p.Row = row
	if s.In == "" {
		s.In = plan.DtypeBF16
	}
	s.Out = plan.DtypeBF16
	s.Flags |= mm.FlagMLA
	p.Desc = dispatch.ProblemDesc{Kind: dispatch.ProblemAttention, Shape: s}
	return p
}

func roundEven(sum, n int64) int64 { return int64(math.RoundToEven(float64(sum) / float64(n))) }

type geom struct{ hl, lat, nope, rope, vd, reorder int64 }

func geometry(l *plan.LoweredLayer) (geom, error) {
	g := geom{int64(l.Shape.Heads), int64(l.Shape.HeadDim), int64(l.Shape.N), int64(l.Shape.K), int64(l.Shape.M), int64(l.Shape.Window)}
	if g.hl <= 0 || g.lat <= 0 || g.nope <= 0 || g.rope < 0 || g.rope == 0 && l.Role != plan.RoleDSAAttention && l.Role != plan.RoleTokenAttention || g.vd <= 0 || g.reorder <= 0 || l.Shape.KVHeads != 1 {
		return g, fmt.Errorf("layer 5 (operators): mla attention entry (layer %d) states heads %d, latent %d, nope %d, rope %d, v %d, reorder %d, kv heads %d",
			l.Layer, g.hl, g.lat, g.nope, g.rope, g.vd, g.reorder, l.Shape.KVHeads)
	}
	return g, nil
}

// context is a layer's latent attention over the step: requests scheduling at most the reorder
// threshold (decoders, short prefills and extends) run the absorbed path at their mean shape, the
// others the MHA path (round 3's _mla_split; means rounded half to even).
func context(o *forward.Lowerer, l *plan.LoweredLayer, s *op.Shape, dst []op.Problem) ([]op.Problem, error) {
	return attention(o, l, s, false, dst)
}

// contextQV is plan.RoleMLAAttentionQV: the absorbed path with the query's parts passed apart (no
// concat). A step outside a full graph runs the attention eagerly between captured pieces, and the
// eager wrapper copies the output rows into the captured buffer (one streaming copy of the step's
// tokens' latent outputs). Where the entry states kv_b_proj's format (Shape.Format), a prefill no captured graph runs takes the
// MHA path whole (SGLang's _handle_attention_backend, attention_backend_handler.py@v0.5.12: a captured prefill is pinned to the
// absorbed path, an eager one without a cached prefix is MHA_ONE_SHOT); where it states none, that path is refused.
func contextQV(o *forward.Lowerer, l *plan.LoweredLayer, s *op.Shape, dst []op.Problem) ([]op.Problem, error) {
	return attention(o, l, s, true, dst)
}

func attention(o *forward.Lowerer, l *plan.LoweredLayer, s *op.Shape, qv bool, dst []op.Problem) ([]op.Problem, error) {
	g, err := geometry(l)
	if err != nil {
		return dst, err
	}
	bd, td, sd := int64(s.Decodes.Count), int64(s.Decodes.Count), s.Decodes.Context
	longest := int64(s.Decodes.Longest)
	var bp, pp, cp int64
	eagerMHA := qv && s.Launch == plan.LaunchEager && l.Shape.Format.PayloadBits > 0
	prefill := s.Prefill
	// A step of speculative verifies, and the drafter's pass over the same rows, runs absorbed whatever the reorder threshold:
	// SGLang takes the multi-head path for an extend without speculation alone (attention_backend_handler.py
	// is_extend_without_speculative@v0.5.12) and hands the decode kernel each request's rows as one query of that length
	// (trtllm_mla_backend.py forward_extend). Verifies beside a prefill are vLLM's, whose threshold decides them.
	if n, w, listed := forward.VerifiesOf(s); n > 0 && listed == len(prefill) {
		bd, td, sd = bd+n, td+n*w, sd+int64(s.Verifies.Context)
		longest = max(longest, int64(s.Verifies.Longest))
		for _, r := range prefill {
			sd += int64(r.Computed + r.Scheduled)
			longest = max(longest, int64(r.Computed+r.Scheduled))
		}
		prefill = nil
	}
	for _, r := range prefill {
		n, c := int64(r.Scheduled), int64(r.Computed)
		if n <= g.reorder && !eagerMHA {
			bd, td, sd, longest = bd+1, td+n, sd+c+n, max(longest, c+n)
			continue
		}
		if qv && !eagerMHA {
			return dst, fmt.Errorf("layer 5 (operators): mla_attention_qv entry (layer %d): a request scheduling %d tokens is over the absorbed bound %d, and the MHA path is not lowered for this role", l.Layer, n, g.reorder)
		}
		bp, pp, cp = bp+1, pp+n, cp+c
	}
	cb, err := rowOf(o, Cublas)
	if err != nil {
		return dst, err
	}
	at, err := rowOf(o, Aten)
	if err != nil {
		return dst, err
	}
	fa := o.Row(l)
	generated := o.Stands(l, TRTRow.Library, TRTRow.Variant)
	captured := generated && qv && s.Launch == plan.LaunchPiecewise
	if captured {
		if fa, err = o.RowFor(PlannedFA2.Library, PlannedFA2.Variant); err != nil {
			return dst, err
		}
	}
	// The generated decode's row runs no prefill where the plan names FlashAttention's too: vLLM's prefill backend is its own
	// choice (vllm/v1/attention/backends/mla/prefill/selector.py, v0.21.0).
	pre := fa
	if generated {
		if r, ok := o.RowOK(FA4[0], FA4[1]); ok {
			pre = r
		} else if r, ok := o.RowOK(VLLMFA3[0], VLLMFA3[1]); ok {
			pre = r
		}
	}
	if o.Stands(l, FlashMLA[0], FlashMLA[1]) { // likewise, vLLM's
		if pre, err = rowOf(o, VLLMFA3); err != nil {
			return dst, err
		}
	}
	if o.Stands(l, TileLang[0], TileLang[1]) { // a sparse kernel: a prefill that attends whole is FlashAttention's
		if pre, err = rowOf(o, SGLangFA3); err != nil {
			return dst, err
		}
	}
	if bd > 0 {
		var gf uint32
		if !l.Eager && s.Launch == plan.LaunchGraph {
			gf = motifs.FlagGraph
		}
		q := max(1, roundEven(td, bd))
		tok, ctx := bd*q, roundEven(sd, bd)
		el := tok * g.hl * g.rope
		f := gf | mm.FlagAbsorbed | uint32(g.rope)<<mm.DimShift
		if c := o.Plan.Graphs.Ceiling; c > 0 && td <= int64(c) {
			f |= mm.FlagSplitCap
		}
		dst = append(dst, bmm(cb, tok, g.lat, g.nope, g.hl, gf))
		if l.Shape.Experts&shapeflag.JoinsQuery != 0 {
			whole := el + tok*g.hl*g.lat
			dst = append(dst, ew(at, whole, whole*bf16, whole, ccCopy+ccRotate, 0, gf))
		} else if !qv || generated && !captured { // the generated decode takes one query
			dst = append(dst, ew(at, el, el*bf16, el*bf16, ccCopy, 0, gf))
		}
		dst = append(dst, attn(fa, motif.Shape{Batch: bd, M: q, K: ctx, Wide: [3]int64{1: longest}, N: g.lat, Groups: g.hl<<16 | 1, In: l.Shape.Dtype, Flags: f,
			Linked: gf != 0 && l.Shape.Experts&shapeflag.LinkedDecode != 0}))
		if qv && gf == 0 {
			ol := tok * g.hl * g.lat
			dst = append(dst, ew(at, ol, ol*bf16, ol*bf16, ccCopy, 0, 0))
		}
		dst = append(dst, bmm(cb, tok, g.vd, g.lat, g.hl, gf))
	}
	if bp == 0 {
		return dst, nil
	}
	sq, pfx := roundEven(pp, bp), roundEven(cp, bp)
	p, qk := bp*sq, g.nope+g.rope
	heads := g.hl<<16 | g.hl
	vflag := uint32(g.vd) << mm.DimShift
	if dst, err = expand(o, l, cb, p, g, dst); err != nil {
		return dst, err
	}
	dst = append(dst,
		ew(at, p*g.hl*qk, p*g.hl*qk*bf16, p*g.hl*qk*bf16, ccCopy, 0, 0))
	if pfx > 0 {
		ct := bp * pfx
		if dst, err = expand(o, l, cb, ct, g, dst); err != nil {
			return dst, err
		}
		dst = append(dst,
			ew(at, ct*g.hl*qk, ct*g.hl*qk*bf16, ct*g.hl*qk*bf16, ccCopy, 0, 0))
	}
	dst = append(dst, attn(pre, motif.Shape{Batch: bp, M: sq, K: sq, N: qk, Groups: heads, Flags: vflag}))
	pv := p * g.hl * g.vd
	if pfx == 0 {
		return append(dst, ew(at, pv, pv*bf16, pv*bf16, ccCopy, 0, 0)), nil
	}
	ax, err := rowOf(o, Aux)
	if err != nil {
		return dst, err
	}
	ct := bp * pfx
	lr := ct * (g.lat + g.rope)
	return append(dst,
		auxEw(ax, lr, lr*bf16*2, ccCopy, 0),
		attn(pre, motif.Shape{Batch: bp, M: sq, K: pfx, N: qk, Groups: heads, Flags: vflag | mm.FlagContext}),
		auxEw(ax, pv, p*g.hl*(g.vd*bf16*2+lseF32)+pv*bf16, ccMerge, sfuMrg)), nil
}

// expand is kv_b_proj, which turns t latent rows into the heads' keys and values: bf16 on cuBLAS, or a block-FP8 weight on
// linear.FP8Row after the group quantization of its input.
func expand(o *forward.Lowerer, l *plan.LoweredLayer, cb facts.RowID, t int64, g geom, dst []op.Problem) ([]op.Problem, error) {
	n := g.hl * (g.nope + g.vd)
	if l.Shape.Format == linear.FP8Block128 {
		return linear.FP8GEMM(o, linear.FP8Row(o), t, n, g.lat, 0, dst)
	}
	return append(dst, gemm(cb, t, n, g.lat, 0)), nil
}

// auxEw is an attention auxiliary streaming launch (mla.KernelElementwise): elems, bytes moved, operations.
func auxEw(row facts.RowID, elems, bytes, cc, sfu int64) op.Problem {
	var p op.Problem
	p.Row = row
	p.Desc = dispatch.ProblemDesc{Kind: dispatch.ProblemElementwise, Shape: motif.Shape{M: elems, N: bytes, Batch: cc, Groups: sfu, Flags: mm.FlagMLA}}
	return p
}

// class: every layer of one geometry shares its context prices.
func class(l *plan.LoweredLayer) int {
	return l.Shape.Heads<<20 ^ l.Shape.HeadDim<<8 ^ l.Shape.K ^ l.Shape.N<<12 ^ l.Shape.M<<4
}

// norms: q_a_layernorm and kv_a_layernorm, one Inductor kernel over the q-latent and kv-latent widths
// (Shape.N), reading and writing them (fusion of the two guessed in round 3).
func norms(o *forward.Lowerer, l *plan.LoweredLayer, c *op.Counts, dst []op.Problem) ([]op.Problem, error) {
	w := int64(l.Shape.N)
	if w <= 0 {
		return dst, fmt.Errorf("layer 5 (operators): mla norms entry (layer %d) states width %d", l.Layer, w)
	}
	n := o.Padded(c) * w
	return append(dst, ew(o.Row(l), n, n*bf16, n*bf16, ccNorm, 0, forward.GraphFlag(l, c.Launch))), nil
}

// gatedMLP: a gated MLP on the entry's row (cuBLAS for bf16, the 4-bit linear for NVFP4, DeepGEMM for block FP8): the gate-up GEMM (2·N), silu-and-mul on the
// Inductor row, the down GEMM. Shape: N the per-rank intermediate, K the hidden size, M the most tokens
// at which it runs on the side stream (the shared expert overlapping the routed experts at most 256
// tokens, fused_moe/runner/shared_experts.py:74-139@3b3ffc97; 0: never).
func gatedMLP(o *forward.Lowerer, l *plan.LoweredLayer, c *op.Counts, dst []op.Problem) ([]op.Problem, error) {
	i, h := int64(l.Shape.N), int64(l.Shape.K)
	if i <= 0 || h <= 0 {
		return dst, fmt.Errorf("layer 5 (operators): gated mlp entry (layer %d) states intermediate %d, hidden %d", l.Layer, i, h)
	}
	ind, err := rowOf(o, Inductor)
	if err != nil {
		return dst, err
	}
	t := o.Padded(c)
	gf := forward.GraphFlag(l, c.Launch)
	var stream uint8
	if b := int64(l.Shape.M); b > 0 && t <= b {
		stream = 1
	}
	act, first := ew(ind, t*i, t*2*i*bf16, t*i*bf16, ccAct, sfuAct, gf), len(dst)
	if l.Shape.Format == linear.FP8Block128 {
		if dst, err = linear.FP8GEMM(o, linear.FP8Row(o), t, 2*i, h, gf, dst); err != nil {
			return dst, err
		}
		if dst, err = linear.FP8GEMM(o, linear.FP8Row(o), t, h, i, gf, append(dst, act)); err != nil {
			return dst, err
		}
	} else if in := linear.FusedInput(l.Shape.Format); in != "" && l.Shape.Heads == shapeflag.FusedActivation {
		dst = linear.Fused(o, l, in, t, 2*i, h, gf|mgemm.FlagFusedActivation, dst)
		dst = linear.Fused(o, l, in, t, h, i, gf|mgemm.FlagQuantizedInput, dst)
	} else if in != "" {
		dst = append(linear.Fused(o, l, in, t, 2*i, h, gf, dst), act)
		dst = linear.Fused(o, l, in, t, h, i, gf, dst)
	} else {
		dst = append(dst, gemm(o.Row(l), t, 2*i, h, gf), act, gemm(o.Row(l), t, h, i, gf))
	}
	for k := first; k < len(dst); k++ {
		dst[k].Stream = stream
	}
	return dst, nil
}

// kvWrite: concat_and_cache_mla (unified_mla_kv_cache_update, mla_attention.py:916-958@3b3ffc97), the
// split op outside piecewise graphs: the step's tokens, unpadded, one latent row each (Shape.KVHeads 1,
// HeadDim the row width, Format its element size). Outside a full graph the attention split ops'
// Python work rides on this launch (plan.HostActions.EagerAttention, per layer), as for the dense write.
func kvWrite(o *forward.Lowerer, l *plan.LoweredLayer, c *op.Counts, dst []op.Problem) ([]op.Problem, error) {
	var p op.Problem
	p.Row = o.Row(l)
	s := motif.Shape{M: int64(c.Tokens), Groups: int64(l.Shape.KVHeads), N: int64(l.Shape.HeadDim), K: int64(l.Shape.Format.PayloadBits / 8), Flags: mm.FlagMLA}
	if !l.Eager && c.Launch == plan.LaunchGraph {
		s.Flags |= forward.GraphFlag(l, c.Launch)
	} else {
		e := o.Plan.HostActions.EagerAttention
		s.Batch = int64(e.Ops + e.Views + e.Frames)
	}
	p.Desc = dispatch.ProblemDesc{Kind: dispatch.ProblemElementwise, Shape: s}
	return append(dst, p), nil
}

func init() {
	forward.RegisterRole(plan.RoleMLAKVWrite, forward.Role{Counts: kvWrite})
	forward.RegisterRole(plan.RoleMLAAttention, forward.Role{Context: context, Class: class})
	forward.RegisterRole(plan.RoleMLAAttentionQV, forward.Role{Context: contextQV, Class: class})
	forward.RegisterRole(plan.RoleMLANorms, forward.Role{Counts: norms})
	forward.RegisterRole(plan.RoleGatedMLP, forward.Role{Counts: gatedMLP})
}
