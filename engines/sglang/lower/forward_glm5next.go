// Original to blis-sglang. EXPERIMENTAL (substrate/registry/experiments/invariance/DESIGN_R4.md §2, Layer 6).
// GLM-5.3-Flash's forward on the layered core, on compute capabilities 9 and 10, by code analysis of SGLang v0.5.22
// (python/sglang/srt/models/glm5_next.py, G5N below; models/glm5_next_nextn.py and glm4_moe_nextn.py for the drafter;
// kernels/ops/layernorm/mhc.py; layers/attention/dsa/dsa_indexer_kpool.py; layers/attention/linear/kda_backend.py).

package lower

import (
	"fmt"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/contracts/spec/hardware"
	"github.com/inference-sim/inference-sim/substrate/contracts/spec/model"

	blissglang "github.com/inference-sim/inference-sim/engines/sglang"
	"github.com/inference-sim/inference-sim/engines/sglang/config"
)

// rowTileLang is the hyper-connections' TileLang kernels (kernels/ops/layernorm/mhc.py).
var rowTileLang = forwardRow{plan.PrimElementwise, "sglang", "mhc.tilelang[jit]"}

var glm5NextArchs = map[string]bool{"Glm5NextForConditionalGeneration": true}

const (
	sinkhornIters = 20 // hc_sinkhorn_iters (configs/glm5_next.py)
	firstBlock    = 1  // op/forward/csa hyperConn's Heads: no sub-block before it to post
	separateMix   = 2  // its Heads: hc_post and hc_pre launch apart on NVIDIA GPUs (hc_ffn_post_pre fuses them on AMD's alone)
	normFused     = 1  // its Window: the RMSNorm runs inside the pre-norm kernel (mhc_pre_big_fuse_with_norm)
)

// lowerGlm5Next states the forward of a tensor-parallel pool: Kimi delta attention on its Triton kernels (kda_backend's
// default), sparse latent attention over the pooled index on FlashInfer's kernels (on TileLang's on compute capability 9), and the DeepSeek family's MLPs, between
// hyper-connection boundaries; the decode in a full graph and the prefill eager; an EAGLE chain on the checkpoint's drafter.
func lowerGlm5Next(p *plan.PoolPlan, a *config.ServerArgs, g *model.Graph, chip *hardware.Chip) error {
	arch, tp, par := g.Global.Architecture, a.TpSize, ParallelOf(a)
	refuse := func(format string, args ...any) error {
		return &NotLowered{Name: "the layered forward of " + arch + " " + fmt.Sprintf(format, args...), Issue: issueLower}
	}
	is := func(s *string, v string) bool { return s != nil && *s == v }
	major, _ := chip.CapabilityMajor()
	switch {
	case major != 10 && major != 9:
		return refuse("on compute capability %d", major)
	case a.PpSize > 1 || a.AttnCpSize > 1 || par.AttnDPEnabled || par.AttnTPSize != tp || a.EpSize > 1 && a.EpSize != tp:
		return refuse("beyond tensor parallelism (pp %d, cp %d, ep %d, attention dp %t)", a.PpSize, a.AttnCpSize, a.EpSize, par.AttnDPEnabled)
	case a.SpeculativeAlgorithm != nil && !chainDrafts(a, g, p):
		return refuse("under speculative decoding %s (the MTP drafter is lowered for an EAGLE/NEXTN chain at top-k 1 on the checkpoint's own speculator only)", *a.SpeculativeAlgorithm)
	case major == 9 && (!is(a.AttentionBackend, "dsa") || kvFP8[a.KvCacheDtype] || !is(a.DsaPrefillBackend, "tilelang") || !is(a.DsaDecodeBackend, "tilelang")):
		return refuse("on compute capability 9 with sparse attention other than TileLang's over a bf16 cache")
	case major == 10 && (!is(a.AttentionBackend, "dsa") || a.KvCacheDtype != "fp8_e4m3" || !is(a.DsaPrefillBackend, "trtllm") || !is(a.DsaDecodeBackend, "trtllm")):
		return refuse("with sparse attention other than FlashInfer's over an fp8 cache")
	case a.MoeRunnerBackend != map[int]string{9: "deep_gemm", 10: "flashinfer_trtllm"}[major] || a2aBackend(a) != "none":
		return refuse("with moe_runner_backend %s, a2a %s", a.MoeRunnerBackend, a2aBackend(a))
	case a.EnableLinearReplayssm:
		return refuse("with ReplaySSM's buffered decode")
	case p.Graphs.Decode != plan.LaunchGraph || p.Graphs.Other == plan.LaunchGraph:
		return refuse("with decode graphs %s and prefill graphs %s", p.Graphs.Decode, p.Graphs.Other)
	}
	sm, list := "sm_100a", []forwardRow{rowFP4Linear}
	if major == 9 {
		sm, list = "sm_90a", []forwardRow{rowFA3} // a prefill short enough attends whole
	}
	f := glm5NextForward{V: g.Global.VocabSize, state: plan.DtypeFP32, tracks: !a.DisableRadixCache, records: a.EnableLinearReplayssmSpec && p.Drafts.Chain > 0}
	f.deepseekForward = deepseekForward{into: &p.Forward, mode: ownTokens, expertsRow: rowTRTExperts, attentionRow: rowTRTAttention, p: p, tp: tp, attnTP: tp, ep: max(a.EpSize, 1),
		fp8Row: rowDeepGEMM, stored: g.Global.WeightDType, H: g.Global.HiddenSize, arRow: rowJITAR, cache: plan.DtypeFP8}
	if major == 9 {
		f.mode, f.expertsRow, f.attentionRow, f.cache = 0, rowGroupedDG, rowSparseTile, plan.DtypeBF16
	}
	if b := a.FlashinferAllreduceFusionBackend; b != nil && *b == "auto" && tp > 1 {
		f.arRow = rowARFusion
	}
	switch a.Fp8GemmRunnerBackend {
	case "flashinfer_trtllm":
		f.fp8Row = rowTRTLinear
	case "cutlass":
		return refuse("with fp8_gemm_runner_backend cutlass")
	}
	if n := len(p.Graphs.Buckets); n > 0 {
		f.decodeMax = p.Graphs.Buckets[n-1] * (p.Drafts.Chain + 1) // a verify brings a request's drafts and its last token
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
	stack := g.Stack.Expand()
	if err := f.target(stack, kinds); err != nil {
		return err
	}
	last := len(stack) - 1
	f.entry(last, plan.RoleGreedySampler, rowJIT, plan.PrimitiveShape{N: f.V}, false).Eager = true
	f.entry(last, plan.RolePrepareInputs, rowTritonEW, plan.PrimitiveShape{}, false).Eager = true
	p.Forward = append(p.Forward, plan.LoweredLayer{Layer: last, Role: plan.RoleHost, Eager: true,
		KernelImpl: plan.KernelImpl{Library: "sglang", Version: blissglang.Upstream.Version, Variant: "engine-host", Arch: sm,
			CodeHash: blissglang.Upstream.Commit, Toolkit: "cpython"}})
	if p.Drafts.Chain > 0 {
		f.into = &p.DraftLayers
		if err := f.drafter(g.Speculator.Stack.Expand(), kinds); err != nil {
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
	p.HostActions = hybridHostActions(a, p.Graphs.Other, len(stack)) // the same scheduler and hybrid-state metadata
	p.Launches = nil
	return f.err
}

// glm5NextForward is the DeepSeek family's layers with Kimi delta attention and hyper-connections.
type glm5NextForward struct {
	deepseekForward
	V       int
	hc      int        // hyper-connection streams
	state   plan.Dtype // the recurrent state's
	tracks  bool       // the radix cache keeps recurrent states
	records bool       // a verify records its inputs for the commit (--enable-linear-replayssm-spec)
}

// stream is a streaming kernel over n elements a token, rd bytes read and wr written.
func (f *glm5NextForward) stream(i int, r forwardRow, n, rd, wr, ops, sfu int) {
	f.entry(i, plan.RoleTokenStream, r, plan.PrimitiveShape{N: n, K: rd, M: wr, Heads: ops, KVHeads: sfu}, false)
}

// reduceMix is the all-reduce of the sub-block before (all but the first), then the hyper-connections' post-mix of its
// output, and the pre-mix with the next one's norm (Glm5NextDecoderLayer.hc_post, hc_attn_pre, hc_ffn_pre, G5N:858-945).
func (f *glm5NextForward) reduceMix(i int, second bool) {
	s := plan.PrimitiveShape{N: f.H, K: f.hc, M: sinkhornIters, Window: normFused, Heads: separateMix}
	if i == 0 && !second {
		s.Heads = firstBlock
	} else {
		f.entry(i, plan.RoleAllReduce, rowJITAR, plan.PrimitiveShape{N: f.H}, true)
	}
	f.entry(i, plan.RoleHyperConn, rowTileLang, s, false)
}

// head is the vocabulary-parallel head over the sampled rows and the logits all-gather.
func (f *glm5NextForward) head(last int) {
	f.entry(last, plan.RoleLMHead, rowCublas, plan.PrimitiveShape{N: f.V / f.tp, K: f.H, Format: bf16Format}, false)
	if f.tp > 1 {
		f.entry(last, plan.RoleLogitsGather, rowGather, plan.PrimitiveShape{N: f.V}, true)
	}
}

// target is Glm5NextModel.forward (G5N:1125-1232) with the head, and the commit of a verify's recurrent states.
func (f *glm5NextForward) target(stack []string, kinds map[string]*model.LayerKind) error {
	f.entry(0, plan.RoleEmbedding, rowTritonGat, plan.PrimitiveShape{N: f.H}, true)
	var delta int
	var rec *model.Node
	f.boundary = f.reduceMix
	for i, id := range stack {
		kind := kinds[id]
		if kind == nil {
			return fmt.Errorf("layer 6 (engine lowering): layer %d's kind %q is not in the graph", i, id)
		}
		mix := nodeOf(kind, model.Op("GEMM"), "hc_attn_fn")
		if mix == nil || mix.K%f.H != 0 || mix.N != (2+mix.K/f.H)*(mix.K/f.H) {
			return fmt.Errorf("layer 6 (engine lowering): layer kind %q lacks its hyper-connections", id)
		}
		f.hc = mix.K / f.H
		var err error
		if n := nodeOf(kind, model.Op("RecurrentUpdate"), ""); n != nil {
			delta, rec = delta+1, n
			if err = f.deltaAttention(i, kind, n); err == nil {
				err = f.mlp(i, kind)
			}
		} else {
			err = f.layer(i, kind)
		}
		if err != nil {
			return err
		}
	}
	last := len(stack) - 1
	f.boundary = nil
	f.entry(last, plan.RoleAllReduce, rowJITAR, plan.PrimitiveShape{N: f.H}, true)
	f.entry(last, plan.RoleHyperHead, rowTileLang, plan.PrimitiveShape{N: f.H, K: f.hc}, false) // the last post-mix, hc_contract
	f.stream(last, rowJIT, f.H, f.H*bf16Bytes, f.H*bf16Bytes, normOps, 0)
	f.head(last)
	if f.p.Drafts.Chain > 0 && rec != nil {
		f.entry(last, plan.RoleMamba2Commit, rowRecurrent, plan.PrimitiveShape{Experts: delta, Heads: rec.NumHeads / f.tp, HeadDim: rec.StateSize, M: rec.StateSize,
			N: 3 * rec.NumHeads * rec.StateSize / f.tp, K: rec.ConvKernel, Dtype: f.state}, false)
	}
	return nil
}

// deltaAttention is Glm5NextLinearAttention.forward (G5N:600-682): one projection fused over q, k, v, beta and the two
// low-rank gates' first factors (the latter whole on every rank), the batched product of their second factors, the
// convolution and recurrent core, the sigmoid-gated output norm and the output projection. All weights are bf16.
func (f *glm5NextForward) deltaAttention(i int, kind *model.LayerKind, rec *model.Node) error {
	gemm := func(role string) *model.Node { return nodeOf(kind, model.Op("GEMM"), role) }
	q, k, v, b, fa, fb, ga, gb, o := gemm("kda_q_proj"), gemm("kda_k_proj"), gemm("kda_v_proj"), gemm("kda_b_proj"),
		gemm("kda_f_a_proj"), gemm("kda_f_b_proj"), gemm("kda_g_a_proj"), gemm("kda_g_b_proj"), gemm("kda_o_proj")
	for _, n := range [...]*model.Node{q, k, v, b, fa, fb, ga, gb, o} {
		if n == nil || n.WeightDType != model.DTypeBF16 {
			return fmt.Errorf("layer 6 (engine lowering): layer kind %q lacks a bf16 projection of its delta attention", kind.ID)
		}
	}
	hv, d := rec.NumHeads/f.tp, rec.StateSize
	if rec.RecurrentKind != model.RecurrentKDA || rec.NumHeads%f.tp != 0 || d != gdnHeadDim || q.N != rec.NumHeads*d || k.N != q.N || v.N != q.N {
		return fmt.Errorf("layer 6 (engine lowering): layer kind %q is not Kimi delta attention of 128-wide heads over %d ranks", kind.ID, f.tp)
	}
	f.join(i, false)
	dense := func(N, K int) {
		f.entry(i, plan.RoleLinear, rowCublas, plan.PrimitiveShape{N: N, K: K, Format: bf16Format}, false)
	}
	dense((q.N+k.N+v.N+b.N)/f.tp+fa.N+ga.N, f.H)
	dense((fb.N+gb.N)/f.tp, fb.K) // the batch of two has the work of one product twice as wide
	core := f.entry(i, plan.RoleGDNCore, rowRecurrent, plan.PrimitiveShape{Heads: hv, KVHeads: hv, HeadDim: d, N: 3 * hv * d, K: rec.ConvKernel, M: prefillTriton, Dtype: f.state}, false)
	if f.records {
		core.Shape.M |= verifyRecordsInputs // and the commit replays them into every state at once
	}
	if f.tracks {
		core.Shape.Window = trackEach
	}
	f.entry(i, plan.RoleGDNStream, rowRecurrent, plan.PrimitiveShape{N: hv * d, K: hv * d * 2 * bf16Bytes, M: hv * d * bf16Bytes, Heads: gatedNormOps, KVHeads: perSFUTenth}, false)
	dense(o.N, o.K/f.tp)
	return nil
}

// drafter is one pass of the checkpoint's MTP block: the shared embedding, the norms of the embedding and of the target's
// hidden state, their concatenation and projection, a sparse latent layer with plain residuals, the norm and the shared head.
func (f *glm5NextForward) drafter(stack []string, kinds map[string]*model.LayerKind) error {
	f.entry(0, plan.RoleEmbedding, rowTritonGat, plan.PrimitiveShape{N: f.H}, true)
	for range 2 {
		f.stream(0, rowJIT, f.H, f.H*bf16Bytes, f.H*bf16Bytes, normOps, 0)
	}
	f.stream(0, rowAt, 2*f.H, 2*f.H*bf16Bytes, 2*f.H*bf16Bytes, 1, 0)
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
	f.entry(last, plan.RoleAllReduceNorm, rowJITAR, plan.PrimitiveShape{N: f.H}, true)
	f.head(last)
	f.entry(last, plan.RoleGreedySampler, rowJIT, plan.PrimitiveShape{N: f.V}, false)
	return nil
}
