// Original to blis-sglang. EXPERIMENTAL (substrate/registry/experiments/invariance/DESIGN_R4.md §2, Layer 6). The
// DeepSeek-V3 family's forward on the layered core, on compute capabilities 9 and 10, by code analysis of SGLang v0.5.12
// (python/sglang/srt/models/deepseek_v2.py, DSV2 below; models/deepseek_common/attention_forward_methods, AFM;
// layers/attention/trtllm_mla_backend.py, TRT; layers/quantization/fp8_utils.py and modelopt_quant.py).

package lower

import (
	"fmt"
	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan/shapeflag"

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

// latentAttentionOf is the lowered latent attention backend by compute capability. FlashInfer's own (csrc/batch_mla_run.cu for
// the absorbed decode, its ragged wrapper on FlashAttention 3 for the prefill) is priced as FlashAttention 3's: on the 1,028
// shapes AISimulate times for both on H200 (h200_sxm/mla/sglang/0.5.10@8ae6b658) the median ratio is 0.97.
var latentAttentionOf = map[int]string{9: "flashinfer", 10: "trtllm_mla"}

// trtDecodeRows is trtllm_mla's reorder threshold: a request brings one query token to the absorbed decode, and any
// prefill runs multi-head over its new tokens (attention_backend_handler.py handle_attention_trtllm_mla).
const trtDecodeRows = 1

// lowerDeepseek states the forward of a tensor-parallel pool on trtllm_mla and the TRT-LLM experts, the decode in a full
// graph and the prefill eager.
func lowerDeepseek(p *plan.PoolPlan, a *config.ServerArgs, g *model.Graph, chip *hardware.Chip, rel config.Release) error {
	arch, tp, par := g.Global.Architecture, a.TpSize, ParallelOf(a)
	dp := par.AttnDPEnabled // every rank its own attention group, the MLP over the ranks' gathered tokens (RequireMLPTPGather: no all-to-all runs)
	refuse := func(format string, args ...any) error {
		return &NotLowered{Name: "the layered forward of " + arch + " " + fmt.Sprintf(format, args...), Issue: issueLower}
	}
	is := func(s *string, v string) bool { return s != nil && *s == v }
	dsa := is(a.AttentionBackend, "dsa")
	major, _ := chip.CapabilityMajor()
	switch {
	case major != 10 && major != 9:
		return refuse("on compute capability %d", major)
	case dp && (par.AttnTPSize != 1 || par.NumDPRanks != tp || a.MoeDenseTpSize != nil || major != 10 && !dsa):
		return refuse("under attention data parallelism of %d ranks at attention tp %d", par.NumDPRanks, par.AttnTPSize)
	case a.PpSize > 1 || a.AttnCpSize > 1 || !dp && par.AttnTPSize != tp || a.EpSize > 1 && a.EpSize != tp:
		return refuse("beyond tensor parallelism (pp %d, cp %d, ep %d, attention dp %t)", a.PpSize, a.AttnCpSize, a.EpSize, par.AttnDPEnabled)
	case a.SpeculativeAlgorithm != nil && !chainDrafts(a, g, p):
		return refuse("under speculative decoding %s (the MTP drafter is lowered for an EAGLE/NEXTN chain at top-k 1 on the checkpoint's own speculator)", *a.SpeculativeAlgorithm)
	case dsa && major == 10 && (!is(a.DsaDecodeBackend, "trtllm") || kvFP8[a.KvCacheDtype] && !is(a.DsaPrefillBackend, "trtllm") || !kvFP8[a.KvCacheDtype] && !is(a.DsaPrefillBackend, "flashmla_sparse")):
		return refuse("with sparse attention other than FlashInfer's over an fp8 cache, or FlashMLA's prefill and FlashInfer's decode over a bf16 one")
	case dsa && major == 9 && (kvFP8[a.KvCacheDtype] || !is(a.DsaPrefillBackend, "flashmla_sparse") || !is(a.DsaDecodeBackend, "fa3")):
		return refuse("on compute capability 9 with sparse attention other than FlashMLA's prefill and FlashAttention's decode over a bf16 cache")
	case !dsa && !is(a.AttentionBackend, latentAttentionOf[major]):
		return refuse("on an attention backend other than %s", latentAttentionOf[major])
	case major == 10 && a.MoeRunnerBackend != "flashinfer_trtllm" || major == 9 && a.MoeRunnerBackend != "auto" && a.MoeRunnerBackend != "triton" || a2aBackend(a) != "none":
		return refuse("with moe_runner_backend %s, a2a %s", a.MoeRunnerBackend, a2aBackend(a))
	case p.Graphs.Decode != plan.LaunchGraph || p.Graphs.Other != plan.LaunchEager && p.Graphs.Other != "" && p.Graphs.Other != plan.LaunchPiecewise:
		return refuse("with decode graphs %s and prefill graphs %s", p.Graphs.Decode, p.Graphs.Other)
	case p.Graphs.Other == plan.LaunchPiecewise && major == 10 && !dsa && (rel.Name != "" || kvFP8[a.KvCacheDtype]):
		return refuse("with captured prefills on compute capability 10 other than the pin's over a bf16 cache (kv_cache_dtype %s)", a.KvCacheDtype)
	}
	sm, list := "sm_100a", []forwardRow{rowFP4Linear}
	if major == 9 {
		sm, list = "sm_90a", nil
	}
	f := deepseekForward{into: &p.Forward, mode: shapeflag.OwnTokens, expertsRow: rowTRTExperts, attentionRow: rowTRTAttention, p: p, tp: tp, attnTP: par.AttnTPSize, dp: dp, ep: max(a.EpSize, 1), fp8Row: rowDeepGEMM, stored: g.Global.WeightDType, H: g.Global.HiddenSize, arRow: rowJITAR, cache: plan.DtypeBF16, rel: rel}
	if kvFP8[a.KvCacheDtype] {
		f.cache = plan.DtypeFP8
	}
	if fusesAllReduce(a) && tp > 1 {
		f.arRow = rowARFusion
	}
	if major == 9 {
		f.mode, f.aligned, f.expertsRow, f.attentionRow = 0, shapeflag.AlwaysAlignedUntuned, rowTritonMoE, rowFIAttention
		if chip.Name == "h200" { // the tuned file of 256 experts by 256 (engines/sglang/kernels/dispatch/triton.go)
			f.aligned = shapeflag.AlwaysAligned
		}
		if dsa {
			f.attentionRow = rowFA3
		}
	}
	if !dsa && major == 10 && p.Graphs.Other == plan.LaunchPiecewise {
		list = append(list, rowFIAttention)
	}
	if dsa && is(a.DsaPrefillBackend, "flashmla_sparse") {
		list = append(list, rowFlashMLA)
	}
	switch a.Fp8GemmRunnerBackend {
	case "flashinfer_trtllm":
		f.fp8Row = rowTRTLinear
	case "cutlass":
		f.fp8Row = rowBlockwise
		list = append(list, rowTritonMM)
	}
	if n := len(p.Graphs.Buckets); n > 0 {
		f.decodeMax = p.Graphs.Buckets[n-1] * (p.Drafts.Chain + 1) // a verify brings a request's drafts and its last token
	}
	f.row = func(r forwardRow) plan.KernelImpl {
		k, err := blissglang.LayeredImplementation(string(r.prim), r.lib, r.variant, sm)
		if err != nil && f.err == nil {
			f.err = err
		}
		if rel.SerialDeepGEMM && r == rowDeepGEMM {
			k = serialDeepGEMM(k)
		}
		if rel.WideDeepGEMM && major == 10 && r == rowDeepGEMM {
			k = wideDeepGEMM(k)
		}
		if r == rowFP4Linear && rel.FlashInferLinears != "" {
			k.Version = rel.FlashInferLinears
		}
		return k
	}
	if arch == mistralLarge3 {
		f.asMistral()
	}
	f.sm100 = major == 10
	f.neverWhole = rel.NoWholeGLMPrefill && major == 10 && arch == "GlmMoeDsaForCausalLM"
	kinds := map[string]*model.LayerKind{}
	for i := range g.LayerKinds {
		kinds[g.LayerKinds[i].ID] = &g.LayerKinds[i]
	}
	stack, V := g.Stack.Expand(), g.Global.VocabSize
	if f.opening != nil {
		f.opening()
	}
	f.entry(0, plan.RoleEmbedding, rowTritonGat, plan.PrimitiveShape{N: f.H}, !dp)
	for i, id := range stack {
		if kinds[id] == nil {
			return fmt.Errorf("layer 6 (engine lowering): layer %d's kind %q is not in the graph", i, id)
		}
		if err := f.layer(i, kinds[id]); err != nil {
			return err
		}
	}
	last := len(stack) - 1
	f.headTP = tp
	if dp && a.EnableDpLmHead {
		f.headTP = 1
	}
	f.head(last, V)
	f.entry(last, plan.RoleGreedySampler, rowJIT, plan.PrimitiveShape{N: V}, false).Eager = true
	f.entry(last, plan.RolePrepareInputs, rowTritonEW, plan.PrimitiveShape{}, false).Eager = true
	p.Forward = append(p.Forward, plan.LoweredLayer{Layer: last, Role: plan.RoleHost, Eager: true,
		KernelImpl: plan.KernelImpl{Library: "sglang", Version: blissglang.Upstream.Version, Variant: "engine-host", Arch: sm,
			CodeHash: blissglang.Upstream.Commit, Toolkit: "cpython"}})
	if p.Drafts.Chain > 0 {
		f.into, f.drafting = &p.DraftLayers, true
		if rel.TritonDraftExperts && f.expertsRow == rowTRTExperts {
			f.mode, f.aligned, f.expertsRow = 0, tritonFiles(chip), rowTritonMoE
		}
		if err := f.drafter(g.Speculator.Stack.Expand(), kinds, V); err != nil {
			return err
		}
	}
	seen := map[plan.KernelImpl]bool{}
	for _, r := range append(append(list, f.fp8Row, rowDeepGEMM), auxRows...) {
		if k := f.row(r); f.err == nil && !seen[k] {
			seen[k] = true
			p.ForwardRows = append(p.ForwardRows, k)
		}
	}
	if p.Graphs.Other == plan.LaunchPiecewise {
		p.HostActions = hostActions(a, len(stack))
	} else { // an eager prefill has no graph pieces
		p.HostActions = hostActions(a, 0)
		p.HostActions.Pieces, p.HostActions.PieceGlue = 0, plan.HostCount{}
	}
	p.Launches = nil
	return f.err
}

// deepseekForward is what the layers of one forward share.
type deepseekForward struct {
	rel       config.Release // the release whose layers run
	p         *plan.PoolPlan
	tp, ep, H int // tp and ep: the ranks of the MLP
	attnTP    int // the ranks of one attention group; below tp under attention data parallelism (dp)
	headTP    int // the ranks the vocabulary is split over
	dp        bool
	scatter   int         // the data-parallel scatter's shapeflag.ScattersInOne
	stored    model.DType // the checkpoint's weight type
	cache     plan.Dtype
	arRow     forwardRow
	fp8Row    forwardRow // the block-FP8 linear's
	decodeMax int
	// the experts' row with its launch sequence, and the attention's (as qwen35Forward's)
	expertsRow, attentionRow forwardRow
	mode, aligned            int
	sm100, drafting          bool // compute capability 10; the forward being stated is a drafter's
	neverWhole               bool // no sparse prefill attends whole (config.Release.NoWholeGLMPrefill)
	row                      func(forwardRow) plan.KernelImpl
	err                      error
	// boundary, where set, states what stands between two sub-blocks in place of the all-reduce with its norm (the
	// hyper-connections of glm5NextForward): before layer i's mixer, or (second) before its MLP
	boundary func(i int, second bool)
	opening  func()                  // the launches before the embedding
	selects  func(i, experts, k int) // the experts' choice, where it runs before their kernel
	opens    bool                    // the next entry opens an overlap region: every stream before it has joined
	into     *[]plan.LoweredLayer    // the forward being stated: the target's, or a drafter's
}

func (f *deepseekForward) entry(layer int, role string, r forwardRow, s plan.PrimitiveShape, coll bool) *plan.LoweredLayer {
	if r == rowTRTExperts {
		s.Heads |= shapeflag.PaddedToTile
		if !f.rel.CopiesExpertScales {
			s.Heads |= shapeflag.ScalesInOrder
		}
		if !quantizesSerially(s.Format, f.rel) {
			s.Heads |= shapeflag.LinkedToQuantizer
		}
	}
	l := plan.LoweredLayer{Layer: layer, Primitive: r.prim, KernelImpl: f.row(r), Shape: s, Role: role, Join: f.opens}
	f.opens = false
	if coll && f.tp > 1 {
		l.Collective = &plan.Collective{Group: f.tp}
	}
	*f.into = append(*f.into, l)
	return &(*f.into)[len(*f.into)-1]
}

// join is the boundary before layer i's mixer or MLP.
func (f *deepseekForward) join(i int, second bool) {
	if f.boundary != nil {
		f.boundary(i, second)
		return
	}
	f.entry(i, plan.RoleAllReduceNorm, f.arRow, plan.PrimitiveShape{N: f.H}, (second || i > 0) && !f.dp)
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
	sparse := att.AttentionKind == model.AttentionSparseMLA
	if lat <= 0 || rope < 0 || rope == 0 && !sparse || nope <= 0 || vd <= 0 || ql <= 0 || att.NumQHeads%f.attnTP != 0 {
		return fmt.Errorf("layer 6 (engine lowering): layer kind %q: latent %d, rope %d, nope %d, v %d, q latent %d over %d ranks", kind.ID, lat, rope, nope, vd, ql, f.attnTP)
	}
	hl := att.NumQHeads / f.attnTP
	linear := func(n *model.Node, N, K int) error {
		r, format, err := f.linear(n)
		if err == nil {
			f.entry(i, plan.RoleLinear, r, plan.PrimitiveShape{N: N, K: K, Format: format}, false)
		}
		return err
	}
	f.join(i, false)
	above := plan.StepWhen{}
	if qkvA.WeightDType == model.DTypeBF16 && f.fewRows(qkvA.N, f.H) {
		opens := f.opens
		f.entry(i, plan.RoleLinear, rowJIT, plan.PrimitiveShape{N: qkvA.N, K: f.H, Format: bf16Format}, false).When.MaxTokens = smallRouterTokens
		above.MinTokens, f.opens = smallRouterTokens+1, opens
	}
	if err := linear(qkvA, qkvA.N, f.H); err != nil {
		return err
	}
	(*f.into)[len(*f.into)-1].When = above
	f.entry(i, plan.RoleMLANorms, rowRMSNorm, plan.PrimitiveShape{N: ql}, false)
	f.entry(i, plan.RoleMLANorms, rowRMSNorm, plan.PrimitiveShape{N: lat}, false).Stream = 1
	if err := linear(qB, hl*qk, ql); err != nil {
		return err
	}
	joined := sparse && gemm("index_wq_b") != nil && !pooled(kind)
	(*f.into)[len(*f.into)-1].Join = joined
	if sparse && f.p.Drafts.Chain == 0 { // a captured decode projects its queries on the auxiliary stream, under the indexer (AFM forward_absorb_prepare); a verify does not
		q := &(*f.into)[len(*f.into)-1]
		q.Stream, q.StreamMaxTokens = 1, f.decodeMax
	}
	joins := !sparse && f.cache == plan.DtypeFP8 && f.attentionRow == rowTRTAttention // forward_mla.py _fuse_rope_for_trtllm_mla
	if rope > 0 {
		r := f.entry(i, plan.RoleRotary, rowJIT, plan.PrimitiveShape{Heads: hl, KVHeads: 1, HeadDim: rope}, false)
		if joins {
			r.When.Prompt = true
		}
	}
	f.entry(i, plan.RoleMLAKVWrite, rowJIT, plan.PrimitiveShape{KVHeads: 1, HeadDim: lat + rope, Format: units.QuantFormat{PayloadBits: f.cache.Bits()}}, false)
	_, expand, err := f.linear(kvB)
	if err != nil {
		return err
	}
	attn := plan.PrimitiveShape{Heads: hl, KVHeads: 1, HeadDim: lat, N: nope, K: rope, M: vd, Window: trtDecodeRows, Dtype: f.cache, Format: expand}
	if joins {
		attn.Experts = shapeflag.JoinsQuery
	}
	if !f.rel.SerialLatentDecode && f.attentionRow == rowTRTAttention {
		attn.Experts |= shapeflag.LinkedDecode
	}
	role := plan.RoleMLAAttention
	if f.p.Graphs.Other == plan.LaunchPiecewise { // a captured prefill runs absorbed, an eager one multi-head
		role, attn.Window = plan.RoleMLAAttentionQV, max(int(f.p.Graphs.Ceiling), 1)
	}
	if sparse {
		wq, ix := gemm("index_wq_b"), nodeOf(kind, model.Op("Attention"), "block_index_scores")
		if (wq == nil) != (ix == nil) || att.IndexTopK <= 0 {
			return fmt.Errorf("layer 6 (engine lowering): layer kind %q lacks its indexer", kind.ID)
		}
		if ix != nil { // a layer without an indexer reads the rows the last one chose (skip_topk, models/deepseek_v2.py)
			r, format, err := f.linear(wq)
			if err != nil {
				return err
			}
			if wq.WeightDType == model.DTypeBF16 || format == nvfp4Format { // the indexer is outside the checkpoint's 4-bit layers
				r, format = rowDeepGEMM, bf16Format
			}
			shape := plan.PrimitiveShape{Heads: ix.NumQHeads, HeadDim: ix.HeadDim, KVHeads: ix.CompressRatio, M: att.IndexTopK, N: ql, K: f.H, Format: format}
			shape.Window = f.indexBuild()
			if f.sm100 && !f.rel.ScoresKeysInPairs {
				shape.Window |= shapeflag.IndexSplitKeys
			}
			if f.sm100 && !f.rel.ScoresRowsApart && !f.drafting && !pooled(kind) {
				shape.Window |= shapeflag.IndexPairedRows
			}
			if !joined {
				f.entry(i, plan.RoleDSAIndexer, r, shape, false)
			} else {
				// The index joins its streams after its projections, its rotations and its store (nsa_indexer.py forward,
				// _get_q_k_bf16@v0.5.12); its projections run beside query projection b (forward_mla.py forward_absorb_prepare).
				for part := shapeflag.IndexProjections; part <= shapeflag.IndexScores; part++ {
					one := shape
					one.Window |= part << shapeflag.IndexPartShift
					if l := f.entry(i, plan.RoleDSAIndexer, r, one, false); part > shapeflag.IndexProjections {
						l.Join = true
					}
				}
			}
		}
		role, attn.Window = plan.RoleDSAAttention, att.IndexTopK
		if f.neverWhole {
			attn.Format = units.QuantFormat{} // no kv_b_proj stated: no prefill expands the cache and attends whole
		}
	}
	f.entry(i, role, f.attentionRow, attn, false)
	if err := linear(o, f.H, o.K/f.attnTP); err != nil {
		return err
	}
	return f.mlp(i, kind)
}

// pooled is whether the layer's index keeps one key for several tokens (dsa_indexer_kpool.py).
func pooled(kind *model.LayerKind) bool {
	ix := nodeOf(kind, model.Op("Attention"), "block_index_scores")
	return ix != nil && ix.CompressRatio > 1
}

// indexBuild is what the release does in the sparse attention's index.
func (f *deepseekForward) indexBuild() int {
	b := shapeflag.IndexPagedTopK | shapeflag.IndexRaggedTopK
	if f.rel.OneCTATopK {
		b = 0
	} else if f.rel.OneCTAPrefillTopK {
		b = shapeflag.IndexPagedTopK
	}
	if f.rel.SplitIndexScale {
		b |= shapeflag.IndexSplitScale
	}
	return b
}

// mlp is the boundary after layer i's mixer and its MLP: the routed experts beside the shared one, or a dense gated MLP.
func (f *deepseekForward) mlp(i int, kind *model.LayerKind) error {
	gemm := func(role string) *model.Node { return nodeOf(kind, model.Op("GEMM"), role) }
	f.join(i, true)
	decodeMax := f.decodeMax
	if f.dp {
		decodeMax *= f.tp // the ranks' padded decode buckets
		f.entry(i, plan.RoleDPGather, rowJITAR, plan.PrimitiveShape{N: f.H, K: customARMaxBytes}, true)
		defer f.entry(i, plan.RoleDPScatter, rowJITAR, plan.PrimitiveShape{N: f.H, M: f.scatter, K: customARMaxBytes}, true)
	}
	ex := nodeOf(kind, model.Op("GroupedGEMM"), "experts")
	up, side, fp4Experts := gemm("mlp_gate_up"), 0, false
	if ex != nil {
		up, side = gemm("shared_gate_up"), decodeMax
		router := gemm("router")
		if router == nil || ex.TopK <= 0 || ex.N%f.tp != 0 {
			return fmt.Errorf("layer 6 (engine lowering): layer kind %q lacks its router, or does not shard over %d ranks", kind.ID, f.tp)
		}
		d := ex.WeightDType
		if d == "" {
			d = f.stored
		}
		format, ok := map[model.DType]units.QuantFormat{model.DTypeBF16: bf16Format, model.DTypeFP8: fp8Block128, model.DTypeNVFP4: nvfp4Format, model.DTypeMXFP4: mxfp4Format, model.DTypeINT4: int4G32}[d]
		if !ok {
			return &NotLowered{Name: fmt.Sprintf("the DeepSeek family's routed experts over %s weights on the layered core", d), Issue: issueLower}
		}
		fp4Experts = d == model.DTypeNVFP4
		f.router(i, router.N, f.rel.CastsRoutingScores && f.expertsRow == rowTRTExperts)
		if f.selects != nil {
			f.selects(i, router.N, ex.TopK)
		}
		if f.ep > 1 && f.expertsRow == rowTritonMoE { // topk_ids = local_expert_mapping[topk_ids] (token_dispatcher/standard.py dispatch)
			f.entry(i, plan.RoleTokenStream, rowAt, plan.PrimitiveShape{N: ex.TopK, K: ex.TopK * 2 * expertIDBytes, M: ex.TopK * expertIDBytes, Heads: 1}, false)
		}
		f.entry(i, plan.RoleExperts, f.expertsRow, plan.PrimitiveShape{M: ex.TopK, N: ex.N * f.ep / f.tp, K: f.H, Heads: f.mode | f.routing(d), HeadDim: f.aligned, KVHeads: f.ep,
			Experts: ex.Experts, Spread: ex.SpreadMilli(), SpreadGrowth: ex.GrowthMilli(), Format: format}, false)
	}
	if up == nil || up.N%(2*f.tp) != 0 {
		return fmt.Errorf("layer 6 (engine lowering): layer kind %q lacks its gated MLP, or does not shard over %d ranks", kind.ID, f.tp)
	}
	r, format, err := f.linear(up)
	if err != nil {
		return err
	}
	mlp := plan.PrimitiveShape{N: up.N / 2 / f.tp, K: f.H, M: side, Format: format}
	if ex != nil && format == nvfp4Format && !f.rel.ActivatesApart && up.N/f.tp%fusedActivationColumns == 0 {
		mlp.Heads = shapeflag.FusedActivation
	}
	f.entry(i, plan.RoleGatedMLP, r, mlp, false)
	if ex == nil {
		return nil
	}
	if !fp4Experts || f.expertsRow != rowTRTExperts || f.rel.AddsSharedApart {
		f.addShared(i)
		return nil
	}
	// A decode graph's experts add the shared expert's output in their last reduction, which is priced with them.
	bound := decodeMax
	if !f.rel.AddsSharedAtAnySize {
		bound = min(bound, addsSharedTokens)
	}
	f.addShared(i).When.Prompt = true
	f.addShared(i).When = plan.StepWhen{NoPrompt: true, MinTokens: bound + 1}
	f.opens = true
	return nil
}

// The columns of the shared expert's up product that its fused kernel takes whole (deepseek_v2.py, fc1_n % 128).
const fusedActivationColumns = 128

// The most tokens at which the experts' last reduction adds the shared expert's output (SGLANG_MOE_DEFERRED_FINALIZE_MAX_TOKENS).
const addsSharedTokens = 192

// fewRows is whether a bf16 projection of k columns to n runs the kernel for few rows (deepseek_v2.py prepare_qkv_latent).
func (f *deepseekForward) fewRows(n, k int) bool {
	if f.rel.OneShapeFewRows {
		return n == 2112 && k == 7168
	}
	return n%16 == 0 && k%256 == 0
}

// The gate of DeepSeek's width runs a kernel written for it up to smallRouterTokens tokens (deepseek_v2.py MoEGate.forward).
const smallRouterTokens, smallRouterWidth = 16, 7168

// tinyGate is the form of tiny_gemm.py a release's gate over experts experts of width h runs at few tokens, 0 where it has none
// (deepseek_common/utils.py tiny_router_gemm_max_tokens).
func tinyGate(rel config.Release, experts, h int) int {
	if h%512 != 0 || h > 16384 || h <= experts {
		return 0
	}
	switch rel.FewTokenGate {
	case config.GateTiny:
		return shapeflag.TinyGate
	case config.GateTinyTensor:
		return shapeflag.TinyGateTensor
	}
	return 0
}

// router is the gate over experts experts and, where casts, the cast of its bf16 scores to the fp32 the routing takes; the small
// kernel writes fp32.
func (f *deepseekForward) router(i, experts int, casts bool) {
	var above plan.StepWhen
	opens := f.opens
	tiny := tinyGate(f.rel, experts, f.H)
	if tiny != 0 || f.rel.FewTokenGate == config.GateOneWidth && f.H == smallRouterWidth && (experts == 128 || experts == 256 || experts == 384) {
		f.entry(i, plan.RoleGateFP32, rowJIT, plan.PrimitiveShape{M: smallRouterTokens, N: experts, K: f.H, Heads: tiny, Format: bf16Format}, false).When.MaxTokens = smallRouterTokens
		above.MinTokens, f.opens = smallRouterTokens+1, opens
	}
	f.entry(i, plan.RoleRouter, rowCublas, plan.PrimitiveShape{N: experts, K: f.H, Format: bf16Format}, false).When = above
	if casts {
		f.entry(i, plan.RoleTokenStream, rowAt, plan.PrimitiveShape{N: experts, K: experts * bf16Bytes, M: experts * fp32Bytes, Heads: 1}, false).When = above
	}
}

// routing is what the release launches to route the experts of weights d on FlashInfer's kernels.
func (f *deepseekForward) routing(d model.DType) int {
	if f.expertsRow != rowTRTExperts {
		return 0
	}
	var b int
	if f.rel.CastsRoutingBias && d == model.DTypeFP8 {
		b |= shapeflag.CastsBias
	}
	if f.rel.RoutesApart {
		b |= shapeflag.RoutesApart
	}
	return b
}

// addShared adds the shared expert's output to the routed experts', scaled, in one launch once both streams are done
// (deepseek_v2.py maybe_fuse_routed_scale_and_shared_add; mega_moe.py y.add_).
func (f *deepseekForward) addShared(i int) *plan.LoweredLayer {
	f.opens = true
	return f.entry(i, plan.RoleTokenStream, rowAt, plan.PrimitiveShape{N: f.H, K: 2 * f.H * bf16Bytes, M: f.H * bf16Bytes, Heads: 1}, false)
}

// drafter is one pass of the checkpoint's MTP layer (models/deepseek_nextn.py DeepseekModelNextN.forward@v0.5.12): the shared
// embedding, the norms of the embedding and of the target's hidden state, their concatenation, the bf16 projection every rank
// runs whole, one decoder layer, the norm and the target's head. The graph states the layer's weights: bf16 throughout beside
// a target quantized to 4 bits, whose method the drafter drops (quant_config None).
func (f *deepseekForward) drafter(stack []string, kinds map[string]*model.LayerKind, V int) error {
	stream := func(r forwardRow, n, ops int) {
		f.entry(0, plan.RoleTokenStream, r, plan.PrimitiveShape{N: n, K: n * bf16Bytes, M: n * bf16Bytes, Heads: ops}, false)
	}
	f.entry(0, plan.RoleEmbedding, rowTritonGat, plan.PrimitiveShape{N: f.H}, !f.dp)
	stream(rowJIT, f.H, normOps)
	stream(rowJIT, f.H, normOps)
	stream(rowAt, 2*f.H, 1)
	f.entry(0, plan.RoleLinear, rowCublas, plan.PrimitiveShape{N: f.H, K: 2 * f.H, Format: bf16Format}, false)
	for i, id := range stack {
		if kinds[id] == nil {
			return fmt.Errorf("layer 6 (engine lowering): the drafter's layer %d kind %q is not in the graph", i, id)
		}
		if err := f.layer(i, kinds[id]); err != nil {
			return err
		}
	}
	last := len(stack) - 1
	f.head(last, V)
	f.entry(last, plan.RoleGreedySampler, rowJIT, plan.PrimitiveShape{N: V}, false)
	return nil
}

// head is the norm after the last layer and the logits, of the target or the drafter: under attention data parallelism the
// head gathers the ranks' sampled rows and copies this rank's logits back out (logits_processor.py:478-520,1607-1620), unless
// enable_dp_lm_head keeps the whole vocabulary on every rank.
func (f *deepseekForward) head(last, V int) {
	f.entry(last, plan.RoleAllReduceNorm, rowJITAR, plan.PrimitiveShape{N: f.H}, !f.dp)
	gathers := f.dp && f.headTP > 1
	if gathers {
		f.entry(last, plan.RoleDPGather, rowJITAR, plan.PrimitiveShape{N: f.H, M: 1}, true)
	}
	f.entry(last, plan.RoleLMHead, rowCublas, plan.PrimitiveShape{N: V / f.headTP, K: f.H, Format: bf16Format}, false)
	if f.headTP > 1 {
		f.entry(last, plan.RoleLogitsGather, rowGather, plan.PrimitiveShape{N: V}, true)
	}
	if gathers {
		f.entry(last, plan.RoleDPScatter, rowJITAR, plan.PrimitiveShape{N: V, M: 1}, true)
	}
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
