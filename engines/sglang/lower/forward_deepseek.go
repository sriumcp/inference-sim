// Original to blis-sglang. EXPERIMENTAL (substrate/registry/experiments/invariance/DESIGN_R4.md §2, Layer 6). The
// DeepSeek-V3 family's forward on the layered core, on compute capability 10, by code analysis of SGLang v0.5.12
// (python/sglang/srt/models/deepseek_v2.py, DSV2 below; models/deepseek_common/attention_forward_methods, AFM;
// layers/attention/trtllm_mla_backend.py, TRT; layers/quantization/fp8_utils.py and modelopt_quant.py).

package lower

import (
	"fmt"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/contracts/spec/hardware"
	"github.com/inference-sim/inference-sim/substrate/contracts/spec/model"
	"github.com/inference-sim/inference-sim/substrate/contracts/units"

	blissglang "github.com/inference-sim/inference-sim/engines/sglang"
	"github.com/inference-sim/inference-sim/engines/sglang/config"
)

// The rows the family adds: the block-FP8 linear on DeepGEMM, or on FlashInfer's TRT-LLM kernels where the deployment states
// fp8_gemm_runner_backend flashinfer_trtllm, and FlashInfer's 4-bit linear.
var (
	rowDeepGEMM  = forwardRow{plan.PrimGEMM, "sgl-deep-gemm", "fp8_gemm_nt[jit]"}
	rowTRTLinear = forwardRow{plan.PrimGEMM, "flashinfer-cubin", "trtllm_gemm"}
	rowBlockwise = forwardRow{plan.PrimGEMM, "sglang-kernel", "fp8_blockwise_scaled_mm"}
	rowTritonMM  = forwardRow{plan.PrimGEMM, "sglang", "triton.gemm[jit]"}
	rowFP4Linear = forwardRow{plan.PrimGEMM, "flashinfer", "gemm[jit]"}
)

var (
	deepseekArchs = map[string]bool{"DeepseekV3ForCausalLM": true, "GlmMoeDsaForCausalLM": true}
	fp8Block128   = units.QuantFormat{PayloadBits: 8, ScaleBits: 32, BlockElements: 128 * 128}
)

// trtDecodeRows is trtllm_mla's reorder threshold: a request brings one query token to the absorbed decode, and any
// prefill runs multi-head over its new tokens (attention_backend_handler.py handle_attention_trtllm_mla).
const trtDecodeRows = 1

// lowerDeepseek states the forward of a tensor-parallel pool on trtllm_mla and the TRT-LLM experts, the decode in a full
// graph and the prefill eager.
func lowerDeepseek(p *plan.PoolPlan, a *config.ServerArgs, g *model.Graph, chip *hardware.Chip) error {
	arch, tp, par := g.Global.Architecture, a.TpSize, ParallelOf(a)
	refuse := func(format string, args ...any) error {
		return &NotLowered{Name: "the layered forward of " + arch + " " + fmt.Sprintf(format, args...), Issue: issueLower}
	}
	is := func(s *string, v string) bool { return s != nil && *s == v }
	dsa := is(a.AttentionBackend, "dsa")
	major, _ := chip.CapabilityMajor()
	switch {
	case major != 10:
		return refuse("on compute capability %d", major)
	case a.PpSize > 1 || a.AttnCpSize > 1 || par.AttnDPEnabled || par.AttnTPSize != tp || a.EpSize > 1 && a.EpSize != tp:
		return refuse("beyond tensor parallelism (pp %d, cp %d, ep %d, attention dp %t)", a.PpSize, a.AttnCpSize, a.EpSize, par.AttnDPEnabled)
	case a.SpeculativeAlgorithm != nil:
		return refuse("under speculative decoding %s", *a.SpeculativeAlgorithm)
	case dsa && (a.KvCacheDtype != "fp8_e4m3" || !is(a.DsaPrefillBackend, "trtllm") || !is(a.DsaDecodeBackend, "trtllm")):
		return refuse("with sparse attention other than FlashInfer's over an fp8 cache")
	case !dsa && !is(a.AttentionBackend, "trtllm_mla"):
		return refuse("on an attention backend other than trtllm_mla")
	case a.MoeRunnerBackend != "flashinfer_trtllm" || a2aBackend(a) != "none":
		return refuse("with moe_runner_backend %s, a2a %s", a.MoeRunnerBackend, a2aBackend(a))
	case p.Graphs.Decode != plan.LaunchGraph || p.Graphs.Other != plan.LaunchEager && p.Graphs.Other != "":
		return refuse("with decode graphs %s and prefill graphs %s", p.Graphs.Decode, p.Graphs.Other)
	}
	const sm = "sm_100a"
	list := []forwardRow{rowFP4Linear}
	f := deepseekForward{p: p, tp: tp, ep: max(a.EpSize, 1), fp8Row: rowDeepGEMM, stored: g.Global.WeightDType, H: g.Global.HiddenSize, arRow: rowJITAR, cache: plan.DtypeBF16}
	if kvFP8[a.KvCacheDtype] {
		f.cache = plan.DtypeFP8
	}
	if b := a.FlashinferAllreduceFusionBackend; b != nil && *b == "auto" && tp > 1 {
		f.arRow = rowARFusion
	}
	switch a.Fp8GemmRunnerBackend {
	case "flashinfer_trtllm":
		f.fp8Row = rowTRTLinear
	case "cutlass":
		f.fp8Row = rowBlockwise
		list = append(list, rowTritonMM)
	}
	if n := len(p.Graphs.Buckets); n > 0 {
		f.decodeMax = p.Graphs.Buckets[n-1]
	}
	f.row = func(r forwardRow) plan.KernelImpl {
		k, err := blissglang.LayeredImplementation(string(r.prim), r.lib, r.variant, sm)
		if err != nil && f.err == nil {
			f.err = err
		}
		return k
	}
	kinds := map[string]*model.LayerKind{}
	for i := range g.LayerKinds {
		kinds[g.LayerKinds[i].ID] = &g.LayerKinds[i]
	}
	stack, V := g.Stack.Expand(), g.Global.VocabSize
	f.entry(0, plan.RoleEmbedding, rowTritonGat, plan.PrimitiveShape{N: f.H}, true)
	for i, id := range stack {
		if kinds[id] == nil {
			return fmt.Errorf("layer 6 (engine lowering): layer %d's kind %q is not in the graph", i, id)
		}
		if err := f.layer(i, kinds[id]); err != nil {
			return err
		}
	}
	last := len(stack) - 1
	f.entry(last, plan.RoleAllReduceNorm, rowJITAR, plan.PrimitiveShape{N: f.H}, true)
	f.entry(last, plan.RoleLMHead, rowCublas, plan.PrimitiveShape{N: V / tp, K: f.H, Format: bf16Format}, false)
	if tp > 1 {
		f.entry(last, plan.RoleLogitsGather, rowGather, plan.PrimitiveShape{N: V}, true)
	}
	f.entry(last, plan.RoleGreedySampler, rowJIT, plan.PrimitiveShape{N: V}, false).Eager = true
	f.entry(last, plan.RolePrepareInputs, rowTritonEW, plan.PrimitiveShape{}, false).Eager = true
	p.Forward = append(p.Forward, plan.LoweredLayer{Layer: last, Role: plan.RoleHost, Eager: true,
		KernelImpl: plan.KernelImpl{Library: "sglang", Version: blissglang.Upstream.Version, Variant: "engine-host", Arch: sm,
			CodeHash: blissglang.Upstream.Commit, Toolkit: "cpython"}})
	seen := map[plan.KernelImpl]bool{}
	for _, r := range append(append(list, f.fp8Row, rowDeepGEMM), auxRows...) {
		if k := f.row(r); f.err == nil && !seen[k] {
			seen[k] = true
			p.ForwardRows = append(p.ForwardRows, k)
		}
	}
	p.HostActions = hostActions(a, 0) // an eager prefill has no graph pieces
	p.HostActions.Pieces, p.HostActions.PieceGlue = 0, plan.HostCount{}
	p.Launches = nil
	return f.err
}

// deepseekForward is what the layers of one forward share.
type deepseekForward struct {
	p         *plan.PoolPlan
	tp, ep, H int
	stored    model.DType // the checkpoint's weight type
	cache     plan.Dtype
	arRow     forwardRow
	fp8Row    forwardRow // the block-FP8 linear's
	decodeMax int
	row       func(forwardRow) plan.KernelImpl
	err       error
}

func (f *deepseekForward) entry(layer int, role string, r forwardRow, s plan.PrimitiveShape, coll bool) *plan.LoweredLayer {
	l := plan.LoweredLayer{Layer: layer, Primitive: r.prim, KernelImpl: f.row(r), Shape: s, Role: role}
	if coll && f.tp > 1 {
		l.Collective = &plan.Collective{Group: f.tp}
	}
	f.p.Forward = append(f.p.Forward, l)
	return &f.p.Forward[len(f.p.Forward)-1]
}

// linear is the row and format of a dense weight: its own type, or the checkpoint's where the node states none.
func (f *deepseekForward) linear(n *model.Node) (forwardRow, units.QuantFormat, error) {
	d := n.WeightDType
	if d == "" {
		d = f.stored
	}
	switch d {
	case model.DTypeBF16:
		return rowCublas, bf16Format, nil
	case model.DTypeFP8:
		return f.fp8Row, fp8Block128, nil
	case model.DTypeNVFP4:
		return rowFP4Linear, nvfp4Format, nil
	}
	return forwardRow{}, units.QuantFormat{}, &NotLowered{Name: fmt.Sprintf("the DeepSeek family's %s over %s weights on the layered core", n.Role, d), Issue: issueLower}
}

// layer is one decoder layer. Attention (AFM forward_mla.py and forward_mha.py): the fused query and latent projection,
// two RMSNorms, q_b_proj, the rotary embedding, the latent cache write, then either the absorbed decode or, for a prefill,
// kv_b_proj, the key concatenation and the ragged multi-head launch; o_proj. MLP (DSV2 DeepseekV2MoE.forward): in the
// decode graph the shared expert runs on the auxiliary stream (forward_normal_dual_stream).
func (f *deepseekForward) layer(i int, kind *model.LayerKind) error {
	gemm := func(role string) *model.Node { return nodeOf(kind, model.Op("GEMM"), role) }
	att, qkvA, qB, kvB, o := cacheAttention(kind), gemm("qkv_a_proj"), gemm("q_b_proj"), gemm("kv_b_proj"), gemm("o_proj")
	if att == nil || qkvA == nil || qB == nil || kvB == nil || o == nil || att.AttentionKind != model.AttentionMLA && att.AttentionKind != model.AttentionSparseMLA || att.NumKVHeads != 1 {
		return fmt.Errorf("layer 6 (engine lowering): layer kind %q lacks its latent attention or projections", kind.ID)
	}
	lat, rope := att.KVLoRARank, att.QKRopeHeadDim
	qk, vd := att.PrefillQKHeadDim, att.PrefillVHeadDim
	if att.AttentionKind == model.AttentionSparseMLA && att.NumQHeads > 0 {
		qk, vd = qB.N/att.NumQHeads, o.K/att.NumQHeads // no multi-head prefill to state them for
	}
	nope, ql := qk-rope, qkvA.N-lat-rope
	if lat <= 0 || rope <= 0 || nope <= 0 || vd <= 0 || ql <= 0 || att.NumQHeads%f.tp != 0 {
		return fmt.Errorf("layer 6 (engine lowering): layer kind %q: latent %d, rope %d, nope %d, v %d, q latent %d over %d ranks", kind.ID, lat, rope, nope, vd, ql, f.tp)
	}
	hl := att.NumQHeads / f.tp
	linear := func(n *model.Node, N, K int) error {
		r, format, err := f.linear(n)
		if err == nil {
			f.entry(i, plan.RoleLinear, r, plan.PrimitiveShape{N: N, K: K, Format: format}, false)
		}
		return err
	}
	f.entry(i, plan.RoleAllReduceNorm, f.arRow, plan.PrimitiveShape{N: f.H}, i > 0)
	if err := linear(qkvA, qkvA.N, f.H); err != nil {
		return err
	}
	f.entry(i, plan.RoleMLANorms, rowRMSNorm, plan.PrimitiveShape{N: ql}, false)
	f.entry(i, plan.RoleMLANorms, rowRMSNorm, plan.PrimitiveShape{N: lat}, false).Stream = 1
	if err := linear(qB, hl*qk, ql); err != nil {
		return err
	}
	f.entry(i, plan.RoleRotary, rowJIT, plan.PrimitiveShape{Heads: hl, KVHeads: 1, HeadDim: rope}, false)
	f.entry(i, plan.RoleMLAKVWrite, rowJIT, plan.PrimitiveShape{KVHeads: 1, HeadDim: lat + rope, Format: units.QuantFormat{PayloadBits: f.cache.Bits()}}, false)
	_, expand, err := f.linear(kvB)
	if err != nil {
		return err
	}
	attn := plan.PrimitiveShape{Heads: hl, KVHeads: 1, HeadDim: lat, N: nope, K: rope, M: vd, Window: trtDecodeRows, Dtype: f.cache, Format: expand}
	role := plan.RoleMLAAttention
	if att.AttentionKind == model.AttentionSparseMLA {
		wq, ix := gemm("index_wq_b"), nodeOf(kind, model.Op("Attention"), "block_index_scores")
		if wq == nil || ix == nil || att.IndexTopK <= 0 {
			return fmt.Errorf("layer 6 (engine lowering): layer kind %q lacks its indexer", kind.ID)
		}
		r, format, err := f.linear(wq)
		if err != nil {
			return err
		}
		if wq.WeightDType == model.DTypeBF16 || format == nvfp4Format { // the indexer is outside the checkpoint's 4-bit layers
			r, format = rowDeepGEMM, bf16Format
		}
		f.entry(i, plan.RoleDSAIndexer, r, plan.PrimitiveShape{Heads: ix.NumQHeads, HeadDim: ix.HeadDim, M: att.IndexTopK, N: ql, K: f.H, Format: format}, false)
		role, attn.Window = plan.RoleDSAAttention, att.IndexTopK
	}
	f.entry(i, role, rowTRTAttention, attn, false)
	if err := linear(o, f.H, o.K/f.tp); err != nil {
		return err
	}
	f.entry(i, plan.RoleAllReduceNorm, f.arRow, plan.PrimitiveShape{N: f.H}, true)
	ex := nodeOf(kind, model.Op("GroupedGEMM"), "experts")
	up, side := gemm("mlp_gate_up"), 0
	if ex != nil {
		up, side = gemm("shared_gate_up"), f.decodeMax
		router := gemm("router")
		if router == nil || ex.TopK <= 0 || ex.N%f.tp != 0 {
			return fmt.Errorf("layer 6 (engine lowering): layer kind %q lacks its router, or does not shard over %d ranks", kind.ID, f.tp)
		}
		d := ex.WeightDType
		if d == "" {
			d = f.stored
		}
		format, ok := map[model.DType]units.QuantFormat{model.DTypeFP8: fp8Block128, model.DTypeNVFP4: nvfp4Format}[d]
		if !ok {
			return &NotLowered{Name: fmt.Sprintf("the DeepSeek family's routed experts over %s weights on the layered core", d), Issue: issueLower}
		}
		f.entry(i, plan.RoleRouter, rowCublas, plan.PrimitiveShape{N: router.N, K: f.H, Format: bf16Format}, false)
		f.entry(i, plan.RoleExperts, rowTRTExperts, plan.PrimitiveShape{M: ex.TopK, N: ex.N * f.ep / f.tp, K: f.H, Heads: ownTokens, KVHeads: f.ep,
			Experts: ex.Experts, Spread: ex.SpreadMilli(), Format: format}, false)
	}
	if up == nil || up.N%(2*f.tp) != 0 {
		return fmt.Errorf("layer 6 (engine lowering): layer kind %q lacks its gated MLP, or does not shard over %d ranks", kind.ID, f.tp)
	}
	r, format, err := f.linear(up)
	if err != nil {
		return err
	}
	f.entry(i, plan.RoleGatedMLP, r, plan.PrimitiveShape{N: up.N / 2 / f.tp, K: f.H, M: side, Format: format}, false)
	return nil
}

// cacheAttention is the layer's attention over the engine's cache (a sparse layer's indexer scores are an attention node too).
func cacheAttention(k *model.LayerKind) *model.Node {
	for i := range k.Nodes {
		if n := &k.Nodes[i]; n.Op == model.OpAttention && n.Role != "block_index_scores" {
			return n
		}
	}
	return nil
}
