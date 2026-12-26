// Original to blis-vllm. EXPERIMENTAL (substrate/registry/experiments/invariance/DESIGN_R4.md §2,
// Layer 6). Qwen3.5's hybrid decoder layers on the layered forward (forward.go), by code analysis of
// vllm@3b3ffc977c (vllm/models/qwen3_5/nvidia/model.py, NV35 below; QGDN
// vllm/model_executor/layers/mamba/gdn/qwen_gdn_linear_attn.py; Q3N vllm/model_executor/models/qwen3_next.py),
// as round 3 lowers the MoE variant (step/recipes/_arch_qwen_next.py layers_qwen3_5, 88021c79a).
//
// Both architectures (Qwen3_5ForConditionalGeneration dense, Qwen3_5MoeForConditionalGeneration MoE)
// run the same decoder layer (NV35:290-486): Gemma RMSNorms on FlashInfer (NV35:189-230), at TP > 1
// absorbing the preceding row-parallel all-reduce (forward_fused, NV35:232-288; FlashInfer's TRT-LLM
// all-reduce fusion, use_fused_allreduce_norm NV35:313-318). A linear-attention layer: in_proj_qkvz, then
// in_proj_ba on an auxiliary stream at most 256 tokens under graph capture only (QGDN:1598-1616,
// _BA_PROJ_OVERLAP_MAX_TOKENS :254), the core custom op (RoleGDNCore), the gated RMSNorm (Triton
// fused_gdn_gated_rms_norm, models/qwen3_5/common/fused_gdn_gated_norm.py:117-137, z read strided),
// out_proj. A full-attention layer: qkv (query | gate | key | value, Q3N:322-345), the fused q/k
// Gemma RMSNorm + partial NeoX rope + gate split (Triton, layers/fused_qk_norm_rope.py), the KV write,
// FA3 (head 256), the sigmoid output gate (Q3N:485-499, use_fused_output_gate NV35:349), o_proj. The FFN:
// a dense gated MLP, or the MoE: the bf16 router, the routed experts and the shared expert with its
// sigmoid gate (qwen3_moe.py:126-133), the shared expert on the auxiliary stream at most 256 tokens
// (runner/shared_experts.py:130-161). Under expert parallelism the MoE output is complete
// (moe_partial_ok false, NV35:359-376): its all-reduce runs alone and the next norm is plain.
//
// Graphs. Qwen3.5 runs breakable CUDA graphs on CUDA by default (vllm/config/vllm.py:88-97,170-182,
// 936-960; compilation mode NONE): a uniform decode replays one full graph (the core op runs inside it,
// breakable_cudagraph.py:104-108); any other captured step replays graph segments between eager breaks
// at each layer's core op or attention (qwen_gdn_attention_core :3301, unified_attention_with_output
// attention.py:846), so the plan's piecewise pieces are one per layer plus one; a step above the
// capture ceiling, or every step of an eager plan, runs the forward's Python eagerly.
//
// Host counts. A layer's Python host work outside any graph (the eager_host entry) and the core op's
// at an eager break (the core entry's EagerHost) are the per-layer counts of
// substrate/registry/experiments/invariance/e2e/host_rows/qwen35_l6_counts.json (code analysis at the
// pin, checked against the public launch counts that file cites), split by class and by the parts below.
// Deviation: the KV write is a separate break under piecewise torch.compile but is captured in a
// breakable segment; the kv_write role still prices it outside the graph with the attention pair's
// Python (plan.HostActions.EagerAttention), one launch's host per attention layer.

package lowering

import (
	"fmt"
	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan/shapeflag"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/contracts/spec/model"
)

// The rows Qwen3.5's forward adds (kernel_impls_layered.json; kernels/coverage.json).
var (
	rowGemmaNorm      = forwardRow{plan.PrimElementwise, "flashinfer", "norm.gemma_rmsnorm[jit]"}
	rowTritonRecur    = forwardRow{plan.PrimRecurrentUpdate, "vllm-csrc", "triton.recurrent[jit]"}
	rowFIGDN          = forwardRow{plan.PrimRecurrentUpdate, "flashinfer", "gdn_prefill.chunk_gated_delta_rule[cute-dsl]"}
	qwen35Rows        = []forwardRow{rowTritonRecur, rowFIGDN, rowLamportQK, rowAten, rowTritonEW, rowGemmaNorm, rowActAndMul}
	qwen35HeadDim     = 128 // GDN linear_key_head_dim == linear_value_head_dim (QGDN; the kernels require 128)
	qwen35BAStreamMax = 256 // _BA_PROJ_OVERLAP_MAX_TOKENS (QGDN:254)
	qwen35SharedMax   = 256 // VLLM_SHARED_EXPERTS_STREAM_TOKEN_THRESHOLD (envs.py:338@3b3ffc97)
)

// Per-layer host action counts at the pin (e2e/host_rows/qwen35_l6_counts.json "pin_layer_parts";
// ops, views, frames; frames exclude the one frame per launch the launch term prices).
var (
	// The core custom op at an eager break: dispatch, _forward_core's metadata reads and slicing, the
	// prefill wrapper and FlashInfer's CuTe DSL host launch (counted at 2eae56c4ba, less the two
	// torch ops the Triton gather/scatter replace at f905e7007 and the conv the CUDA prefill conv
	// fuses at the pin; ±40%).
	qwen35CoreHost = plan.HostCount{Ops: 9, Views: 30, Frames: 65}
	// A linear-attention layer's other Python (two norms, in_proj_qkvz, in_proj_ba, the gated norm,
	// out_proj, module calls), block-FP8 projections (±30%).
	qwen35GDNMixerHost = plan.HostCount{Ops: 12, Views: 25, Frames: 54}
	// A full-attention layer's Python besides the KV update and attention pair (which the kv_write
	// role charges, plan.HostActions.EagerAttention): two norms, qkv, the fused q/k norm-rope-gate,
	// the output gate, o_proj, module calls; block-FP8 projections (±30%).
	qwen35AttnMixerHost = plan.HostCount{Ops: 11, Views: 20, Frames: 54}
	// A block-FP8 projection's Python over an unquantized one's (the input group quant and the
	// DeepGEMM / FlashInfer dispatch: 3/4/10 against 1/1/5).
	qwen35FP8LinearExtra = plan.HostCount{Ops: 2, Views: 3, Frames: 5}
	// The MoE FFN: the bf16 router (1/1/5), the fused MoE body (12/130/228, counted for MiniMax at
	// the pin and transferred ±15%) and the shared expert with its gate (10/10/32, ±30%).
	qwen35MoEHost = plan.HostCount{Ops: 23, Views: 141, Frames: 265}
	// The dense FFN: gate_up, SiluAndMul, down and the MLP module call (unquantized projections).
	qwen35MLPHost = plan.HostCount{Ops: 3, Views: 3, Frames: 18}
)

// qwen35 is the Qwen3.5 layer builder of one forward: what the layers share.
type qwen35 struct {
	f       *forwardBuilder
	moe, ep bool
	fp8     bool // block-FP8 projections (quant_method fp8, 128x128 weight blocks)
	// eagerMin is the fewest padded tokens at which a step runs the layers' Python (above the capture
	// ceiling; 0: every step outside a full graph, an eager plan).
	eagerMin int
	// captures is whether the plan captures any graph (the ba projection's aux stream runs only then).
	captures bool
	// block is the mamba block size under prefix caching (0: off).
	block int
	n     int // the stack's layers
	// join is set after an FFN whose auxiliary stream the next default-stream launch waits for.
	join bool
}

// qwen35Layer is the layerFunc for Qwen3.5 (forward.go): it reads the graph's quantization and the
// plan's graph policy once.
func qwen35Layer(p *plan.PoolPlan, g *model.Graph, n int, prefixCaching bool) (layerFunc, error) {
	q := &qwen35{n: n, captures: p.Graphs.Decode != plan.LaunchEager || p.Graphs.Other != plan.LaunchEager}
	if prefixCaching {
		// Under prefix caching the recurrent state is checkpointed at every block of the hybrid page
		// (round 3's _hybrid_block; the plan's page, vllm/platforms/interface.py:1180-1238).
		q.block = int(p.PageTokens)
	}
	switch {
	case g.Global.QuantMethod == "fp8" && g.Global.WeightDType == "fp8":
		if s := g.Global.WeightScale; s == nil || s.Elements != 128*128 {
			return nil, fmt.Errorf("layer 6 (engine lowering): Qwen3.5's fp8 weights are lowered as 128x128 blocks; the graph states %+v", g.Global.WeightScale)
		}
		q.fp8 = true
	case g.Global.WeightDType == "bf16" && (g.Global.QuantMethod == "" || g.Global.QuantMethod == "modelopt"):
		// ModelOpt's NVFP4 checkpoint quantizes the routed experts and keeps every projection in bf16 (the graph's weight_dtype).
	default:
		return nil, fmt.Errorf("layer 6 (engine lowering): Qwen3.5 is lowered for bf16, 128x128 block-FP8 or NVFP4 weights, not %s/%q",
			g.Global.WeightDType, g.Global.QuantMethod)
	}
	switch {
	case p.Graphs.Other == plan.LaunchPiecewise && p.Graphs.Ceiling > 0:
		q.eagerMin = int(p.Graphs.Ceiling) + 1
	case p.Graphs.Other == plan.LaunchGraph:
		return nil, fmt.Errorf("layer 6 (engine lowering): Qwen3.5 captures no full graph of a non-uniform step (breakable graphs, vllm/config/vllm.py:936-960)")
	}
	return q.layer, nil
}

func (q *qwen35) linear(n, k int, dtype model.DType) (forwardRow, plan.PrimitiveShape) {
	if q.fp8 && dtype != "bf16" {
		return rowFP8Linear, plan.PrimitiveShape{N: n, K: k, Format: fp8BlockFormat}
	}
	return rowCublas, plan.PrimitiveShape{N: n, K: k, Format: bf16Format}
}

// norm is a Gemma RMSNorm whose input is a row-parallel partial when partial (the fused all-reduce
// + norm at TP > 1), else the FlashInfer norm alone (fused add when residual).
func (q *qwen35) norm(i int, partial bool) {
	f := q.f
	if partial && f.tp > 1 {
		f.entry(i, plan.RoleAllReduceNorm, rowARNorm, plan.PrimitiveShape{N: f.H}, true, false)
		return
	}
	// gemma_fused_add_rmsnorm: x and residual read, both written (round 3's _gemma_add_norm: 4 bytes
	// read and written per element, 5 CUDA-core operations).
	f.entry(i, plan.RoleTokenStream, rowGemmaNorm, plan.PrimitiveShape{N: f.H, K: 4 * f.H, M: 4 * f.H, Heads: 5}, false, false)
}

func (q *qwen35) layer(f *forwardBuilder, i int, kind *model.LayerKind) error {
	q.f = f
	f.base = append(append([]forwardRow(nil), qwen35Rows...), rowCustomAR)
	if q.fp8 {
		f.base = append(f.base, rowFP8Linear)
		f.base = append(f.base, fp8LinearRows...)
	}
	n := func(role string) *model.Node { return roleNode(kind, role) }
	rec := nodeOf(kind, model.Op("RecurrentUpdate"), "")
	att := attentionNode(kind)
	ex := n("experts")
	if (rec == nil) == (att == nil) {
		return fmt.Errorf("layer 6 (engine lowering): Qwen3.5 layer kind %q has neither or both of a gated-delta-net and an attention mixer", kind.ID)
	}
	q.moe = ex != nil
	// The input norm absorbs the previous layer's FFN partial: a dense MLP's, or the MoE's without
	// expert parallelism (moe_partial_ok, NV35:359-376); the first layer's input has no residual.
	q.ep = q.moe && f.ep > 1
	partialFFN := !q.ep
	if i > 0 && q.ep && f.tp > 1 {
		f.entry(i, plan.RoleAllReduce, rowCustomAR, plan.PrimitiveShape{N: f.H}, true, false)
		q.joined()
	}
	q.norm(i, i > 0 && partialFFN)
	q.joined()
	host := plan.HostCount{}
	var err error
	if rec != nil {
		host, err = q.gdn(i, kind, rec)
	} else {
		host, err = q.attention(i, kind, att)
	}
	if err != nil {
		return err
	}
	q.norm(i, true)
	if q.moe {
		err = q.moeFFN(i, kind)
		host = host.Add(qwen35MoEHost)
	} else {
		err = q.mlp(i, kind)
		host = host.Add(qwen35MLPHost)
		if q.fp8 {
			host = host.Add(qwen35FP8LinearExtra.Scale(2))
		}
	}
	if err != nil {
		return err
	}
	// The layer's Python outside any graph: above the capture ceiling, or every non-full step of an
	// eager plan.
	f.entry(i, plan.RoleEagerHost, rowTritonEW, plan.PrimitiveShape{}, false, true)
	if l := f.last(); l != nil {
		l.EagerHost = &[]plan.HostTerm{{Count: host, MinTokens: q.eagerMin}}
	}
	if i == q.n-1 {
		if q.block > 0 {
			// The model runner's mamba prefix-cache align kernel, once a step outside any graph (Triton
			// preprocess_mamba_align_fused_kernel, vllm/v1/worker/gpu/model_states/mamba_hybrid.py:205-228;
			// round 3's mamba_align_preprocess: 64 elements of 8 bytes per request, 2 operations each).
			f.head = func(last, _ int) {
				f.entry(last, plan.RoleGDNStream, rowTritonRecur, plan.PrimitiveShape{N: 64, K: 64 * 8, M: 64 * 8, Heads: 2, HeadDim: 1}, false, true)
			}
		}
		f.finalNorm = func(last int) {
			if q.ep && f.tp > 1 {
				f.entry(last, plan.RoleAllReduce, rowCustomAR, plan.PrimitiveShape{N: f.H}, true, false)
				q.joined()
			}
			q.norm(last, partialFFN)
			q.joined()
		}
	}
	return nil
}

// gdn is a linear-attention mixer; it returns the layer's host count outside the core op.
func (q *qwen35) gdn(i int, kind *model.LayerKind, rec *model.Node) (plan.HostCount, error) {
	f := q.f
	n := func(role string) *model.Node { return roleNode(kind, role) }
	qkvz, ba, out := n("recurrent_in_proj_qkvz"), n("recurrent_in_proj_ba"), n("mixer_out")
	if qkvz == nil || ba == nil || out == nil {
		return plan.HostCount{}, fmt.Errorf("layer 6 (engine lowering): Qwen3.5 layer kind %q lacks in_proj_qkvz, in_proj_ba or out_proj", kind.ID)
	}
	d, hvAll := qwen35HeadDim, rec.NumHeads
	if rec.RecurrentKind != model.RecurrentKind("gdn") || hvAll <= 0 || qkvz.N%d != 0 {
		return plan.HostCount{}, fmt.Errorf("layer 6 (engine lowering): Qwen3.5 layer kind %q: recurrent kind %q, %d value heads, qkvz %d",
			kind.ID, rec.RecurrentKind, hvAll, qkvz.N)
	}
	hkAll := (qkvz.N/d - 2*hvAll) / 2 // qkvz = [q, k, v, z]: 2·Hk·D + 2·Hv·D
	tp := f.tp
	if hkAll <= 0 || hkAll%tp != 0 || hvAll%tp != 0 || (2*hkAll+hvAll)*d != rec.IntermediateSize || out.K != hvAll*d {
		return plan.HostCount{}, fmt.Errorf("layer 6 (engine lowering): Qwen3.5 layer kind %q: key heads %d, value heads %d over %d ranks, conv channels %d",
			kind.ID, hkAll, hvAll, tp, rec.IntermediateSize)
	}
	hk, hv := hkAll/tp, hvAll/tp
	r, s := q.linear(qkvz.N/tp, f.H, qkvz.WeightDType)
	f.entry(i, plan.RoleLinear, r, s, false, false)
	f.join()
	r, s = q.linear(ba.N/tp, f.H, ba.WeightDType)
	f.entry(i, plan.RoleLinear, r, s, false, false)
	if q.captures {
		f.lane(1, qwen35BAStreamMax) // the aux stream runs only under capture (QGDN:1614-1615)
	}
	f.entry(i, plan.RoleGDNCore, rowTritonRecur, plan.PrimitiveShape{Heads: hv, KVHeads: hk, HeadDim: d, N: (2*hk + hv) * d, K: rec.ConvKernel, Window: q.block}, false, false)
	f.join()
	if l := f.last(); l != nil {
		l.EagerHost = &[]plan.HostTerm{{Count: qwen35CoreHost}}
	}
	// fused_gdn_gated_rms_norm: the core output (fp32 accumulate) and z read, bf16 written; 8 CUDA-core
	// and 0.1 SFU operations per element (round 3's gated_norm).
	f.entry(i, plan.RoleGDNStream, rowTritonRecur, plan.PrimitiveShape{N: hv * d, K: hv * d * 4, M: hv * d * 2, Heads: 8, KVHeads: 1}, false, false)
	r, s = q.linear(f.H, out.K/tp, out.WeightDType)
	f.entry(i, plan.RoleLinear, r, s, false, false)
	host := qwen35GDNMixerHost
	if !q.fp8 {
		host = host.Add(qwen35FP8LinearExtra.Scale(-2))
	}
	return host, nil
}

// attention is a full-attention mixer; it returns the layer's host count besides the attention pair.
func (q *qwen35) attention(i int, kind *model.LayerKind, att *model.Node) (plan.HostCount, error) {
	f := q.f
	qkv, o := roleNode(kind, "qkv_proj"), roleNode(kind, "o_proj")
	if qkv == nil || o == nil {
		return plan.HostCount{}, fmt.Errorf("layer 6 (engine lowering): Qwen3.5 attention kind %q lacks qkv_proj or o_proj", kind.ID)
	}
	tp, d := f.tp, att.HeadDim
	hq, hk := att.NumQHeads/tp, max(att.NumKVHeads/tp, 1)
	if att.NumQHeads%tp != 0 || qkv.N != (2*att.NumQHeads+2*att.NumKVHeads)*d {
		return plan.HostCount{}, fmt.Errorf("layer 6 (engine lowering): Qwen3.5 attention kind %q: %d/%d heads of %d over %d ranks, qkv %d (query | gate | key | value)",
			kind.ID, att.NumQHeads, att.NumKVHeads, d, tp, qkv.N)
	}
	r, s := q.linear((2*hq+2*hk)*d, f.H, qkv.WeightDType)
	f.entry(i, plan.RoleLinear, r, s, false, false)
	// fused_qk_rmsnorm_rope_gate: q, gate and k heads read and written, a rope row per token; 8 CUDA-core
	// and 0.1 SFU operations per element (round 3's qk_norm_rope_gate, rope over the full head: the
	// partial_rotary_factor is not in the graph).
	w := (2*hq + hk) * d
	f.entry(i, plan.RoleGDNStream, rowTritonEW, plan.PrimitiveShape{N: w, K: w*2 + d*4, M: w * 2, Heads: 8, KVHeads: 1}, false, false)
	// FlashAttention 3 over a bf16 cache on compute capability 9, FlashInfer's TRT-LLM kernels on 10 over an fp8 one.
	row, cache, dtype, err := f.minimaxAttention(d)
	if err != nil {
		return plan.HostCount{}, err
	}
	f.entry(i, plan.RoleKVWrite, rowKVWrite, plan.PrimitiveShape{KVHeads: hk, HeadDim: d, Format: cache}, false, false)
	f.entry(i, plan.RoleAttention, row, plan.PrimitiveShape{Heads: hq, KVHeads: hk, HeadDim: d, Window: att.Window, Dtype: dtype}, false, false)
	// fused_sigmoid_gate_mul: attention output and gate read (fp32 gate), bf16 written.
	f.entry(i, plan.RoleTokenStream, rowTritonEW, plan.PrimitiveShape{N: hq * d, K: hq * d * 4, M: hq * d * 2, Heads: 4, KVHeads: 1}, false, false)
	r, s = q.linear(f.H, hq*d, o.WeightDType)
	f.entry(i, plan.RoleLinear, r, s, false, false)
	f.extra[rowKVWrite], f.extra[row] = true, true
	host := qwen35AttnMixerHost
	if !q.fp8 {
		host = host.Add(qwen35FP8LinearExtra.Scale(-2))
	}
	return host, nil
}

// mlp is the dense FFN: gate_up, SiluAndMul (the CUDA op: compilation mode NONE), down.
func (q *qwen35) mlp(i int, kind *model.LayerKind) error {
	f := q.f
	gu, dn := roleNode(kind, "mlp_gate_up"), roleNode(kind, "mlp_down")
	if gu == nil || dn == nil || gu.N%(2*f.tp) != 0 || dn.K%f.tp != 0 {
		return fmt.Errorf("layer 6 (engine lowering): Qwen3.5 layer kind %q lacks a gate_up/down MLP divisible over %d ranks", kind.ID, f.tp)
	}
	is := gu.N / 2 / f.tp
	r, s := q.linear(2*is, f.H, gu.WeightDType)
	f.entry(i, plan.RoleLinear, r, s, false, false)
	f.entry(i, plan.RoleTokenStream, rowActAndMul, plan.PrimitiveShape{N: is, K: 2 * is * 2, M: is * 2, Heads: 4, KVHeads: 1}, false, false)
	r, s = q.linear(f.H, is, dn.WeightDType)
	f.entry(i, plan.RoleLinear, r, s, false, false)
	return nil
}

// moeFFN is the MoE: the bf16 router, the routed experts (block-FP8: Triton without expert
// parallelism, FlashInfer CUTLASS with it, fused_moe/oracle/fp8.py:128-138; NVFP4: FlashInfer's TRT-LLM kernels on compute
// capability 10, which lead fused_moe/oracle/nvfp4.py select_nvfp4_moe_backend), the shared expert and its sigmoid gate on the
// auxiliary stream at most 256 tokens. Expert parallelism inside one tensor-parallel group dispatches nothing: each rank runs its
// own experts over every token, and TrtLlmNvFp4ExpertsMonolithic, which routes too, stands (_supports_parallel_config).
func (q *qwen35) moeFFN(i int, kind *model.LayerKind) error {
	f := q.f
	n := func(role string) *model.Node { return roleNode(kind, role) }
	ex, router, sgu, sdn, sg := n("experts"), n("router"), n("shared_gate_up"), n("shared_down"), n("shared_expert_gate")
	if ex == nil || router == nil || sgu == nil || sdn == nil || sg == nil {
		return fmt.Errorf("layer 6 (engine lowering): Qwen3.5 MoE kind %q lacks its router, experts, shared expert or shared gate", kind.ID)
	}
	nvfp4 := ex.WeightDType == model.DTypeNVFP4
	if !q.fp8 && !nvfp4 {
		return fmt.Errorf("layer 6 (engine lowering): Qwen3.5's routed experts are lowered for 128x128 block-FP8 and NVFP4 weights only (the experts role has no bf16 lowering)")
	}
	experts, expertN, err := minimaxExperts(f, ex.N)
	if err != nil {
		return err
	}
	format, heads := fp8BlockMoEFormat, 0
	if nvfp4 {
		if experts != rowTRTLLMMoE {
			return fmt.Errorf("layer 6 (engine lowering): Qwen3.5's NVFP4 experts are lowered on FlashInfer's TRT-LLM kernels (compute capability 10) only")
		}
		format = nvfp4Format
	}
	if experts == rowTRTLLMMoE && f.ep > 1 {
		heads = shapeflag.OwnTokens
	}
	actQuant, err := f.tritonActQuant(experts)
	if err != nil {
		return err
	}
	if f.ep > 1 {
		f.extra[rowMoERouting] = true
	} else {
		for _, r := range tritonMoERows {
			f.extra[r] = true
		}
	}
	f.entry(i, plan.RoleRouter, rowCublas, plan.PrimitiveShape{N: router.N, K: f.H, Format: bf16Format}, false, false)
	f.join()
	f.entry(i, plan.RoleExperts, experts, plan.PrimitiveShape{M: ex.TopK, N: expertN, K: f.H, Experts: ex.Experts, Spread: ex.SpreadMilli(), Format: format,
		Heads: heads, KVHeads: f.ep, HeadDim: actQuant}, false, false)
	is := sgu.N / 2 / f.tp
	r, s := q.linear(2*is, f.H, sgu.WeightDType)
	f.entry(i, plan.RoleLinear, r, s, false, false)
	f.lane(1, qwen35SharedMax)
	f.entry(i, plan.RoleTokenStream, rowActAndMul, plan.PrimitiveShape{N: is, K: 2 * is * 2, M: is * 2, Heads: 4, KVHeads: 1}, false, false)
	f.lane(1, qwen35SharedMax)
	r, s = q.linear(f.H, is, sdn.WeightDType)
	f.entry(i, plan.RoleLinear, r, s, false, false)
	f.lane(1, qwen35SharedMax)
	f.entry(i, plan.RoleLinear, rowCublas, plan.PrimitiveShape{N: sg.N, K: f.H, Format: bf16Format}, false, false)
	f.lane(1, qwen35SharedMax)
	// sigmoid(shared_expert_gate) times the shared output.
	f.entry(i, plan.RoleTokenStream, rowTritonEW, plan.PrimitiveShape{N: f.H, K: f.H*2 + 4, M: f.H * 2, Heads: 4, KVHeads: 1}, false, false)
	f.lane(1, qwen35SharedMax)
	q.join = true
	return nil
}

// joined marks the entry just emitted as the join after an FFN's auxiliary stream (once).
func (q *qwen35) joined() {
	if q.join {
		q.f.join()
		q.join = false
	}
}
