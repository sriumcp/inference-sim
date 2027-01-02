// Original to blis-vllm. EXPERIMENTAL (substrate/registry/experiments/invariance/DESIGN_R4.md §2, Layer 6).
// GLM-5.3-Flash's forward (Glm5NextForConditionalGeneration) on the layered core, by code analysis of vllm@3b3ffc97
// vllm/models/glm5next (G below is its common directory, NV its nvidia one). Its hyper-connections run DeepSeek-V4's kernels
// (forward_dsv4.go) and its sparse latent attention reads a pooled index; three layers in four are Kimi delta attention.
//
//   - Hyper-connections (G/model.py Glm5NextDecoderLayer.forward). One launch adds a block's reduced output to the four
//     streams, mixes them for the next block and norms it; the first block's only mixes, and after the last a launch adds and
//     another contracts the streams.
//   - Delta attention (G/kda.py). One product makes query, key, value, beta and the first factors of the two gates, and two
//     more the gates; the core (substrate op/forward/gdn/kda.go) breaks a captured graph. On compute capability 10 the core
//     holds the output norm, on 9 it is a launch after it.
//   - Latent attention (model_executor/layers/mla.py, G/attention.py, NV/sparse_indexer.py), without a rotary part: the
//     latents' product and their norms, the queries', the index's four small products with the launches that norm, transform
//     and quantize their outputs, then the scores with the choice of pools, the cache write, and the attention, over a bf16
//     cache on compute capability 9 and an fp8 one on 10 (model_executor/models/config.py:211-232). The scores and the
//     attention break a captured graph; the ranks split a long prompt's tokens (v1/attention/ops/shardq.py).
//   - Experts of 128 by 128 block FP8 with a clamped activation, which vLLM's Triton kernels run in launches of its own
//     (experts/triton_moe.py:470-500,640-690) and FlashInfer's take as an argument (trtllm_fp8_moe.py:120-150).
//   - The checkpoint's draft layer (G/mtp.py): plain residuals, a latent layer whose tokens the ranks never split. Its passes
//     after the first read the rows the first one chose (index_share_for_mtp_iteration in the checkpoint's config.json).
//
// Stated simplifications: FlashInfer's plan of the works on compute capability 9 is counted by its launches and not by the
// host's time; the index's keys take no launch to drop a graph's padded rows.

package lowering

import (
	"fmt"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan/shapeflag"
	"github.com/inference-sim/inference-sim/substrate/contracts/spec/model"
	"github.com/inference-sim/inference-sim/substrate/contracts/units"

	"github.com/inference-sim/inference-sim/engines/vllm/core/vllmsettings"
)

const (
	glm5NextName = "GLM-5.3-Flash's"
	// glm5NextSinkhorn is the mixing matrix's normalizations (hc_sinkhorn_iters, the checkpoint's config.json).
	glm5NextSinkhorn = 20
	kdaHeadDim       = 128
	// A launch's operations an element: the gated norm's, the Hadamard product with the fp8 conversion; and the exponentials
	// of the gate's sigmoid in RoleGDNStream's tenths.
	kdaNormOps, indexQueryOps, kdaNormTenths = 8, 12, 20
)

var (
	rowFlashKDA = forwardRow{plan.PrimRecurrentUpdate, "flashkda", "flash_kda_fwd"}
	// glm5NextRows are the rows of both architectures.
	glm5NextRows = []forwardRow{rowCustomAR, rowGather, rowCublas, rowTritonEW, rowAten, rowLamportQK, rowDeepGEMM, fp8LinearRows[1], rowTileLang,
		rowTritonRecur, rowFlashKDA, rowTRTAttn, rowAttnAux, rowMoERouting, rowActAndMul, rowRMSNorm, rowFP32Router, rowKVWrite}
)

// glm5Next is the builder of one forward.
type glm5Next struct {
	f         *forwardBuilder
	p         *plan.PoolPlan
	blackwell bool
	keeps     bool // prefix caching keeps the recurrent states
	eagerMin  int
	hc        int // the hyper-connections' streams
	topk      int // the rows a token attends
	stack     []string
	draft     bool // the drafter's layer
}

// newGLM5Next checks the deployment; its layer is the layerFunc.
func newGLM5Next(p *plan.PoolPlan, g *model.Graph, arch string, tp, ep int, eng *vllmsettings.Settings) (*glm5Next, error) {
	refuse := func(format string, a ...any) (*glm5Next, error) {
		return nil, fmt.Errorf("layer 6 (engine lowering): "+glm5NextName+" layered forward "+format, a...)
	}
	blackwell := computeCapability10(arch)
	cache, backend, bytes := plan.DtypeBF16, backendFlashInferSM90, float64(bf16Bytes)
	if blackwell {
		cache, backend, bytes = plan.DtypeFP8, backendFlashInferMLASparse, 1
	}
	switch {
	case arch != "sm_90a" && arch != "sm_100a": // elsewhere the scheduling of the attention, the walk's tiles and the caches differ
		return refuse("is lowered for compute capabilities 9.0 and 10.0, not %s", arch)
	case eng.VLLMBuild != "":
		return refuse("is lowered for vLLM 3b3ffc97, not for the build %s", eng.VLLMBuild)
	case blackwell && ep < 2:
		return refuse("is lowered under expert parallelism on compute capability 10; the experts of one rank's share of each run other kernels")
	case !blackwell && ep > 1:
		return refuse("is lowered without expert parallelism on compute capability 9; under it FlashInfer's CUTLASS experts run")
	case ep > 1 && ep != tp:
		return refuse("is lowered where the ranks of a tensor-parallel group split the experts, not over %d expert-parallel ranks and %d tensor-parallel ones", ep, tp)
	case p.Graphs.Other == plan.LaunchGraph:
		return refuse("captures no full graph of a step that is not a uniform decode")
	case !p.Drafts.Enabled():
		return refuse("is lowered under speculation by the checkpoint's draft layer; without it plain decodes run other kernels (FlashInfer's one-token walk) and share a prompt's")
	case eng.DecodeBackend != "" && eng.DecodeBackend != "auto":
		return refuse("is lowered on the default decode kernels, not additional_config.decode_backend %q", eng.DecodeBackend)
	case eng.MoEBackend != "" && eng.MoEBackend != "auto":
		return refuse("is lowered on the experts vLLM selects, not moe_backend %q", eng.MoEBackend)
	case eng.SparseIndexerTopKBackend != "" && eng.SparseIndexerTopKBackend != "auto":
		return refuse("is lowered on the index's own choice of top-k kernels, not sparse_indexer_topk_backend %q", eng.SparseIndexerTopKBackend)
	case eng.IndexerKVDType != "" && eng.IndexerKVDType != "auto" && eng.IndexerKVDType != "fp8":
		return refuse("is lowered over an fp8 index cache, not indexer_kv_dtype %q", eng.IndexerKVDType)
	case eng.DBO != nil && eng.DBO.Enabled:
		return refuse("is lowered without two-batch overlap")
	case p.Cache.ElementBytes != bytes:
		return refuse("is lowered over the %s cache vLLM selects at %s, not one of %g bytes an element", cache, arch, p.Cache.ElementBytes)
	case p.Cache.StateElementBytes != fp32Bytes:
		return refuse("is lowered over fp32 recurrent states, not mamba_cache_dtype %q", eng.MambaCacheDType)
	case g.Global.QuantMethod != "fp8" || g.Global.WeightScale == nil || g.Global.WeightScale.Elements != 128*128:
		return refuse("is lowered for experts of 128x128 block FP8, not %q", g.Global.QuantMethod)
	}
	for _, stated := range []string{eng.AttentionBackend, eng.AttentionConfigBackend} {
		b, err := parseAttentionBackend(stated)
		if err != nil {
			return nil, err
		}
		if b != "" && b != backend {
			return refuse("is lowered on %s at %s; attention_backend %q is not", backend, arch, b)
		}
	}
	x := &glm5Next{p: p, blackwell: blackwell, keeps: eng.EnablePrefixCaching == nil || *eng.EnablePrefixCaching, stack: g.Stack.Expand()}
	for i := range g.LayerKinds {
		if att := attentionNode(&g.LayerKinds[i]); att != nil {
			x.topk = att.IndexTopK
		}
	}
	if p.Graphs.Other == plan.LaunchPiecewise && p.Graphs.Ceiling > 0 {
		x.eagerMin = int(p.Graphs.Ceiling) + 1
	}
	return x, nil
}

// pieces is the captured pieces of a graph that breaks once a delta layer and twice a latent one.
func (x *glm5Next) pieces(g *model.Graph) int {
	n := 1
	for _, id := range x.stack {
		if k := kindOf(g, id); k != nil && attentionNode(k) != nil {
			n++
		}
		n++
	}
	return n
}

func (x *glm5Next) entry(i int, role string, r forwardRow, s plan.PrimitiveShape, coll bool) *plan.LoweredLayer {
	x.f.entry(i, role, r, s, coll, false)
	return x.f.last()
}

func (x *glm5Next) stream(i int, r forwardRow, elems, read, write, ops int) *plan.LoweredLayer {
	return x.entry(i, plan.RoleTokenStream, r, plan.PrimitiveShape{N: elems, K: read, M: write, Heads: ops}, false)
}

func (x *glm5Next) dense(i, n, k int) *plan.LoweredLayer {
	return x.entry(i, plan.RoleLinear, rowCublas, plan.PrimitiveShape{N: n, K: k, Format: bf16Format}, false)
}

// reduce is the all-reduce of a block's output.
func (x *glm5Next) reduce(i int) {
	x.entry(i, plan.RoleAllReduce, rowCustomAR, plan.PrimitiveShape{N: x.f.H}, true)
}

// boundary is what stands before a block: the reduction of the one before and the hyper-connections' launch, or the drafter's
// sum and norm.
func (x *glm5Next) boundary(i int, first bool) {
	H := x.f.H
	if !first {
		x.reduce(i)
	}
	switch {
	case x.draft && first:
		x.stream(i, rowRMSNorm, H, H*bf16Bytes, H*bf16Bytes, rmsNormOps)
	case x.draft:
		x.stream(i, rowTritonEW, H, 2*H*bf16Bytes, 2*H*bf16Bytes, rmsNormOps)
	default:
		s := plan.PrimitiveShape{N: H, K: x.hc, M: glm5NextSinkhorn, Window: shapeflag.NormFused}
		if first {
			s.Heads = shapeflag.FirstBlock
		}
		x.entry(i, plan.RoleHyperConn, rowTileLang, s, false)
	}
}

func (x *glm5Next) layer(f *forwardBuilder, i int, kind *model.LayerKind) error {
	x.f = f
	H := f.H
	if i == 0 {
		mix := roleNode(kind, "hc_attn_fn")
		if mix == nil || mix.K%H != 0 || mix.N != (2+mix.K/H)*(mix.K/H) {
			return fmt.Errorf("layer 6 (engine lowering): "+glm5NextName+" layer kind %q lacks its hyper-connections", kind.ID)
		}
		x.hc = mix.K / H
		x.bases()
		f.eagerAttention = &plan.HostCount{} // counted with the layer (host)
		x.schedule(f.tp)
		x.stream(0, rowAten, x.hc*H, H*bf16Bytes, x.hc*H*bf16Bytes, 1) // hc_expand: the embedding, a copy a stream
	}
	if err := x.decoder(i, kind); err != nil {
		return err
	}
	if i == len(x.stack)-1 {
		f.finalNorm = func(last int) {
			x.reduce(last)
			x.entry(last, plan.RoleHyperHead, rowTileLang, plan.PrimitiveShape{N: H, K: x.hc}, false)
			x.stream(last, rowRMSNorm, H, H*bf16Bytes, H*bf16Bytes, rmsNormOps)
		}
		if x.keeps {
			f.head = func(last, _ int) { mambaAlign(f, last) }
		}
	}
	return nil
}

// bases lists the rows the forward's launches name.
func (x *glm5Next) bases() {
	f := x.f
	for _, r := range glm5NextRows {
		f.addBase(r)
	}
	if x.blackwell {
		f.addBase(rowFIGDN)
		f.addBase(rowFA4Cute)
		return
	}
	f.addBase(rowFA3)
}

// schedule is what the index's and the attention's metadata builders launch before a pass whose prompts ranks ranks split.
func (x *glm5Next) schedule(ranks int) {
	s := plan.PrimitiveShape{M: x.topk, N: ranks}
	if !x.blackwell {
		s.K = shapeflag.SchedulesFlashInfer
	}
	x.entry(0, plan.RoleTokenSchedule, rowTritonEW, s, false)
}

// decoder is a decoder layer, the target's or the drafter's, without the reduction after it.
func (x *glm5Next) decoder(i int, kind *model.LayerKind) error {
	x.boundary(i, i == 0)
	rec, att := nodeOf(kind, model.Op("RecurrentUpdate"), ""), attentionNode(kind)
	if (rec == nil) == (att == nil) {
		return fmt.Errorf("layer 6 (engine lowering): "+glm5NextName+" layer kind %q has neither or both of a delta attention and a latent one", kind.ID)
	}
	var err error
	if rec != nil {
		err = x.delta(i, kind, rec)
	} else {
		err = x.latent(i, kind, att)
	}
	if err != nil {
		return err
	}
	x.boundary(i, false)
	moe := roleNode(kind, "experts") != nil
	if moe {
		err = x.experts(i, kind)
	} else {
		err = x.mlp(i, roleNode(kind, "mlp_gate_up"))
	}
	if err != nil {
		return err
	}
	x.f.entry(i, plan.RoleEagerHost, rowTritonEW, plan.PrimitiveShape{}, false, true)
	if l := x.f.last(); l != nil {
		l.EagerHost = new(x.host(rec != nil, moe))
	}
	return nil
}

// delta is KimiDeltaAttention.forward (G/kda.py:823-956).
func (x *glm5Next) delta(i int, kind *model.LayerKind, rec *model.Node) error {
	f := x.f
	node := func(role string) *model.Node { return roleNode(kind, role) }
	q, k, v, b, o := node("kda_q_proj"), node("kda_k_proj"), node("kda_v_proj"), node("kda_b_proj"), node("kda_o_proj")
	fa, fb, ga, gb := node("kda_f_a_proj"), node("kda_f_b_proj"), node("kda_g_a_proj"), node("kda_g_b_proj")
	for _, n := range [...]*model.Node{q, k, v, b, o, fa, fb, ga, gb} {
		if n == nil || n.WeightDType != model.DTypeBF16 {
			return fmt.Errorf("layer 6 (engine lowering): "+glm5NextName+" layer kind %q lacks a bf16 projection of its delta attention", kind.ID)
		}
	}
	heads, d := rec.NumHeads/f.tp, rec.StateSize
	if rec.RecurrentKind != model.RecurrentKDA || rec.NumHeads%f.tp != 0 || d != kdaHeadDim || q.N != rec.NumHeads*d || k.N != q.N || v.N != q.N || b.N != rec.NumHeads || o.K != q.N {
		return fmt.Errorf("layer 6 (engine lowering): "+glm5NextName+" layer kind %q is not Kimi delta attention of %d-wide heads over %d ranks", kind.ID, kdaHeadDim, f.tp)
	}
	x.dense(i, (q.N+k.N+v.N+b.N)/f.tp+fa.N+ga.N, f.H) // the gates' first factors are whole on every rank
	x.dense(i, fb.N/f.tp, fb.K)
	x.dense(i, gb.N/f.tp, gb.K)
	core := plan.PrimitiveShape{Heads: heads, HeadDim: d, K: rec.ConvKernel, Dtype: plan.DtypeFP32}
	if x.blackwell { // kda_decode_backend and kda_prefill_conv at auto (G/kda.py:560-660)
		core.M = shapeflag.KDAPacked | shapeflag.KDAPlanar
	}
	if x.keeps {
		core.Window = 1
	}
	x.entry(i, plan.RoleKDACore, rowTritonRecur, core, false)
	if n := heads * d; !x.blackwell {
		x.entry(i, plan.RoleGDNStream, rowTritonRecur, plan.PrimitiveShape{N: n, K: 2 * n * bf16Bytes, M: n * bf16Bytes, Heads: kdaNormOps, KVHeads: kdaNormTenths}, false)
	}
	x.dense(i, f.H, o.K/f.tp)
	return nil
}

// latent is MultiHeadLatentAttentionWrapper.forward with GLM-5.3-Flash's indexer.
func (x *glm5Next) latent(i int, kind *model.LayerKind, att *model.Node) error {
	f, H := x.f, x.f.H
	node := func(role string) *model.Node { return roleNode(kind, role) }
	qkvA, qB, o, idx := node("qkv_a_proj"), node("q_b_proj"), node("o_proj"), node("block_index_scores")
	wq, wk, gate, pool := node("index_wq_b"), node("index_wk_weights_proj"), node("index_head_gate_proj"), node("index_kpool_compress_gate")
	for _, n := range [...]*model.Node{qkvA, qB, o, idx, wq, wk, gate, pool} {
		if n == nil {
			return fmt.Errorf("layer 6 (engine lowering): "+glm5NextName+" layer kind %q lacks a projection of its latent attention or its index", kind.ID)
		}
	}
	heads, lat, ql, keys := att.NumQHeads, att.KVLoRARank, qB.K, idx.NumQHeads*idx.HeadDim
	qk, vd := qB.N/max(heads, 1), o.K/max(heads, 1)
	if att.AttentionKind != model.AttentionSparseMLA || heads%f.tp != 0 || att.QKRopeHeadDim != 0 || lat != 512 || att.IndexTopK != x.topk || idx.CompressRatio < 2 ||
		x.topk%idx.CompressRatio != 0 || qkvA.N != ql+lat || wq.N != keys || wk.N != idx.HeadDim+idx.NumQHeads || gate.N != idx.NumQHeads || pool.N != idx.HeadDim {
		return fmt.Errorf("layer 6 (engine lowering): "+glm5NextName+" layer kind %q is not latent attention without a rotary part over a pooled index on %d ranks", kind.ID, f.tp)
	}
	hl := heads / f.tp
	x.dense(i, qkvA.N, H)
	x.stream(i, rowTritonEW, qkvA.N, qkvA.N*bf16Bytes, qkvA.N*bf16Bytes, rmsNormOps) // fused_q_kv_rmsnorm
	x.dense(i, hl*qk, ql)
	// The index's part, which the drafter's passes after the first run without.
	first := func(l *plan.LoweredLayer) {
		if l != nil {
			l.When.FirstPass = x.draft
		}
	}
	linear, err := f.fp32LinearGate()
	if err != nil {
		return err
	}
	first(x.dense(i, wq.N, ql))
	first(x.dense(i, wk.N, H))
	first(x.stream(i, rowAten, H, H*bf16Bytes, H*fp32Bytes, 1)) // the hidden states in fp32 for the head gate's product
	first(x.entry(i, plan.RoleGateFP32, rowFP32Router, plan.PrimitiveShape{N: gate.N, K: H, Heads: linear, Format: fp32Format}, false))
	first(x.stream(i, rowAten, idx.HeadDim, idx.HeadDim*bf16Bytes, idx.HeadDim*bf16Bytes, rmsNormOps))
	first(x.stream(i, rowTritonEW, keys, keys*bf16Bytes, keys+idx.NumQHeads*fp32Bytes, indexQueryOps)) // fwht128_quant_fp8
	first(x.stream(i, rowAten, idx.NumQHeads, idx.NumQHeads*(bf16Bytes+2*fp32Bytes), idx.NumQHeads*fp32Bytes, 2))
	first(x.dense(i, pool.N, H))
	ranks, bits := f.tp, 0
	if x.draft {
		ranks, bits = 0, shapeflag.TokenFirstPass
	}
	if x.blackwell { // DeepGEMM's kernel for rows of one length each takes a request's rows two a block together (sm100_mqa_logits.cuh)
		bits |= shapeflag.TokenPairedRows | shapeflag.TokenSplitKeys | shapeflag.TokenWide
	}
	x.entry(i, plan.RoleTokenIndex, rowDeepGEMM, plan.PrimitiveShape{Heads: idx.NumQHeads, HeadDim: idx.HeadDim, M: x.topk, N: ranks, K: bits, KVHeads: idx.CompressRatio}, false)
	cache, format, planned := plan.DtypeBF16, bf16Format, shapeflag.TokenPlanned
	if x.blackwell {
		cache, format, planned = plan.DtypeFP8, units.QuantFormat{PayloadBits: 8}, 0
	}
	x.entry(i, plan.RoleMLAKVWrite, rowKVWrite, plan.PrimitiveShape{KVHeads: 1, HeadDim: lat, Format: format}, false)
	x.entry(i, plan.RoleTokenAttention, rowTRTAttn, plan.PrimitiveShape{Heads: hl, KVHeads: 1, HeadDim: lat, N: qk, M: vd, Window: x.topk,
		Dtype: cache, Format: bf16Format, Experts: ranks | planned}, false)
	x.dense(i, H, o.K/f.tp)
	return nil
}

// fp8 is a block-FP8 product.
func (x *glm5Next) fp8(i, out, in int) error {
	r, err := x.f.fp8BlockLinearRow(out, in)
	if err != nil {
		return err
	}
	x.f.addBase(r)
	x.entry(i, plan.RoleLinear, r, plan.PrimitiveShape{N: out, K: in, Format: fp8BlockFormat}, false)
	return nil
}

// gated is a gated MLP of w intermediate elements on this rank, on lane 1 of a step of at most side tokens.
func (x *glm5Next) gated(i, w, side int) error {
	lane := func() {
		if side > 0 {
			x.f.lane(1, side)
		}
	}
	if err := x.fp8(i, 2*w, x.f.H); err != nil {
		return err
	}
	lane()
	x.entry(i, plan.RoleTokenStream, rowActAndMul, plan.PrimitiveShape{N: w, K: 2 * w * bf16Bytes, M: w * bf16Bytes, Heads: 8, KVHeads: 1}, false) // clamped
	lane()
	if err := x.fp8(i, x.f.H, w); err != nil {
		return err
	}
	lane()
	return nil
}

func (x *glm5Next) mlp(i int, gu *model.Node) error {
	if gu == nil || gu.N%(2*x.f.tp) != 0 {
		return fmt.Errorf("layer 6 (engine lowering): layer %d of "+glm5NextName+" stack has no dense MLP that shards over %d ranks", i, x.f.tp)
	}
	return x.gated(i, gu.N/2/x.f.tp, 0)
}

// experts is Glm5NextMoE.forward (G/model.py:560-760): the gate, whose fp32 scores a bf16 weight gives (gate_linear.py:302-400: a
// kernel of its own up to 16 tokens, cuBLAS above), the routed experts, and the shared one beside them.
func (x *glm5Next) experts(i int, kind *model.LayerKind) error {
	f, H := x.f, x.f.H
	ex, router, sg := roleNode(kind, "experts"), roleNode(kind, "router"), roleNode(kind, "shared_gate_up")
	if router == nil || sg == nil || ex.TopK <= 0 || ex.N%f.tp != 0 || sg.N%(2*f.tp) != 0 {
		return fmt.Errorf("layer 6 (engine lowering): "+glm5NextName+" layer kind %q lacks its router or shared expert, or does not shard over %d ranks", kind.ID, f.tp)
	}
	if l := x.entry(i, plan.RoleGateFP32, rowFP32Router, plan.PrimitiveShape{M: smallRouterTokens, N: router.N, K: H, Format: bf16Format}, false); l != nil {
		l.When.MaxTokens, l.Join = smallRouterTokens, true
	}
	if l := x.dense(i, router.N, H); l != nil {
		l.Role = plan.RoleRouter
		l.When.MinTokens, l.Join = smallRouterTokens+1, true
	}
	row, n, scoring := rowTritonMoE, ex.N/f.tp, shapeflag.ScoringSigmoidBias
	if x.blackwell { // TrtLlmFp8ExpertsMonolithic routes too, and each rank runs its share of the experts over every token
		row, n, scoring = rowTRTLLMMoE, ex.N, shapeflag.OwnTokens
	}
	x.entry(i, plan.RoleExperts, row, plan.PrimitiveShape{M: ex.TopK, N: n, K: H, Experts: ex.Experts, Spread: ex.SpreadMilli(), SpreadGrowth: ex.GrowthMilli(),
		Format: fp8BlockMoEFormat, Heads: scoring, KVHeads: f.ep}, false)
	if err := x.gated(i, sg.N/2/f.tp, sharedExpertSideStreamTokens); err != nil {
		return err
	}
	f.addShared(i, H, rowAten, 1)
	return nil
}

// host is a layer's Python in a step that is not one graph, from the counts of the calls it makes (forward_dsv4.go): the
// breaks of its attention in every such step, the rest where no piece is replayed.
func (x *glm5Next) host(delta, moe bool) []plan.HostTerm {
	op := plan.HostCount{Ops: 1, Views: 3}
	var t []plan.HostTerm
	rest := ehSum(ehMod, ehTL, ehTL, ehAR, ehAR)
	if x.draft {
		rest = ehSum(ehMod, ehNorm, ehTri, ehAR, ehAR)
	}
	if delta {
		norm := plan.HostCount{}
		if x.blackwell {
			norm = ehSum(ehTri, op)
		} else {
			rest = ehSum(rest, ehTri)
		}
		t = []plan.HostTerm{{Count: ehSum(ehMod, ehV(30), norm)},
			{Count: ehSum(ehTri, ehTri, ehV(12), op, op, op, op, op, op, op, op), Decode: true}, // beside a prompt: the parted rows
			{Count: ehSum(ehV(20), ehTri, op, op, ehCop, ehTri), Prefill: true}}
		rest = ehSum(rest, ehMod, kimiTorchLinear, kimiTorchLinear, kimiTorchLinear, kimiTorchLinear, ehV(10))
	} else {
		kernel := ehSum(ehTri, ehTri, ehV(20), ehMod) // the choice turned into cache rows, and the kernel's call
		t = []plan.HostTerm{{Count: ehSum(ehMod, ehMod, ehV(32), op, op, op, kernel)},
			{Count: ehSum(op, op, ehTri, ehTri, ehV(27), ehCop, ehDG, ehCop, ehTri, op), Prefill: true},
			{Count: ehSum(ehTri, ehV(19), ehDG, ehCop, ehTri), Decode: true}}
		if !x.draft { // the exchanges of a split prompt, each two meetings around a launch, and the second kernel's call
			push := ehSum(ehTri, op, op, ehV(6))
			t = append(t, plan.HostTerm{Count: ehSum(op, op, push, push), Prefill: true, MinTokens: residualSPTokens},
				plan.HostTerm{Count: ehSum(kernel, op), Prefill: true, Decode: true, MinTokens: residualSPTokens})
		}
		for range 6 { // the latents, the queries, the index's three and the output
			rest = ehSum(rest, kimiTorchLinear)
		}
		rest = ehSum(rest, ehMod, ehMod, ehV(24), ehTri, op, op, op, op, ehTri, ehCop)
	}
	if moe {
		rest = ehSum(rest, ehMoE, kimiTorchLinear, ehMod, ehLin, ehCop, ehLin, op)
	} else {
		rest = ehSum(rest, ehLin, ehCop, ehLin)
	}
	return append(t, plan.HostTerm{Count: rest, MinTokens: max(x.eagerMin, 1)})
}

// draftContext states the drafter's passes and the copy of the target's hidden states to its input buffer, or refuses a
// drafter that is not the checkpoint's own layer.
func (x *glm5Next) draftContext(f *forwardBuilder, g *model.Graph) error {
	s, d := f.eng.Speculative, &x.p.Drafts
	if s == nil || s.Method != "mtp" || g.Speculator == nil || g.Speculator.Method != "mtp" || d.Chain <= 0 || d.Adaptive || len(g.Speculator.Stack.Expand()) != 1 {
		return fmt.Errorf("layer 6 (engine lowering): under speculative decoding " + glm5NextName + " layered forward is lowered for a chain of the checkpoint's own draft layer (method mtp)")
	}
	d.FirstPassRows, d.PassRequests = plan.FirstPassScheduled, plan.PassRequestsAll // vllmsettings.DraftPasses
	d.LaterPassesCaptured = x.p.Graphs.Decode == plan.LaunchGraph                   // autoregressive/speculator.py:36-52
	f.entry(len(x.stack)-1, plan.RoleTokenStream, rowAten, cloneShape(f.H), false, true)
	return nil
}

// drafter is one pass of the draft layer (G/mtp.py:88-330), with its head and the drafted token.
func (x *glm5Next) drafter(g *model.Graph) error {
	f, kind := x.f, kindOf(g, g.Speculator.Stack.Expand()[0])
	if kind == nil || attentionNode(kind) == nil {
		return fmt.Errorf("layer 6 (engine lowering): " + glm5NextName + " draft layer's kind is not in the graph, or has no latent attention")
	}
	eh := roleNode(kind, "mtp_eh_proj")
	if eh == nil || eh.K != 2*f.H || eh.N != f.H {
		return fmt.Errorf("layer 6 (engine lowering): "+glm5NextName+" draft layer kind %q lacks its input projection", kind.ID)
	}
	x.draft = true
	defer func() { x.draft = false }()
	H, V := f.H, g.Global.VocabSize
	x.schedule(0)
	x.entry(0, plan.RoleEmbedding, rowEmbedding, plan.PrimitiveShape{N: H}, true)
	x.stream(0, rowTritonEW, 2*H, 2*H*bf16Bytes, 2*H*bf16Bytes, rmsNormOps) // fused_eh_norm: both inputs' norms, side by side
	x.dense(0, eh.N, eh.K)
	if err := x.decoder(0, kind); err != nil {
		return err
	}
	x.boundary(0, false) // the sum and the norm the head reads
	x.entry(0, plan.RoleLMHead, rowCublas, plan.PrimitiveShape{N: V / f.tp, K: H, Format: bf16Format}, false)
	x.entry(0, plan.RoleLogitsGather, rowGather, plan.PrimitiveShape{N: V}, true)
	x.entry(0, plan.RoleSampler, rowTritonEW, plan.PrimitiveShape{N: V}, false)
	return nil
}
