// Original to blis-vllm. EXPERIMENTAL (substrate/registry/experiments/invariance/DESIGN_R4.md §2, Layer 6).
// The GLM-5 family (GlmMoeDsaForCausalLM: DeepSeek-V3.2's latent attention over the rows an indexer chooses, with a
// mixture of block-FP8 experts) on the layered forward (forward.go), by code analysis of vLLM 3b3ffc97. The model is
// vllm/models/deepseek_v32: model.py stands for nvidia/model.py, attention.py for attention.py there.

package lowering

import (
	"fmt"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan/shapeflag"
	"github.com/inference-sim/inference-sim/substrate/contracts/spec/model"

	kmoe "github.com/inference-sim/inference-sim/engines/vllm/kernels/moe"
)

// The rows the family adds: vLLM's all-gather and reduce-scatter over multicast symmetric memory, which NCCL's serve above
// their ceilings (custom_all_reduce.py:579-727, engines/vllm/kernels/allreduce lamportRule), and the RMS norm of a model that
// is not compiled (vllm/platforms/cuda.py get_default_ir_op_priority: "vllm_c" first).
var (
	rowLamportGather  = forwardRow{plan.PrimAllGather, "vllm-csrc", "_C.mnnvl_lamport"}
	rowLamportScatter = forwardRow{plan.PrimReduceScatter, "vllm-csrc", "_C.mnnvl_lamport"}
	rowRMSNorm        = forwardRow{plan.PrimElementwise, "vllm-csrc", "_C.rms_norm"}
	glmRows           = []forwardRow{rowCublas, rowCustomAR, rowTritonEW, rowAten, rowLamportQK, rowDeepGEMM, fp8LinearRows[1],
		rowFA3, rowAttnAux, rowMoERouting, rowActAndMul}
)

const (
	glmFamily = "the GLM-5 family's"
	// residualSPTokens is VLLM_RESIDUAL_SP_MIN_TOKENS (1024, vllm/envs.py): from this many tokens on, padding included, the
	// target's ranks hold the tokens of its residual stream in equal shares (model.py:228-275).
	residualSPTokens = 1024
	// glmRanks is the tensor-parallel width whose exchanges are read (lamportRule); no smaller one holds the model on Hopper.
	glmRanks = 8
	// glmIndexScale is the scale stored beside an index key's fp8 elements.
	glmIndexScale = fp32Bytes
	// glmStreamOps is what an element of the family's fused Triton launches takes: a norm, a rotation or an fp8 conversion.
	glmStreamOps = 8
)

// glmBlock is a decoder layer of the family: the target's (draft false) or the drafter's (forward_glmdsa_mtp.go).
type glmBlock struct {
	f     *forwardBuilder
	i     int
	draft bool
	// firstPass marks what the drafter does in its first pass alone, where its later ones read the rows that one chose.
	firstPass plan.StepWhen
}

// glmChecked refuses what of the family's settings and graph the layered forward does not state.
func glmChecked(f *forwardBuilder, p *plan.PoolPlan, g *model.Graph) error {
	refuse := func(format string, a ...any) error {
		return fmt.Errorf("layer 6 (engine lowering): "+glmFamily+" layered forward "+format, a...)
	}
	switch s := &f.eng; {
	case f.arch != "sm_90a":
		return refuse("is lowered on compute capability 9.0, not on %s: there other kernels run the attention (FlashInfer's or FlashAttention 4), "+
			"the queries' preparation (CuTe DSL), the index's top-k, the experts (TRT-LLM) and the bf16 projections", f.arch)
	case s.VLLMBuild != "":
		return refuse("is lowered for vLLM 3b3ffc97, not for the build %s", s.VLLMBuild)
	case f.tp != glmRanks:
		return refuse("is lowered over %d tensor-parallel ranks, not %d", glmRanks, f.tp)
	case f.ep > 1:
		return refuse("is lowered without expert parallelism, under which FlashInfer's CUTLASS experts and the sequence-parallel MoE run")
	case p.Graphs.Other != plan.LaunchPiecewise && p.Graphs.Other != plan.LaunchEager:
		return refuse("is lowered where a step with a prompt replays a graph in pieces or none, not one graph (cudagraph_mode %q)", s.CUDAGraphMode)
	case s.SparseIndexerTopKBackend != "" && s.SparseIndexerTopKBackend != "auto":
		return refuse("is lowered on the index's own choice of top-k kernels, not sparse_indexer_topk_backend %q", s.SparseIndexerTopKBackend)
	case s.IndexerKVDType != "" && s.IndexerKVDType != "auto" && s.IndexerKVDType != "fp8":
		return refuse("is lowered over an fp8 index cache, not indexer_kv_dtype %q", s.IndexerKVDType)
	case s.DBO != nil && s.DBO.Enabled:
		return refuse("is lowered without two-batch overlap")
	}
	for _, id := range append(g.Stack.Expand(), draftStack(g)...) {
		kind := kindOf(g, id)
		if kind == nil {
			return refuse("needs layer kind %q, which is not in the graph", id)
		}
		if n := roleNode(kind, "qkv_a_proj"); n == nil || nodeDType(g, n) != model.DTypeFP8 || g.Global.QuantMethod != "fp8" {
			return refuse("is lowered for the block-FP8 checkpoints (GLM-5-FP8, GLM-5.1-FP8, GLM-5.2-FP8, GLM-5.3), not for weights of another format (quant_method %q)", g.Global.QuantMethod)
		}
	}
	return nil
}

func draftStack(g *model.Graph) []string {
	if g.Speculator == nil {
		return nil
	}
	return g.Speculator.Stack.Expand()
}

// nodeDType is a node's weight type: its own, else the model's.
func nodeDType(g *model.Graph, n *model.Node) model.DType {
	if n.WeightDType != "" {
		return n.WeightDType
	}
	return g.Global.WeightDType
}

// glmLayer checks the deployment and returns the target's layer.
func glmLayer(p *plan.PoolPlan, g *model.Graph) layerFunc {
	return func(f *forwardBuilder, i int, kind *model.LayerKind) error {
		b := &glmBlock{f: f, i: i}
		if i == 0 {
			if err := glmChecked(f, p, g); err != nil {
				return err
			}
			f.finalNorm = b.finalNorm
			row, _, err := f.glmAttention()
			if err != nil {
				return err
			}
			att := attentionNode(kind)
			if att == nil {
				return fmt.Errorf("layer 6 (engine lowering): "+glmFamily+" layer kind %q has no attention", kind.ID)
			}
			b.schedule(row, att.IndexTopK, f.tp)
		}
		return b.layer(kind)
	}
}

func (b *glmBlock) entry(role string, r forwardRow, s plan.PrimitiveShape, coll bool) *plan.LoweredLayer {
	b.f.entry(b.i, role, r, s, coll, false)
	return b.f.last()
}

func (b *glmBlock) stream(r forwardRow, elems, read, write, ops int) *plan.LoweredLayer {
	return b.entry(plan.RoleTokenStream, r, plan.PrimitiveShape{N: elems, K: read, M: write, Heads: ops}, false)
}

// split states what add adds twice for the target: whole in the steps below residualSPTokens, and on this rank's share of the
// tokens from there on. A drafter's layer never splits its tokens (use_sequence_parallel is the MoE's, model.py:80).
func (b *glmBlock) split(add func() *plan.LoweredLayer) {
	if l := add(); l != nil && !b.draft {
		l.When.MaxTokens = residualSPTokens - 1
	}
	if b.draft {
		return
	}
	if l := add(); l != nil {
		l.When.MinTokens, l.Ranks = residualSPTokens, b.f.tp
	}
}

// exchange is an entry of the steps that split the tokens: sp_all_gather or sp_reduce_scatter of width bf16 elements a token.
func (b *glmBlock) exchange(role string, width int) {
	if b.draft {
		return
	}
	r := rowLamportGather
	if role == plan.RoleReduceScatter {
		r = rowLamportScatter
	}
	if l := b.entry(role, r, plan.PrimitiveShape{N: width}, true); l != nil {
		l.When.MinTokens = residualSPTokens
	}
}

// addNorm is the RMS norm over the sum with the residual, on this rank's share.
func (b *glmBlock) addNorm() {
	if b.draft {
		return
	}
	h := b.f.H
	if l := b.stream(rowRMSNorm, h, 2*h*bf16Bytes, 2*h*bf16Bytes, rmsNormOps); l != nil {
		l.When.MinTokens, l.Ranks = residualSPTokens, b.f.tp
	}
}

// boundary is the residual sum and norm between two halves of the model. Whole tokens go through FlashInfer's fused
// all-reduce, or the all-reduce and the norm where the message is over its ceiling (models/common/ops/
// fused_allreduce_rms_norm.py); split ones through a reduce-scatter and the norm.
func (b *glmBlock) boundary() {
	if l := b.entry(plan.RoleAllReduceNorm, rowARNorm, plan.PrimitiveShape{N: b.f.H}, true); l != nil && !b.draft {
		l.When.MaxTokens = residualSPTokens - 1
	}
	b.exchange(plan.RoleReduceScatter, b.f.H)
	b.addNorm()
}

// finalNorm is the model's last boundary, whose rows are gathered for the head (model.py:343-370).
func (b *glmBlock) finalNorm(last int) {
	end := &glmBlock{f: b.f, i: last, draft: b.draft}
	end.boundary()
	end.exchange(plan.RoleAllGather, b.f.H)
}

// glmAttention is the attention's row and the cache's type: a quantized cache takes FLASHMLA_SPARSE, as
// fp8_ds_mla, and a bf16 one, which an unstated type is on Hopper (vllm/model_executor/models/config.py:190-208 changes it on
// compute capability 10 alone), FLASH_ATTN_MLA_SPARSE (vllm/platforms/cuda.py:137-153).
func (f *forwardBuilder) glmAttention() (forwardRow, plan.Dtype, error) {
	row, backend, dtype := rowFA3, backendFlashAttnMLASparse, plan.DtypeBF16
	switch d := f.eng.CacheDType; d {
	case "", "auto", "bfloat16":
	case "fp8", "fp8_e4m3", "fp8_ds_mla":
		row, backend, dtype = rowFlashMLA, backendFlashMLASparse, plan.DtypeFP8
	default:
		return row, dtype, fmt.Errorf("layer 6 (engine lowering): "+glmFamily+" attention is lowered over a bf16 or fp8 cache; kv_cache_dtype %q is not", d)
	}
	for _, stated := range []string{f.eng.AttentionBackend, f.eng.AttentionConfigBackend} {
		b, err := parseAttentionBackend(stated)
		if err != nil {
			return row, dtype, err
		}
		if b != "" && b != backend {
			return row, dtype, fmt.Errorf("layer 6 (engine lowering): "+glmFamily+" attention over a %s cache is lowered on %s; attention_backend %q is not", dtype, backend, b)
		}
	}
	return row, dtype, nil
}

// schedule is what the attention's and the index's metadata builders launch before a pass (vllm/v1/attention/backends/mla/
// indexer.py build, sparse_mla_attention.py:536-660), and FlashMLA's plan, which its first call makes.
func (b *glmBlock) schedule(attention forwardRow, topk, ranks int) {
	s := plan.PrimitiveShape{M: topk, N: ranks}
	if attention == rowFlashMLA {
		s.K = 1
		b.f.addBase(rowFlashMLA)
	}
	b.entry(plan.RoleTokenSchedule, rowTritonEW, s, false)
}

// layer is DeepseekV32DecoderLayer.forward (model.py:121-170). Its host work is glmEagerHost.
func (b *glmBlock) layer(kind *model.LayerKind) error {
	f := b.f
	for _, r := range glmRows {
		f.addBase(r)
	}
	n := func(role string) *model.Node { return roleNode(kind, role) }
	att, qkvA, qB, oP := attentionNode(kind), n("qkv_a_proj"), n("q_b_proj"), n("o_proj")
	if att == nil || qkvA == nil || qB == nil || oP == nil || att.AttentionKind != model.AttentionSparseMLA || att.NumKVHeads != 1 || att.IndexTopK <= 0 {
		return fmt.Errorf("layer 6 (engine lowering): "+glmFamily+" layer kind %q lacks its sparse latent attention or its projections", kind.ID)
	}
	tp, H := f.tp, f.H
	hl, lat, rope := att.NumQHeads/tp, att.KVLoRARank, att.QKRopeHeadDim
	ql, qk, vd := qB.K, qB.N/max(att.NumQHeads, 1), oP.K/max(att.NumQHeads, 1)
	nope := qk - rope
	if lat <= 0 || rope <= 0 || nope <= 0 || vd <= 0 || att.NumQHeads%tp != 0 || qkvA.N != ql+lat+rope {
		return fmt.Errorf("layer 6 (engine lowering): "+glmFamily+" layer kind %q: latent %d, rope %d, nope %d, v %d, input projection %d over %d ranks", kind.ID, lat, rope, nope, vd, qkvA.N, tp)
	}
	idx, wq, wk := n("block_index_scores"), n("index_wq_b"), n("index_wk_weights_proj")
	if (idx == nil) != (wq == nil) || (idx == nil) != (wk == nil) {
		return fmt.Errorf("layer 6 (engine lowering): "+glmFamily+" layer kind %q has part of an indexer", kind.ID)
	}
	attRow, cache, err := f.glmAttention()
	if err != nil {
		return err
	}
	fp8 := func(out, in int) *plan.LoweredLayer {
		var r forwardRow
		if err == nil {
			r, err = f.fp8BlockLinearRow(out, in)
		}
		if err != nil {
			return nil
		}
		return b.entry(plan.RoleLinear, r, plan.PrimitiveShape{N: out, K: in, Format: fp8BlockFormat}, false)
	}

	// The input norm: the first layer has no partial output to reduce; a drafter's is its input projection's.
	if b.i == 0 || b.draft {
		b.split(func() *plan.LoweredLayer { return b.stream(rowRMSNorm, H, H*bf16Bytes, H*bf16Bytes, rmsNormOps) })
	} else {
		b.boundary()
	}

	// attention.py:331-533. The projections to the latents run on the rank's tokens, and their outputs are gathered.
	b.split(func() *plan.LoweredLayer { return fp8(qkvA.N, H) })
	gathered := qkvA.N
	first := func(l *plan.LoweredLayer) {
		if l != nil {
			l.When.FirstPass = b.firstPass.FirstPass
		}
	}
	if idx != nil {
		b.split(func() *plan.LoweredLayer {
			l := b.entry(plan.RoleLinear, rowCublas, plan.PrimitiveShape{N: wk.N, K: H, Format: bf16Format}, false)
			first(l)
			return l
		})
		gathered += wk.N
		if !b.draft { // the two joined, of the rank's tokens
			if l := b.stream(rowAten, gathered, gathered*bf16Bytes, gathered*bf16Bytes, 1); l != nil {
				l.When.MinTokens, l.Ranks = residualSPTokens, tp
			}
		}
	}
	b.exchange(plan.RoleAllGather, gathered)
	b.cacheRows(idx, ql, lat, rope, att.IndexTopK, cache)
	fp8(hl*qk, ql)
	if idx != nil {
		first(fp8(wq.N, ql))
	}
	b.queries(idx, hl*rope)
	ranks := tp
	if b.draft {
		ranks = 0 // its later passes read each token's rows where the first left them (attention.py shardq_eligible)
	}
	if idx != nil {
		b.index(idx, att.IndexTopK, ranks)
	}
	experts := ranks
	if idx == nil {
		experts |= shapeflag.TokenRemapped
	}
	f.addBase(attRow)
	b.entry(plan.RoleTokenAttention, attRow, plan.PrimitiveShape{Heads: hl, KVHeads: 1, HeadDim: lat, N: nope, K: rope, M: vd, Window: att.IndexTopK,
		Dtype: cache, Format: fp8BlockFormat, Experts: experts}, false)
	fp8(H, oP.K/tp)
	b.boundary()
	b.exchange(plan.RoleAllGather, H)
	moe := n("experts") != nil
	if moe {
		err = b.experts(kind, fp8, err)
	} else {
		err = b.mlp(n("mlp_gate_up"), fp8, err)
	}
	if err != nil {
		return err
	}
	f.entry(b.i, plan.RoleEagerHost, rowTritonEW, plan.PrimitiveShape{}, false, true)
	if l := f.last(); l != nil {
		l.EagerHost = new(b.host(idx != nil, moe, attRow == rowFlashMLA))
	}
	return nil
}

// cacheRows is fused_norm_rope (common/kernels.py, one Triton launch of a block for every token and part): the norms of the
// query's and the cache's latents, the rotation of the cache's rotary part, the write of both to the cache and to the
// step's own buffers, and with an indexer the norm, rotation, fp8 conversion and cache write of its key and the clearing of
// the token's row of chosen indices.
func (b *glmBlock) cacheRows(idx *model.Node, ql, lat, rope, topk int, cache plan.Dtype) {
	kv := lat + rope
	record := kv * bf16Bytes
	if cache == plan.DtypeFP8 { // fp8_ds_mla: the latent in fp8, a scale for each 128 of it, the rotary part in bf16
		record = lat + lat/128*fp32Bytes + rope*bf16Bytes
	}
	add := func(index bool) *plan.LoweredLayer {
		elems, read, write := ql+kv, (ql+kv)*bf16Bytes, (ql+kv)*bf16Bytes+record
		if index {
			elems, read, write = elems+idx.HeadDim+topk, read+idx.HeadDim*bf16Bytes, write+idx.HeadDim+glmIndexScale+topk*4
		}
		return b.stream(rowTritonEW, elems, read, write, glmStreamOps)
	}
	b.byPass(idx, add)
}

// queries is fused_q (one Triton launch, a block for every token, part and head): the rotation of the local heads' rotary part
// and, with an indexer, that of its query heads with their fp8 conversion, their scales folded into the head weights.
func (b *glmBlock) queries(idx *model.Node, rotary int) {
	b.byPass(idx, func(index bool) *plan.LoweredLayer {
		elems, read, write := rotary, rotary*bf16Bytes, rotary*bf16Bytes
		if index {
			q := idx.NumQHeads * idx.HeadDim
			elems, read, write = elems+q, read+(q+idx.NumQHeads)*bf16Bytes, write+q+idx.NumQHeads*fp32Bytes
		}
		return b.stream(rowTritonEW, elems, read, write, glmStreamOps)
	})
}

// byPass is add's launch with its indexer's part, which a drafter's later passes run without where they read the first's choice.
func (b *glmBlock) byPass(idx *model.Node, add func(index bool) *plan.LoweredLayer) {
	l := add(idx != nil)
	if idx == nil || !b.firstPass.FirstPass || l == nil {
		return
	}
	l.When.FirstPass = true
	if l = add(false); l != nil {
		l.When.LaterPasses = true
	}
}

// index is sparse_attn_indexer after its projections (vllm/model_executor/layers/sparse_attn_indexer.py:614-1325). DeepGEMM's
// Hopper kernel takes a verify's rows as they come where it was built for as many, 1, 2 or 4 (indexer.py:968-990
// _supports_native_decode, _use_flattening), two of them a block (sm90_fp8_paged_mqa_logits.cuh kNextNPerCTA; four are a
// cluster of two blocks); it is handed any other number one row at a time.
func (b *glmBlock) index(idx *model.Node, topk, ranks int) {
	bits := 0
	if s := b.f.eng.Speculative; s != nil && (s.NumSpecTokens == 1 || s.NumSpecTokens == 3) {
		bits |= shapeflag.TokenPairedRows
	}
	if !b.draft {
		bits |= shapeflag.TokenSkipsWhole
	}
	if b.firstPass.FirstPass {
		bits |= shapeflag.TokenFirstPass
	}
	b.entry(plan.RoleTokenIndex, rowDeepGEMM, plan.PrimitiveShape{Heads: idx.NumQHeads, HeadDim: idx.HeadDim, M: topk, N: ranks, K: bits}, false)
}

// mlp is the dense layers' DeepseekV2MLP with its sum left to the next boundary.
func (b *glmBlock) mlp(gu *model.Node, fp8 func(out, in int) *plan.LoweredLayer, err error) error {
	if err != nil {
		return err
	}
	if gu == nil || gu.N%(2*b.f.tp) != 0 {
		return fmt.Errorf("layer 6 (engine lowering): layer %d of "+glmFamily+" stack has no dense MLP that shards over %d ranks", b.i, b.f.tp)
	}
	w := gu.N / 2 / b.f.tp
	fp8(2*w, b.f.H)
	b.act(w)
	fp8(b.f.H, w)
	return nil
}

func (b *glmBlock) act(w int) {
	b.entry(plan.RoleTokenStream, rowActAndMul, plan.PrimitiveShape{N: w, K: 2 * w * bf16Bytes, M: w * bf16Bytes, Heads: 6, KVHeads: 1}, false)
}

// experts is DeepseekV2MoE with its sum left to the next boundary (model_executor/models/deepseek_v2.py:297-420): the gate, whose
// fp32 scores a bf16 weight gives (gate_linear.py:302-400: vLLM's kernel for the shape up to 16 tokens, cuBLAS above), the
// Triton experts, first of a Hopper block-FP8 model without expert parallelism (fused_moe/oracle/fp8.py:128-142), and the
// shared expert, beside them up to sharedExpertSideStreamTokens tokens. The routed scale is the router's
// (RoutedScaleMode.ROUTER), so the two outputs meet in one sum.
func (b *glmBlock) experts(kind *model.LayerKind, fp8 func(out, in int) *plan.LoweredLayer, err error) error {
	if err != nil {
		return err
	}
	f, H := b.f, b.f.H
	ex, router, sg := roleNode(kind, "experts"), roleNode(kind, "router"), roleNode(kind, "shared_gate_up")
	if router == nil || sg == nil || ex.TopK <= 0 || ex.N%f.tp != 0 || sg.N%(2*f.tp) != 0 {
		return fmt.Errorf("layer 6 (engine lowering): "+glmFamily+" layer kind %q lacks its router or shared expert, or does not shard over %d ranks", kind.ID, f.tp)
	}
	if m := f.eng.MoEBackend; m != "" && m != "auto" && m != "triton" {
		return fmt.Errorf("layer 6 (engine lowering): "+glmFamily+" experts are lowered on the Triton backend; moe_backend %q is not", m)
	}
	quant, err := f.tritonActQuant(rowTritonMoE)
	if err != nil {
		return err
	}
	f.addBase(rowFP32Router)
	gate := b.entry(plan.RoleGateFP32, rowFP32Router, plan.PrimitiveShape{M: smallRouterTokens, N: router.N, K: H, Format: bf16Format}, false)
	if gate != nil {
		gate.When.MaxTokens, gate.Join = smallRouterTokens, true
	}
	if l := b.entry(plan.RoleRouter, rowCublas, plan.PrimitiveShape{N: router.N, K: H, Format: bf16Format}, false); l != nil {
		l.When.MinTokens, l.Join = smallRouterTokens+1, true
	}
	w := sg.N / 2 / f.tp
	fp8(2*w, H)
	f.lane(1, sharedExpertSideStreamTokens)
	b.act(w)
	f.lane(1, sharedExpertSideStreamTokens)
	fp8(H, w)
	f.lane(1, sharedExpertSideStreamTokens)
	routed := func(quant int, when plan.StepWhen) {
		if l := b.entry(plan.RoleExperts, rowTritonMoE, plan.PrimitiveShape{M: ex.TopK, N: ex.N / f.tp, K: H, Experts: ex.Experts, Spread: ex.SpreadMilli(), SpreadGrowth: ex.GrowthMilli(),
			Format: fp8BlockMoEFormat, Heads: shapeflag.ScoringSigmoidBias, KVHeads: f.ep, HeadDim: quant}, false); l != nil {
			l.When = when
		}
	}
	// Between two token counts the activation and its fp8 conversion are one launch, whatever quant says of the rest.
	if from, to := kmoe.SortedDownTokens(int64(ex.Experts), int64(ex.N/f.tp), int64(H), 128); from > 0 {
		routed(quant, plan.StepWhen{MaxTokens: int(from) - 1})
		routed(tritonActQuantFused, plan.StepWhen{MinTokens: int(from), MaxTokens: int(to)})
		routed(quant, plan.StepWhen{MinTokens: int(to) + 1})
	} else {
		routed(quant, plan.StepWhen{})
	}
	f.addShared(b.i, H, rowAten, 1)
	return nil
}

// host is a layer's Python in a step that is not one graph, from the counts of the calls it makes (forward_dsv4.go). The
// attention's break (_sparse_indexer_and_attn, @eager_break_during_capture) runs in every such step; the rest replays its
// pieces up to the capture ceiling.
func (b *glmBlock) host(indexed, moe, flash bool) []plan.HostTerm {
	op := plan.HostCount{Ops: 1, Views: 3}
	kernel := ehSum(ehTri, ehV(12), ehMod) // the choice turned into cache rows, and FlashAttention's call
	if flash {
		kernel = ehSum(kernel, op, plan.HostCount{Ops: 3}, ehV(14), ehMod) // the join, the padding and FlashMLA's wrapper
	}
	broken := ehSum(ehCop, ehMod, ehV(20), kernel, op)
	t := []plan.HostTerm{{Count: broken}}
	if indexed {
		t = append(t, plan.HostTerm{Count: ehSum(ehMod, ehV(12))},
			plan.HostTerm{Count: ehSum(ehV(27), ehCop, ehDG, ehCop, op), Prefill: true},
			plan.HostTerm{Count: ehSum(ehV(19), ehDG, ehCop), Decode: true})
	}
	if !b.draft { // the exchanges of a split prompt, each two meetings around a launch, and the second kernel's call
		push := ehSum(ehTri, op, op, ehV(6))
		t = append(t, plan.HostTerm{Count: ehSum(op, push, push), Prefill: true, MinTokens: residualSPTokens},
			plan.HostTerm{Count: ehSum(kernel, op), Prefill: true, Decode: true, MinTokens: residualSPTokens})
	}
	rest := ehSum(ehMod, ehMod, ehV(30), ehLin, ehTri, ehLin, op, ehTri, ehLin, ehMod)
	if indexed {
		rest = ehSum(rest, kimiTorchLinear, ehLin, ehV(4))
	}
	if moe {
		rest = ehSum(rest, ehMoE, kimiTorchLinear, ehMod, ehLin, ehCop, ehLin, op)
	} else {
		rest = ehSum(rest, ehLin, ehCop, ehLin)
	}
	from := max(b.f.eagerMin, 1)
	t = append(t, plan.HostTerm{Count: rest, MinTokens: from})
	if b.draft {
		return append(t, plan.HostTerm{Count: ehSum(ehAR, ehAR), MinTokens: from})
	}
	if from < residualSPTokens {
		t = append(t, plan.HostTerm{Count: ehSum(ehAR, ehAR), MinTokens: from, MaxTokens: residualSPTokens - 1})
	}
	return append(t, plan.HostTerm{Count: ehSum(op, ehAR, ehAR, ehAR, ehAR, ehNorm, ehNorm), MinTokens: max(from, residualSPTokens)})
}
