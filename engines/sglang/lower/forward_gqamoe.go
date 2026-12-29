// Original to blis-sglang. EXPERIMENTAL (substrate/registry/experiments/invariance/DESIGN_R4.md §2, Layer 6).
// The forwards of gpt-oss and MiniMax-M2 as SGLang v1.0.0+c4af57ff93f3 runs them, layer by layer: grouped-query attention
// over a bf16 cache, then routed experts with no shared expert. GO is models/gpt_oss.py, M2 models/minimax_m2.py, E3
// models/llama_eagle3.py, MX layers/quantization/mxfp4.py, FIC moe_runner/flashinfer_cutlass.py and FIT
// moe_runner/flashinfer_trtllm.py, all at that commit.

package lower

import (
	"fmt"
	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan/shapeflag"

	blissglang "github.com/inference-sim/inference-sim/engines/sglang"
	"github.com/inference-sim/inference-sim/engines/sglang/config"
	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/contracts/spec/hardware"
	"github.com/inference-sim/inference-sim/substrate/contracts/spec/model"
	"github.com/inference-sim/inference-sim/substrate/contracts/units"
)

// gqaMoEArchs are the lowered architectures.
var gqaMoEArchs = map[string]bool{archGptOss: true, archMiniMaxM2: true}

const (
	archGptOss, archMiniMaxM2 = "GptOssForCausalLM", "MiniMaxM2ForCausalLM"

	cutlassPad   = 128 // MX:476-477, 492: FlashInfer's MXFP4 experts take widths padded to 128
	fp8BlockEdge = 128 // the rows a block-FP8 scale covers: a rank's expert rows must be a multiple (layers/quantization/fp8.py:1787-1800@c4af57ff)
	sumSquareOps = 2   // square and accumulate per element
	rmsApplyOps  = 3   // scale, weight and convert per element
	// the sums are padded to a multiple of 16 bytes, so that SGLang's own all-reduce takes them (M2:213-218)
	sumsPadTokens = 16 / qkNormSumsBytesPerToken
	siluOps       = 2 // the drafter's gated activation per output element, beside one exponential
)

// gqaMoEForward is one of these forwards being stated.
type gqaMoEForward struct {
	deepseekForward
	arch string
	V    int
	sm90 bool
	// headNorm is whether each query and key head is normed before its rotation (apply_qk_norm, models/utils.py:622-681): one
	// kernel in place over both
	headNorm bool
}

// lowerGQAMoE states the forward of a pool that serves gpt-oss (MXFP4 experts, tensor parallel, with or without its EAGLE3
// drafter) or MiniMax-M2 (block-FP8 weights, the experts split over the ranks, with or without attention data parallelism).
// The decode runs in a full graph and the prefill eager or in graph pieces.
func lowerGQAMoE(p *plan.PoolPlan, a *config.ServerArgs, g, draft *model.Graph, chip *hardware.Chip, rel config.Release) error {
	arch, tp, par := g.Global.Architecture, a.TpSize, ParallelOf(a)
	refuse := func(format string, args ...any) error {
		return &NotLowered{Name: "the layered forward of " + arch + " " + fmt.Sprintf(format, args...), Issue: issueLower}
	}
	is := func(s *string, v string) bool { return s != nil && *s == v }
	major, _ := chip.CapabilityMajor()
	dp, gptOss := par.AttnDPEnabled, arch == archGptOss
	runner, stored := map[bool]string{true: "flashinfer_mxfp4", false: "triton"}[gptOss], map[bool]model.DType{true: model.DTypeBF16, false: model.DTypeFP8}[gptOss]
	switch {
	case major != 10 && major != 9:
		return refuse("on compute capability %d", major)
	case dp && (gptOss || par.AttnTPSize != 1 || par.NumDPRanks != tp || a.MoeDenseTpSize != nil):
		return refuse("under attention data parallelism of %d ranks at attention tp %d", par.NumDPRanks, par.AttnTPSize)
	case a.PpSize > 1 || a.AttnCpSize > 1 || !dp && par.AttnTPSize != tp || a.EpSize > 1 && (gptOss || a.EpSize != tp):
		return refuse("beyond tensor parallelism (pp %d, cp %d, ep %d, attention dp %t)", a.PpSize, a.AttnCpSize, a.EpSize, dp)
	case a.SpeculativeAlgorithm != nil && !eagle3Chain(a, draft, p):
		return refuse("under speculative decoding %s (a chain of an EAGLE3 Llama drafter in a checkpoint of its own is lowered)", *a.SpeculativeAlgorithm)
	case a.SpeculativeAlgorithm != nil && dp:
		return refuse("with a drafter under attention data parallelism")
	case !is(a.AttentionBackend, map[int]string{9: "fa3", 10: "trtllm_mha"}[major]) || kvFP8[a.KvCacheDtype]:
		return refuse("on an attention backend other than the device's own over a bf16 cache")
	case a.MoeRunnerBackend != runner && (gptOss || a.MoeRunnerBackend != "auto") || a2aBackend(a) != "none":
		return refuse("with moe_runner_backend %s, a2a %s", a.MoeRunnerBackend, a2aBackend(a))
	case g.Global.WeightDType != stored:
		return refuse("over weights stored as %s", g.Global.WeightDType)
	case p.Graphs.Decode != plan.LaunchGraph || p.Graphs.Other == plan.LaunchGraph:
		return refuse("with decode graphs %s and prefill graphs %s", p.Graphs.Decode, p.Graphs.Other)
	}
	sm := map[int]string{9: "sm_90a", 10: "sm_100a"}[major]
	f := gqaMoEForward{arch: arch, V: g.Global.VocabSize, sm90: major == 9}
	f.deepseekForward = deepseekForward{into: &p.Forward, p: p, tp: tp, attnTP: par.AttnTPSize, dp: dp, ep: max(a.EpSize, 1), headTP: tp, fp8Row: rowDeepGEMM,
		stored: stored, H: g.Global.HiddenSize, arRow: rowJITAR, cache: plan.DtypeBF16, rel: rel, expertsRow: rowTritonMoE, mode: shapeflag.ScoringSigmoidBias, aligned: shapeflag.AlwaysAlignedUntuned, attentionRow: rowTRTAttention}
	if dp && a.EnableDpLmHead {
		f.headTP = 1
	}
	if f.sm90 {
		f.attentionRow = rowFA3GQA
	}
	if gptOss {
		f.expertsRow, f.mode, f.aligned = rowTRTExperts, shapeflag.QuantizedApart, shapeflag.ActFP8Group
		if f.sm90 {
			f.expertsRow, f.mode, f.aligned = rowFICutlass, 0, shapeflag.ActivationClampedGLU
		}
	}
	if b := a.FlashinferAllreduceFusionBackend; b != nil && *b == "auto" && tp > 1 {
		f.arRow = rowARFusion
	}
	list := []forwardRow{}
	switch a.Fp8GemmRunnerBackend {
	case "flashinfer_trtllm":
		f.fp8Row = rowTRTLinear
	case "cutlass":
		f.fp8Row = rowBlockwise
		list = append(list, rowTritonMM)
	}
	f.row = func(r forwardRow) plan.KernelImpl {
		k, err := blissglang.LayeredImplementation(string(r.prim), r.lib, r.variant, sm)
		if err != nil && f.err == nil {
			f.err = err
		}
		if rel.SerialDeepGEMM && r == rowDeepGEMM {
			k = serialDeepGEMM(k)
		}
		if rel.WideDeepGEMM && !f.sm90 && r == rowDeepGEMM {
			k = wideDeepGEMM(k)
		}
		return k
	}
	kinds := map[string]*model.LayerKind{}
	for i := range g.LayerKinds {
		kinds[g.LayerKinds[i].ID] = &g.LayerKinds[i]
	}
	stack := g.Stack.Expand()
	f.entry(0, plan.RoleEmbedding, rowTritonGat, plan.PrimitiveShape{N: f.H}, !dp)
	for i, id := range stack {
		if kinds[id] == nil {
			return fmt.Errorf("layer 6 (engine lowering): layer %d's kind %q is not in the graph", i, id)
		}
		if err := f.block(i, kinds[id]); err != nil {
			return err
		}
	}
	last := len(stack) - 1
	f.head(last, f.V)
	if p.Drafts.Chain > 0 {
		if err := f.context(draft, last); err != nil {
			return err
		}
	}
	f.entry(last, plan.RoleGreedySampler, rowJIT, plan.PrimitiveShape{N: f.V}, false).Eager = true
	f.entry(last, plan.RolePrepareInputs, rowTritonEW, plan.PrimitiveShape{}, false).Eager = true
	p.Forward = append(p.Forward, plan.LoweredLayer{Layer: last, Role: plan.RoleHost, Eager: true,
		KernelImpl: plan.KernelImpl{Library: "sglang", Version: blissglang.Upstream.Version, Variant: "engine-host", Arch: sm,
			CodeHash: blissglang.Upstream.Commit, Toolkit: "cpython"}})
	if p.Drafts.Chain > 0 {
		f.into = &p.DraftLayers
		if err := f.eagle3(draft); err != nil {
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

// stream is a streaming kernel over n elements a token, rd bytes read and wr written.
func (f *gqaMoEForward) stream(i int, r forwardRow, n, rd, wr, ops, sfu int) {
	f.entry(i, plan.RoleTokenStream, r, plan.PrimitiveShape{N: n, K: rd, M: wr, Heads: ops, KVHeads: sfu}, false)
}

// attention is a layer's (GO:470-508, M2:733-812): the fused projection, MiniMax's norm of the queries and keys over their
// whole width, the rotary embedding, the cache write, the attention, the gate of its heads where the model has one (headGate) and the output projection. The cache write is a launch of
// its own: the one fused with the rotary embedding refuses a pool with a sliding window (models/utils.py:311-333), and MiniMax
// does not ask for it. in is the projection's input width, width the output projection's.
func (f *gqaMoEForward) attention(i int, kind *model.LayerKind, in, width int) error {
	att, qkv, o := nodeOf(kind, model.Op("Attention"), ""), nodeOf(kind, model.Op("GEMM"), "qkv_proj"), nodeOf(kind, model.Op("GEMM"), "o_proj")
	tp := f.attnTP
	if att == nil || qkv == nil || o == nil || att.HeadDim <= 0 || att.NumQHeads%tp != 0 || att.NumKVHeads%tp != 0 && tp%max(att.NumKVHeads, 1) != 0 ||
		qkv.N != (att.NumQHeads+2*att.NumKVHeads)*att.HeadDim || qkv.K != in {
		return fmt.Errorf("layer 6 (engine lowering): layer kind %q is not grouped-query attention with its projections over %d ranks", kind.ID, tp)
	}
	d, hq, hk := att.HeadDim, att.NumQHeads/tp, max(att.NumKVHeads/tp, 1)
	r, format, err := f.linear(qkv)
	if err != nil {
		return err
	}
	f.entry(i, plan.RoleLinear, r, plan.PrimitiveShape{N: (hq + 2*hk) * d, K: in, Format: format}, false)
	if nodeOf(kind, model.OpElementwise, roleQKNormWhole) != nil {
		// MiniMaxM2QKRMSNorm._forward_naive (M2:461-474): the sums of squares, their all-reduce over the attention's ranks and
		// the scaling. SGLANG_USE_FUSED_PARALLEL_QKNORM is off, as no recorded server sets it.
		w := (hq + hk) * d
		f.stream(i, rowTritonEW, w, w*bf16Bytes, qkNormSumsBytesPerToken, sumSquareOps, 0)
		if tp > 1 {
			f.entry(i, plan.RoleAllReduce, rowJITAR, plan.PrimitiveShape{N: qkNormSumsBytesPerToken / bf16Bytes, Window: sumsPadTokens}, true)
		}
		f.stream(i, rowTritonEW, w, 2*w*bf16Bytes+qkNormSumsBytesPerToken, w*bf16Bytes, rmsApplyOps, 0)
	}
	if w := (hq + hk) * d; f.headNorm {
		f.stream(i, rowJIT, w, w*bf16Bytes, w*bf16Bytes, normOps, 0)
	}
	f.entry(i, plan.RoleRotary, rowTritonEW, plan.PrimitiveShape{Heads: hq, KVHeads: hk, HeadDim: d}, false) // jit_kernel's rope
	kv := 2 * hk * d * bf16Bytes
	f.stream(i, rowJIT, 2*hk*d, kv, kv, 1, 0)
	f.entry(i, plan.RoleAttention, f.attentionRow, plan.PrimitiveShape{Heads: hq, KVHeads: hk, HeadDim: d, Window: att.Window, Dtype: f.cache}, false)
	if gate := nodeOf(kind, model.Op("GEMM"), "g_proj"); gate != nil {
		if err := f.headGate(i, gate, hq, d); err != nil {
			return err
		}
	}
	if r, format, err = f.linear(o); err != nil {
		return err
	}
	f.entry(i, plan.RoleLinear, r, plan.PrimitiveShape{N: width, K: hq * d, Format: format}, false)
	return nil
}

// block is a decoder layer: the attention, then the router and the experts, between the two all-reduces with their norms, or,
// under attention data parallelism, with the experts over the ranks' gathered tokens.
func (f *gqaMoEForward) block(i int, kind *model.LayerKind) error {
	f.join(i, false)
	if err := f.attention(i, kind, f.H, f.H); err != nil {
		return err
	}
	f.join(i, true)
	if f.dp {
		f.entry(i, plan.RoleDPGather, rowJITAR, plan.PrimitiveShape{N: f.H, K: customARMaxBytes}, true)
		defer f.entry(i, plan.RoleDPScatter, rowJITAR, plan.PrimitiveShape{N: f.H, K: customARMaxBytes}, true)
	}
	router, ex := nodeOf(kind, model.Op("GEMM"), "router"), nodeOf(kind, model.Op("GroupedGEMM"), "experts")
	if router == nil || ex == nil || ex.TopK <= 0 || ex.N%f.tp != 0 {
		return fmt.Errorf("layer 6 (engine lowering): layer kind %q lacks its router or experts, or does not shard over %d ranks", kind.ID, f.tp)
	}
	s := plan.PrimitiveShape{M: ex.TopK, N: ex.N * f.ep / f.tp, K: f.H, Heads: f.mode, HeadDim: f.aligned, KVHeads: f.ep, Experts: ex.Experts, Spread: ex.SpreadMilli(), SpreadGrowth: ex.GrowthMilli(), Format: fp8Block128}
	if f.arch == archMiniMaxM2 {
		if s.N%fp8BlockEdge != 0 {
			return fmt.Errorf("layer 6 (engine lowering): layer kind %q: a rank's %d expert rows are no whole number of the checkpoint's scale blocks, which SGLang refuses; serve with --ep %d", kind.ID, s.N, f.tp)
		}
		// the gate's weight and input are fp32 (M2:572-579, 607)
		f.entry(i, plan.RoleGateFP32, rowCublas, plan.PrimitiveShape{N: router.N, K: f.H, Heads: shapeflag.AboveLinearTF32, Format: units.QuantFormat{PayloadBits: 32}}, false)
		f.entry(i, plan.RoleExperts, f.expertsRow, s, false)
		return nil
	}
	// gpt-oss: FlashInfer's experts take the hidden width and each rank's intermediate one padded to 128, so SGLang pads the
	// input, on compute capability 10 while quantizing it to MXFP8 (MX:78-122), and trims the output (FIC:508-519, 617-618).
	hidden := padTo(f.H, cutlassPad)
	s.N, s.K, s.Format = padTo(s.N, cutlassPad), hidden, mxfp4Format
	f.entry(i, plan.RoleRouter, rowCublas, plan.PrimitiveShape{N: router.N, K: f.H, Format: bf16Format}, false)
	if f.sm90 {
		f.stream(i, rowAt, hidden, f.H*bf16Bytes, hidden*bf16Bytes, 1, 0)
	} else {
		f.stream(i, rowJIT, hidden, f.H*bf16Bytes, hidden+hidden/32, normOps, 0)
	}
	f.entry(i, plan.RoleExperts, f.expertsRow, s, false)
	f.stream(i, rowAt, f.H, f.H*bf16Bytes, f.H*bf16Bytes, 1, 0)
	return nil
}

// padTo is the smallest multiple of m not below n.
func padTo(n, m int) int { return (n + m - 1) / m * m }

// eagle3Chain is whether the pool drafts a chain with an EAGLE3 Llama head in a checkpoint of its own.
func eagle3Chain(a *config.ServerArgs, draft *model.Graph, p *plan.PoolPlan) bool {
	return *a.SpeculativeAlgorithm == "EAGLE3" && draft != nil && draft.Global.Architecture == "LlamaForCausalLMEagle3" && draft.Speculator != nil &&
		draft.Speculator.ContextStack != nil && a.SpeculativeNumSteps != nil && a.SpeculativeNumDraftTokens != nil &&
		*a.SpeculativeNumDraftTokens == *a.SpeculativeNumSteps+1 && p.Drafts.Chain == *a.SpeculativeNumSteps
}

// context is the drafter's projection of the target's captured hidden states to one (E3 LlamaModel.forward: the first pass
// alone runs it, since a later one receives a hidden state of the drafter's own width). It is stated at the end of the
// target's forward, which runs once a step over the rows the first pass reads.
func (f *gqaMoEForward) context(draft *model.Graph, last int) error {
	kinds := draft.Speculator.ContextStack.Expand()
	for _, id := range kinds {
		for k := range draft.LayerKinds {
			for _, n := range draft.LayerKinds[k].Nodes {
				if draft.LayerKinds[k].ID != id {
					continue
				}
				if n.Op != model.Op("GEMM") {
					return fmt.Errorf("layer 6 (engine lowering): the drafter's context node %s is not lowered", n.Op)
				}
				f.entry(last, plan.RoleLinear, rowCublas, plan.PrimitiveShape{N: n.N, K: n.K, Format: bf16Format}, false).Eager = true
			}
		}
	}
	return nil
}

// eagle3 is one pass of the drafter (E3 LlamaForCausalLMEagle3) in bf16: the embedding, the norms of the embedding and of the
// hidden state and their concatenation, the Llama layer, the norm, the head over the drafter's own vocabulary, and the token.
func (f *gqaMoEForward) eagle3(draft *model.Graph) error {
	ids, vocab := draft.Speculator.Stack.Expand(), 0
	for _, n := range draft.Speculator.Head {
		if n.Op == model.Op("GEMM") {
			vocab = n.N
		}
	}
	H := draft.Global.HiddenSize
	if H != f.H || draft.Global.WeightDType != model.DTypeBF16 || len(ids) != 1 || vocab <= 0 || vocab%f.tp != 0 {
		return fmt.Errorf("layer 6 (engine lowering): the drafter is not one bf16 layer at the target's width with its head over %d ranks", f.tp)
	}
	f.stored = model.DTypeBF16
	f.entry(0, plan.RoleEmbedding, rowTritonGat, plan.PrimitiveShape{N: H}, true)
	f.stream(0, rowJIT, H, H*bf16Bytes, H*bf16Bytes, normOps, 0)
	f.stream(0, rowJIT, H, H*bf16Bytes, H*bf16Bytes, normOps, 0)
	f.stream(0, rowAt, 2*H, 2*H*bf16Bytes, 2*H*bf16Bytes, 1, 0)
	for k := range draft.LayerKinds {
		kind := &draft.LayerKinds[k]
		if kind.ID != ids[0] {
			continue
		}
		up, down := nodeOf(kind, model.Op("GEMM"), "mlp_gate_up"), nodeOf(kind, model.Op("GEMM"), "mlp_down")
		if up == nil || down == nil || up.N%(2*f.tp) != 0 {
			return fmt.Errorf("layer 6 (engine lowering): the drafter's layer kind %q lacks its gated MLP, or does not shard over %d ranks", kind.ID, f.tp)
		}
		if err := f.attention(0, kind, 2*H, H); err != nil {
			return err
		}
		f.join(0, true)
		w := up.N / 2 / f.tp
		f.entry(0, plan.RoleLinear, rowCublas, plan.PrimitiveShape{N: 2 * w, K: H, Format: bf16Format}, false)
		f.stream(0, rowJIT, w, 2*w*bf16Bytes, w*bf16Bytes, siluOps, 1)
		f.entry(0, plan.RoleLinear, rowCublas, plan.PrimitiveShape{N: H, K: w, Format: bf16Format}, false)
	}
	f.head(0, vocab)
	f.entry(0, plan.RoleGreedySampler, rowJIT, plan.PrimitiveShape{N: vocab}, false)
	return nil
}
