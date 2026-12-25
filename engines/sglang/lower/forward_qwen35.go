// Original to blis-sglang. EXPERIMENTAL (substrate/registry/experiments/invariance/DESIGN_R4.md §2,
// Layer 6). Qwen3.5's mixture-of-experts forward on the layered core, on compute capability 10, by code
// analysis of SGLang v0.5.14 (python/sglang/srt/models/qwen3_5.py, Q35 below; qwen2_moe.py, Q2M;
// layers/attention/linear/gdn_backend.py, GDN; layers/attention/trtllm_mha_backend.py).

package lower

import (
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/contracts/spec/hardware"
	"github.com/inference-sim/inference-sim/substrate/contracts/spec/model"
	"github.com/inference-sim/inference-sim/substrate/contracts/units"

	blissglang "github.com/inference-sim/inference-sim/engines/sglang"
	"github.com/inference-sim/inference-sim/engines/sglang/config"
	"github.com/inference-sim/inference-sim/engines/sglang/kernels/dispatch"
)

// The rows Qwen3.5's forward adds: FlashInfer's TRT-LLM generated attention and experts.
var (
	rowTRTAttention = forwardRow{plan.PrimAttentionDecode, "flashinfer-cubin", "trtllm_fmha"}
	rowTRTExperts   = forwardRow{plan.PrimMoEGroupedGEMM, "flashinfer-cubin", "trtllm_fused_moe"}
	// SGLang's own Triton attention.
	rowTritonAttention = forwardRow{plan.PrimAttentionDecode, "sglang", "triton.attention[jit]"}
)

var (
	qwen35Archs = map[string]bool{"Qwen3_5MoeForConditionalGeneration": true}
	nvfp4Format = units.QuantFormat{PayloadBits: 4, ScaleBits: 8, BlockElements: 16}
	kvFP8       = map[string]bool{"fp8_e4m3": true}
)

const (
	gdnHeadDim    = 128 // linear_key_head_dim == linear_value_head_dim
	prefillTriton = 1   // op/forward/gdn PrefillTriton
	trackEach     = 1   // op/forward/gdn TrackEach
	commitIndexed = 1   // op/forward/mamba2 CommitIndexed
	// op/forward/mamba2 CommitFoldsRecord
	commitFoldsRecord = 2
	// op/forward/gdn's bits beside PrefillTriton
	decodeFlashInfer, prefillFlashInfer, verifyFlashInfer, fusedProjection = 2, 4, 8, 16
	verifyRecordsInputs, verifyRecordsUpdates                              = 32, 64
	perSFUTenth                                                            = 1 // a gdn_stream entry's special-function operations per element, in tenths
	normOps                                                                = 5 // a Gemma RMSNorm's CUDA-core operations per element (square, sum, scale, weight, add)
	streamOps                                                              = 4 // a rope's, a gate's or an activation's
	gatedNormOps                                                           = 8 // fused_norm_gate's: RMSNorm, SiLU, product
	bf16Bytes                                                              = 2
	fp32Bytes                                                              = 4
	sigmoidPerElem                                                         = 1
	maskedVerify                                                           = 1 // op/forward/attention MaskedVerify
	ownTokens                                                              = 1 // op/forward/experts OwnTokens: ep_size splits the experts inside the tensor-parallel group
)

// attentionOf are the lowered attention backends by compute capability and tritonTuned the devices whose tuned Triton files hold
// Qwen3.5's expert shapes (engines/sglang/kernels/dispatch/triton.go).
var (
	attentionOf = map[int]map[string]forwardRow{
		9:  {"flashinfer": rowFIAttention, "fa3": rowFA3GQA},
		10: {"trtllm_mha": rowTRTAttention, "triton": rowTritonAttention},
	}
	tritonTuned = map[string]bool{"h100": true}
)

// op/forward/experts AlwaysAligned, AlwaysAlignedUntuned and SummedInDown.
const aligned, alignedUntuned, summedInDown = 2, 3, 4

// untunedExperts is op/forward/experts Untuned: FlashInfer's start-up tuning left the experts' kernel at its own heuristic.
const untunedExperts = 16

// tritonFiles is the experts' launch sequence of a drafter on Triton beside a FlashInfer target: SGLang ships tuned files for the
// B200 and none for the other devices of compute capability 10.
func tritonFiles(chip *hardware.Chip) int {
	if chip.Name == "b200" {
		return aligned
	}
	return alignedUntuned
}

// lowerQwen35Forward states the forward of a pool on TRT-LLM attention and experts: tensor parallelism over one
// node; on compute capability 9 FlashInfer attention and Triton experts; bf16 or block-FP8 weights, or 4-bit (NVFP4) experts beside bf16 or block-FP8 linears (SGLang drops modelopt_fp4 from the mixers'
// projections, Q35:566-571), the decode in a full graph and the prefill eager.
func lowerQwen35Forward(p *plan.PoolPlan, a *config.ServerArgs, g *model.Graph, chip *hardware.Chip, rel config.Release) error {
	arch, tp, par := g.Global.Architecture, a.TpSize, ParallelOf(a)
	refuse := func(format string, args ...any) error {
		return &NotLowered{Name: "the layered forward of " + arch + " " + fmt.Sprintf(format, args...), Issue: issueLower}
	}
	major, _ := chip.CapabilityMajor()
	// QwenSparseAttnBackend serves every full-attention layer of Qwen4-Exp, a drafter's too, whatever attention_backend says
	// (arg_groups/kv_shard_hook.py:64-68, speculative/draft_utils.py:173-201@c4af57ff).
	qsa := qwen4ExpArchs[g.Global.Architecture]
	dp := par.AttnDPEnabled // every rank its own mixers, the experts over the ranks' gathered tokens (RequireMLPTPGather)
	switch {
	case major != 10 && major != 9:
		return refuse("on compute capability %d", major)
	case dp && (par.AttnTPSize != 1 || par.NumDPRanks != tp || a.MoeDenseTpSize != nil):
		return refuse("under attention data parallelism of %d ranks at attention tp %d", par.NumDPRanks, par.AttnTPSize)
	case a.PpSize > 1 || a.AttnCpSize > 1 || !dp && par.AttnTPSize != tp || a.EpSize > 1 && a.EpSize != tp:
		return refuse("beyond tensor parallelism (pp %d, cp %d, ep %d, attention dp %t)", a.PpSize, a.AttnCpSize, a.EpSize, dp)
	case a.SpeculativeAlgorithm != nil && !chainDrafts(a, g, p):
		return refuse("under speculative decoding %s (the MTP drafter is lowered for an EAGLE/NEXTN chain at top-k 1 on the checkpoint's own speculator only)", *a.SpeculativeAlgorithm)
	case a.EnableLinearReplayssm:
		return refuse("with ReplaySSM's buffered decode")
	case qsa && dp:
		return refuse("under attention data parallelism, for Qwen4-Exp")
	case !qsa && (a.AttentionBackend == nil || attentionOf[major][*a.AttentionBackend] == (forwardRow{})):
		return refuse("on an attention backend other than %s", strings.Join(slices.Sorted(maps.Keys(attentionOf[major])), " or "))
	case !qsa && *a.AttentionBackend != "flashinfer" && *a.AttentionBackend != "trtllm_mha" && kvFP8[a.KvCacheDtype]:
		return refuse("on attention backend %s over an fp8 cache", *a.AttentionBackend)
	case !qsa && *a.AttentionBackend == "triton" && (p.Drafts.Chain > 0 || a.TritonAttentionNumKvSplits != dispatch.TritonKVSplits || a.TritonAttentionSplitTileSize != nil):
		return refuse("on Triton attention with drafts, or with other key splits than %d a request", dispatch.TritonKVSplits)
	case major == 10 && a.MoeRunnerBackend != "flashinfer_trtllm" || major == 9 && a.MoeRunnerBackend != "auto" && a.MoeRunnerBackend != "triton" || a2aBackend(a) != "none":
		return refuse("with moe_runner_backend %s, a2a %s", a.MoeRunnerBackend, a2aBackend(a))
	case p.Graphs.Decode != plan.LaunchGraph || p.Graphs.Other == plan.LaunchGraph:
		return refuse("with decode graphs %s and prefill graphs %s", p.Graphs.Decode, p.Graphs.Other)
	}
	sm := map[int]string{9: "sm_90a", 10: "sm_100a"}[major]
	var err error
	row := func(r forwardRow) plan.KernelImpl {
		if err != nil {
			return plan.KernelImpl{}
		}
		var k plan.KernelImpl
		k, err = blissglang.LayeredImplementation(string(r.prim), r.lib, r.variant, sm)
		if rel.WideDeepGEMM && major == 10 && r == rowDeepGEMM {
			k = wideDeepGEMM(k)
		}
		return k
	}
	attention := rowTRTAttention
	if !qsa {
		attention = attentionOf[major][*a.AttentionBackend]
	}
	q := qwen35Forward{mode: ownTokens, expertsRow: rowTRTExperts, attentionRow: attention, tp: tp, attnTP: par.AttnTPSize, headTP: tp, dp: dp, ep: max(a.EpSize, 1), summed: a.EnableFusedMoeSumAllReduce, stored: g.Global.WeightDType, H: g.Global.HiddenSize, V: g.Global.VocabSize, cache: plan.DtypeBF16, arRow: rowJITAR, fp8Row: rowDeepGEMM, rel: rel}
	if kvFP8[a.KvCacheDtype] {
		q.cache = plan.DtypeFP8
	}
	if major == 9 {
		q.mode, q.aligned, q.expertsRow = 0, alignedUntuned, rowTritonMoE
		if tritonTuned[chip.Name] {
			q.aligned = aligned
		}
	}
	if dp && a.EnableDpLmHead {
		q.headTP = 1
	}
	q.state, q.tracks = plan.DtypeFP32, !a.DisableRadixCache
	if d := a.MambaSsmDtype; d != nil && *d == "bfloat16" {
		q.state = plan.DtypeBF16
	}
	var why string
	if q.kernels, why = deltaNetKernels(a, major, q.state, rel); why != "" {
		return refuse("%s", why)
	}
	if q.replays = a.EnableLinearReplayssmSpec && p.Drafts.Chain > 0; q.replays {
		q.kernels |= verifyRecordsUpdates
	}
	if fusesAllReduce(a) && tp > 1 && !rel.NoGemmaFusion {
		q.arRow = rowARFusion
	}
	switch a.Fp8GemmRunnerBackend {
	case "flashinfer_trtllm":
		q.fp8Row = rowTRTLinear
	case "cutlass":
		return refuse("with fp8_gemm_runner_backend cutlass")
	}
	if n := len(p.Graphs.Buckets); n > 0 {
		q.decodeMax = p.Graphs.Buckets[n-1] * (p.Drafts.Chain + 1) // a verify brings a request's drafts and its last token
		if dp {
			q.decodeMax *= tp // the ranks' padded decode buckets
		}
	}
	into := &p.Forward // the target's forward, then the drafter's (DraftLayers)
	q.entry = func(layer int, role string, r forwardRow, s plan.PrimitiveShape, coll bool) *plan.LoweredLayer {
		l := plan.LoweredLayer{Layer: layer, Primitive: r.prim, KernelImpl: row(r), Shape: s, Role: role}
		if coll && tp > 1 {
			l.Collective = &plan.Collective{Group: tp}
		}
		*into = append(*into, l)
		return &(*into)[len(*into)-1]
	}
	kinds := map[string]*model.LayerKind{}
	for i := range g.LayerKinds {
		kinds[g.LayerKinds[i].ID] = &g.LayerKinds[i]
	}
	stack := g.Stack.Expand()
	target, drafter, aux := q.layers, q.drafter, auxRows
	if qwen4ExpArchs[arch] {
		x, e := newQwen4Exp(&q, a, major, kinds[stack[0]])
		if e != nil {
			return e
		}
		target, drafter, aux = x.target, x.drafter, append([]forwardRow{rowSelectedPrefill}, auxRows...)
	}
	q.entry(0, plan.RoleEmbedding, rowTritonGat, plan.PrimitiveShape{N: q.H}, !q.dp)
	if e := target(stack, kinds); e != nil {
		return e
	}
	last := len(stack) - 1
	if p.Drafts.Chain > 0 {
		q.commit(last, stack, kinds)
	}
	q.entry(last, plan.RoleGreedySampler, rowJIT, plan.PrimitiveShape{N: q.V}, false).Eager = true
	q.entry(last, plan.RolePrepareInputs, rowTritonEW, plan.PrimitiveShape{}, false).Eager = true
	if err != nil {
		return err
	}
	p.Forward = append(p.Forward, plan.LoweredLayer{Layer: last, Role: plan.RoleHost, Eager: true,
		KernelImpl: plan.KernelImpl{Library: "sglang", Version: blissglang.Upstream.Version, Variant: "engine-host", Arch: sm,
			CodeHash: blissglang.Upstream.Commit, Toolkit: "cpython"}})
	if p.Drafts.Chain > 0 {
		into = &p.DraftLayers
		if rel.TritonDraftExperts && q.expertsRow == rowTRTExperts {
			q.mode, q.aligned, q.expertsRow = 0, tritonFiles(chip), rowTritonMoE
		}
		if e := drafter(g.Speculator.Stack.Expand(), kinds); e != nil {
			return e
		}
	}
	seen := map[plan.KernelImpl]bool{}
	if q.fp8 {
		aux = append([]forwardRow{q.fp8Row, rowDeepGEMM}, aux...)
	}
	for _, r := range aux {
		k := row(r)
		if err != nil {
			return err
		}
		if !seen[k] {
			seen[k] = true
			p.ForwardRows = append(p.ForwardRows, k)
		}
	}
	p.HostActions = hybridHostActions(a, p.Graphs.Other, len(stack)) // the same scheduler and hybrid-state metadata
	p.Launches = nil
	return nil
}

// qwen35Forward is what the layers of one forward share.
type qwen35Forward struct {
	tp, ep int
	attnTP int  // the ranks of one attention group; 1 under attention data parallelism (dp)
	headTP int  // the ranks the vocabulary is split over
	dp     bool // each rank mixes its own requests' tokens
	H, V   int
	stored model.DType // the checkpoint's weight type
	cache  plan.Dtype
	// the experts' row with its launch sequence (op/forward/experts OwnTokens; AlwaysAligned on Triton), and the attention's
	expertsRow, attentionRow forwardRow
	mode, aligned            int
	summed                   bool       // enable_fused_moe_sum_all_reduce
	state                    plan.Dtype // the recurrent state's (mamba_ssm_dtype)
	tracks                   bool       // the radix cache keeps recurrent states
	kernels                  int        // the delta net's (op/forward/gdn PrefillTriton and the bits beside it)
	replays                  bool       // a verify records its updates for the commit (--enable-linear-replayssm-spec)
	arRow                    forwardRow
	rel                      config.Release // the release whose layers run
	fp8Row                   forwardRow     // the block-FP8 linears'
	fp8                      bool           // a linear is block-FP8
	decodeMax                int            // the most tokens a decode graph runs
	entry                    func(int, string, forwardRow, plan.PrimitiveShape, bool) *plan.LoweredLayer
}

// stream is a streaming kernel over n elements a token, rd bytes read and wr written, with ops CUDA-core and
// sfu special-function operations per element.
func (q *qwen35Forward) stream(i int, r forwardRow, n, rd, wr, ops, sfu int) *plan.LoweredLayer {
	return q.entry(i, plan.RoleTokenStream, r, plan.PrimitiveShape{N: n, K: rd, M: wr, Heads: ops, KVHeads: sfu}, false)
}

// dtype is a node's weight type: its own, or the checkpoint's where it states none.
func (q *qwen35Forward) dtype(n *model.Node) model.DType {
	if n.WeightDType != "" {
		return n.WeightDType
	}
	return q.stored
}

func (q *qwen35Forward) linear(i int, role string, n *model.Node, shardN, shardK int) (*plan.LoweredLayer, error) {
	switch q.dtype(n) {
	case model.DTypeBF16:
		return q.entry(i, role, rowCublas, plan.PrimitiveShape{N: n.N / shardN, K: n.K / shardK, Format: bf16Format}, false), nil
	case model.DTypeFP8:
		q.fp8 = true
		return q.entry(i, role, q.fp8Row, plan.PrimitiveShape{N: n.N / shardN, K: n.K / shardK, Format: fp8Block128}, false), nil
	default:
		return nil, &NotLowered{Name: "Qwen3.5's " + role + " over " + string(q.dtype(n)) + " weights on the layered core", Issue: issueLower}
	}
}

// layers are a stack's decoder layers and what follows them: the last all-reduce with the final norm, lm_head over
// the sampled rows and the logits all-gather.
func (q *qwen35Forward) layers(stack []string, kinds map[string]*model.LayerKind) error {
	for i, id := range stack {
		if kinds[id] == nil {
			return fmt.Errorf("layer 6 (engine lowering): layer %d's kind %q is not in the graph", i, id)
		}
		if err := q.layer(i, kinds[id]); err != nil {
			return err
		}
	}
	last := len(stack) - 1
	q.entry(last, plan.RoleAllReduceNorm, rowJITAR, plan.PrimitiveShape{N: q.H}, !q.dp)
	gathers := q.dp && q.headTP > 1
	if gathers {
		q.entry(last, plan.RoleDPGather, rowJITAR, plan.PrimitiveShape{N: q.H, M: 1}, true)
	}
	q.entry(last, plan.RoleLMHead, rowCublas, plan.PrimitiveShape{N: q.V / q.headTP, K: q.H, Format: bf16Format}, false)
	if q.headTP > 1 {
		q.entry(last, plan.RoleLogitsGather, rowGather, plan.PrimitiveShape{N: q.V}, true)
	}
	if gathers {
		q.entry(last, plan.RoleDPScatter, rowJITAR, plan.PrimitiveShape{N: q.V, M: 1}, true)
	}
	return nil
}

// commit scatters a verify's accepted recurrent states and convolution windows into the live ones over every delta
// net (update_mamba_state_after_mtp_verify, hybrid_linear_attn_backend.py:1505@v0.5.22).
func (q *qwen35Forward) commit(last int, stack []string, kinds map[string]*model.LayerKind) {
	var layers int
	var rec *model.Node
	for _, id := range stack {
		if n := deltaNode(kinds[id]); n != nil {
			layers, rec = layers+1, n
		}
	}
	if rec != nil {
		c := q.entry(last, plan.RoleMamba2Commit, rowRecurrent, plan.PrimitiveShape{Experts: layers, Heads: rec.NumHeads / q.attnTP, HeadDim: gdnHeadDim, M: gdnHeadDim,
			N: rec.IntermediateSize / q.attnTP, K: rec.ConvKernel, Dtype: q.state}, false)
		switch {
		case q.replays && q.state == plan.DtypeFP32:
			c.Shape.Window = commitFoldsRecord
		case q.replays: // folded at every commit, one launch over the layers
		case q.rel.IndexedStateCommit:
			c.Shape.Window = commitIndexed
		}
	}
}

// drafter is one pass of Qwen3_5ForCausalLMMTP.forward (models/qwen3_5_mtp.py:165-226@v0.5.22): the shared embedding,
// the Gemma norms of the embedding and of the target's hidden state, their concatenation, the replicated fc, the
// speculator's layers with their final norm and the shared head, and the greedy draft.
func (q *qwen35Forward) drafter(stack []string, kinds map[string]*model.LayerKind) error {
	if len(stack) == 0 {
		return fmt.Errorf("layer 6 (engine lowering): Qwen3.5's speculator states no layers")
	}
	q.entry(0, plan.RoleEmbedding, rowTritonGat, plan.PrimitiveShape{N: q.H}, !q.dp)
	for range 2 {
		q.stream(0, rowJIT, q.H, q.H*bf16Bytes, q.H*bf16Bytes, normOps, 0)
	}
	q.stream(0, rowAt, 2*q.H, 2*q.H*bf16Bytes, 2*q.H*bf16Bytes, 1, 0)
	q.entry(0, plan.RoleLinear, rowCublas, plan.PrimitiveShape{N: q.H, K: 2 * q.H, Format: bf16Format}, false)
	if err := q.layers(stack, kinds); err != nil {
		return err
	}
	q.entry(len(stack)-1, plan.RoleGreedySampler, rowJIT, plan.PrimitiveShape{N: q.V}, false)
	return nil
}

// layer is one decoder layer: the previous layer's all-reduce with the input norm, the mixer, its all-reduce with
// the second norm, and the experts beside the shared expert.
func (q *qwen35Forward) layer(i int, kind *model.LayerKind) error {
	q.entry(i, plan.RoleAllReduceNorm, q.arRow, plan.PrimitiveShape{N: q.H}, i > 0 && !q.dp)
	var err error
	if rec := nodeOf(kind, model.Op("RecurrentUpdate"), ""); rec != nil {
		err = q.deltaNet(i, kind, rec)
	} else {
		err = q.attention(i, kind)
	}
	if err != nil {
		return err
	}
	q.entry(i, plan.RoleAllReduceNorm, q.arRow, plan.PrimitiveShape{N: q.H}, !q.dp)
	if !q.dp {
		return q.experts(i, kind)
	}
	q.entry(i, plan.RoleDPGather, rowJITAR, plan.PrimitiveShape{N: q.H, K: customARMaxBytes}, true)
	if err := q.experts(i, kind); err != nil {
		return err
	}
	q.entry(i, plan.RoleDPScatter, rowJITAR, plan.PrimitiveShape{N: q.H, K: customARMaxBytes}, true)
	return nil
}

// deltaNet is Qwen3_5GatedDeltaNet.forward (Q35:487-556): the two input projections, the fused split, reshape and
// concatenation of their outputs, the recurrent core, the gated RMSNorm (fused_norm_gate) and the output projection.
func (q *qwen35Forward) deltaNet(i int, kind *model.LayerKind, rec *model.Node) error {
	gemm := func(role string) *model.Node { return nodeOf(kind, model.Op("GEMM"), role) }
	qkvz, ba, out := gemm("recurrent_in_proj_qkvz"), gemm("recurrent_in_proj_ba"), gemm("mixer_out")
	if qkvz == nil || ba == nil || out == nil || rec.RecurrentKind != model.RecurrentGDN || rec.NumHeads%q.attnTP != 0 {
		return fmt.Errorf("layer 6 (engine lowering): Qwen3.5 layer kind %q is not a gated delta net with its projections over %d ranks", kind.ID, q.attnTP)
	}
	d := gdnHeadDim
	hv, hk := rec.NumHeads/q.attnTP, (qkvz.N/d-2*rec.NumHeads)/2/q.attnTP
	if hk <= 0 || (2*hk+hv)*d*q.attnTP != rec.IntermediateSize {
		return fmt.Errorf("layer 6 (engine lowering): Qwen3.5 layer kind %q: %d key and %d value heads a rank for %d channels", kind.ID, hk, hv, rec.IntermediateSize)
	}
	inputs := []*model.Node{qkvz, ba}
	if q.rel.SplitDeltaNet {
		part := func(of *model.Node, n int) *model.Node { c := *of; c.N = n; return &c }
		z := rec.NumHeads * d
		inputs = []*model.Node{part(qkvz, qkvz.N-z), part(qkvz, z), part(ba, ba.N/2), part(ba, ba.N/2)}
	}
	for _, in := range inputs {
		if _, err := q.linear(i, plan.RoleLinear, in, q.attnTP, 1); err != nil {
			return err
		}
	}
	if !q.rel.SplitDeltaNet && q.kernels&fusedProjection == 0 {
		w := (qkvz.N + ba.N) / q.attnTP
		q.stream(i, rowTritonEW, w, w*bf16Bytes, w*bf16Bytes, 1, 0)
	}
	core := q.entry(i, plan.RoleGDNCore, rowRecurrent, plan.PrimitiveShape{Heads: hv, KVHeads: hk, HeadDim: d, N: (2*hk + hv) * d, K: rec.ConvKernel, M: q.kernels, Dtype: q.state}, false)
	if q.tracks {
		core.Shape.Window = trackEach
	}
	q.entry(i, plan.RoleGDNStream, rowRecurrent, plan.PrimitiveShape{N: hv * d, K: hv * d * 2 * bf16Bytes, M: hv * d * bf16Bytes, Heads: gatedNormOps, KVHeads: perSFUTenth}, false)
	_, err := q.linear(i, plan.RoleLinear, out, 1, q.attnTP)
	return err
}

// deltaNetKernels are the kernels the linear-attention flags give a delta net's core, or why they are not lowered:
// resolve_linear_attn_backends (linear/utils.py@v0.5.19) reads a mode's own flag, then --linear-attn-backend; a prefill
// with neither defaults to FlashInfer in the domain flashinfer_gdn_prefill_default checks (linear/gdn_backend.py:76-120),
// and a verify with neither follows the decode.
func deltaNetKernels(a *config.ServerArgs, major int, state plan.Dtype, rel config.Release) (int, string) {
	const triton, flashinfer = "triton", "flashinfer"
	or := func(flag *string, otherwise string) string {
		if flag != nil {
			return *flag
		}
		return otherwise
	}
	byDefault := a.LinearAttnBackend
	if c := a.ChunkedPrefillSize; byDefault == triton && !rel.NoFlashInferPrefill && !a.EnableDynamicChunking &&
		!a.EnableDeterministicInference && !a.EnablePageMajorKvLayout && c != nil && *c >= 1 &&
		(major == 10 && *c <= 8192 && state == plan.DtypeBF16 ||
			major == 9 && *c <= 32768 && state == plan.DtypeFP32 && !rel.NoHopperFlashInferPrefill) {
		byDefault = flashinfer
	}
	decode, prefill := or(a.LinearAttnDecodeBackend, a.LinearAttnBackend), or(a.LinearAttnPrefillBackend, byDefault)
	verify := triton
	if decode == flashinfer {
		verify = flashinfer
	}
	verify = or(a.LinearAttnVerifyBackend, verify)
	if major == 10 && rel.NoBlackwellFlashInferVerify {
		verify = triton
	}
	kernels := prefillTriton
	for _, m := range []struct {
		mode, backend string
		bit           int
	}{{"decode", decode, decodeFlashInfer}, {"prefill", prefill, prefillFlashInfer}, {"verify", verify, verifyFlashInfer}} {
		switch {
		case m.backend == triton:
		case m.backend != flashinfer:
			return 0, fmt.Sprintf("with a linear attention %s backend of %s", m.mode, m.backend)
		case major != 10 && m.bit != prefillFlashInfer && state == plan.DtypeBF16:
			return 0, fmt.Sprintf("with a linear attention %s backend of flashinfer on a bf16 state on compute capability %d", m.mode, major)
		case major == 10 && state != plan.DtypeBF16:
			return 0, fmt.Sprintf("with a linear attention %s backend of flashinfer on an fp32 state", m.mode)
		default:
			kernels |= m.bit
		}
	}
	if !rel.SplitDeltaNet && !rel.SplitDecodeConv {
		kernels |= fusedProjection
	}
	return kernels, ""
}

// attention is Qwen3_5AttentionDecoderLayer.self_attention (Q35:888-975): the projection of query, gate, key and value,
// the Gemma RMSNorms over the query and key heads and the rotary embedding, the cache write, the generated attention,
// the sigmoid output gate and the output projection.
func (q *qwen35Forward) attention(i int, kind *model.LayerKind) error {
	att, qkv, o := nodeOf(kind, model.Op("Attention"), ""), nodeOf(kind, model.Op("GEMM"), "qkv_proj"), nodeOf(kind, model.Op("GEMM"), "o_proj")
	if att == nil || qkv == nil || o == nil || att.NumQHeads%q.attnTP != 0 || qkv.N != 2*(att.NumQHeads+att.NumKVHeads)*att.HeadDim {
		return fmt.Errorf("layer 6 (engine lowering): Qwen3.5 layer kind %q is not gated attention with its projections over %d ranks", kind.ID, q.attnTP)
	}
	d, hq, hkv := att.HeadDim, att.NumQHeads/q.attnTP, max(att.NumKVHeads/q.attnTP, 1)
	whole := *qkv
	whole.N = 2 * (hq + hkv) * d // the key and value heads are replicated where there are fewer than ranks
	if _, err := q.linear(i, plan.RoleLinear, &whole, 1, 1); err != nil {
		return err
	}
	if q.rel.SplitQueryKeyNorm {
		for _, h := range [2]int{hq, hkv} {
			q.stream(i, rowJIT, h*d, h*d*bf16Bytes, h*d*bf16Bytes, normOps, 0)
		}
		q.stream(i, rowTritonEW, (hq+hkv)*d, (hq+hkv)*d*bf16Bytes+d*fp32Bytes, (hq+hkv)*d*bf16Bytes, streamOps, 0)
	} else {
		q.stream(i, rowTritonEW, (2*hq+hkv)*d, (2*hq+hkv)*d*bf16Bytes+d*fp32Bytes, (2*hq+hkv)*d*bf16Bytes, normOps+streamOps, 0) // the gate's half passes through
	}
	kv := 2 * hkv * d
	q.stream(i, rowJIT, kv, kv*bf16Bytes, kv*q.cache.Bits()/8, 1, 0)
	call := q.entry(i, plan.RoleAttention, q.attentionRow, plan.PrimitiveShape{Heads: hq, KVHeads: hkv, HeadDim: d, Dtype: q.cache}, false)
	if q.rel.SlowMaskedVerify && q.attentionRow == rowFIAttention && q.cache == plan.DtypeFP8 {
		call.Shape.M = maskedVerify
	}
	if q.rel.SplitDeltaNet {
		q.stream(i, rowAt, hq*d, hq*d*bf16Bytes, hq*d*bf16Bytes, 1, 0) // the query's and the gate's halves, reshaped
		q.stream(i, rowAt, hq*d, hq*d*bf16Bytes, hq*d*bf16Bytes, 1, 0)
		q.stream(i, rowAt, hq*d, hq*d*bf16Bytes, hq*d*bf16Bytes, 1, sigmoidPerElem)
		q.stream(i, rowAt, hq*d, hq*d*2*bf16Bytes, hq*d*bf16Bytes, 1, 0)
	} else {
		q.stream(i, rowTritonEW, hq*d, hq*d*2*bf16Bytes, hq*d*bf16Bytes, streamOps, sigmoidPerElem)
	}
	_, err := q.linear(i, plan.RoleLinear, o, 1, q.attnTP)
	return err
}

// experts is Qwen2MoeSparseMoeBlock.forward (Q2M:532-591): in the decode graph the shared expert runs on the main
// stream beside the router and the routed experts on the auxiliary one (forward_normal_dual_stream), and
// fused_gate_sigmoid_mul_add joins them; an eager prefill runs them in turn.
func (q *qwen35Forward) experts(i int, kind *model.LayerKind) error {
	gemm := func(role string) *model.Node { return nodeOf(kind, model.Op("GEMM"), role) }
	ex, router, up, down := nodeOf(kind, model.Op("GroupedGEMM"), "experts"), gemm("router"), gemm("shared_gate_up"), gemm("shared_down")
	if ex == nil || router == nil || up == nil || down == nil || ex.TopK <= 0 || ex.N%q.tp != 0 || up.N%(2*q.tp) != 0 {
		return fmt.Errorf("layer 6 (engine lowering): Qwen3.5 layer kind %q is not routed experts beside a shared expert over %d ranks", kind.ID, q.tp)
	}
	var format units.QuantFormat
	switch q.dtype(ex) {
	case "nvfp4":
		format = nvfp4Format
	case model.DTypeBF16:
		format = bf16Format
	case model.DTypeFP8:
		format = fp8Block128
	default:
		return &NotLowered{Name: "Qwen3.5's routed experts over " + string(q.dtype(ex)) + " weights on the layered core", Issue: issueLower}
	}
	first, err := q.linear(i, plan.RoleLinear, up, q.tp, 1)
	if err != nil {
		return err
	}
	first.Join = true
	inter := up.N / 2 / q.tp
	q.stream(i, rowJIT, inter, 2*inter*bf16Bytes, inter*bf16Bytes, streamOps, sigmoidPerElem)
	if _, err := q.linear(i, plan.RoleLinear, down, 1, q.tp); err != nil {
		return err
	}
	aux := func(l *plan.LoweredLayer) { l.Stream, l.StreamMaxTokens = 1, q.decodeMax }
	gate, err := q.linear(i, plan.RoleRouter, router, 1, 1)
	if err != nil {
		return err
	}
	aux(gate)
	sequence := q.aligned
	if q.summed && q.expertsRow == rowTritonMoE {
		sequence += summedInDown
	}
	aux(q.entry(i, plan.RoleExperts, q.expertsRow, plan.PrimitiveShape{M: ex.TopK, N: ex.N * q.ep / q.tp, K: q.H, Heads: q.mode, HeadDim: sequence, KVHeads: q.ep, Experts: ex.Experts, Spread: ex.SpreadMilli(), Format: format}, false))
	q.stream(i, rowTritonEW, q.H, q.H*4*bf16Bytes, q.H*bf16Bytes, streamOps, 0).Join = true
	return nil
}
