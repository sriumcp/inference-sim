// Original to blis-sglang. EXPERIMENTAL (substrate/registry/experiments/invariance/DESIGN_R4.md §2, Layer 6). Muse Spark's
// forward on the layered core, on compute capability 10, by code analysis of SGLang v1.0.0+c4af57ff93f3
// (python/sglang/srt/models/muse_spark.py, MSP below; layers/muse_spark/; layers/layernorm_sp.py;
// kernels/ops/communication/muse_spark_all_gather.py, MAG).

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

var (
	museSparkArchs = map[string]bool{"MuseSparkForConditionalGeneration": true}
	fp32Format     = units.QuantFormat{PayloadBits: 32}
)

const (
	boundaryOps = 12 // the fused post-norm, gated residual and next pre-norm, per element
	fp4QuantOps = 7  // the pre-expert norm with NVFP4's scale and round, per element
)

// projectionGather is the most tokens for which a decode splits the experts' down and up projections over the ranks and
// gathers their columns (MAG gemm_ag_supported), by the ranks and the chip; larger steps run them whole on every rank.
func projectionGather(tp int, capability string) int {
	switch {
	case capability == "10.3" && (tp == 4 || tp == 8):
		return 512
	case capability == "10.0" && tp == 8:
		return 128
	}
	return 8
}

// lowerMuseSpark states the forward of a tensor-parallel pool on TRT-LLM attention and experts: the decode in a full graph
// and the prefill eager or in pieces. Under --enable-layernorm-sp with MegaMoE a prefill holds its hidden states split over
// the ranks: the norms, the router and the experts' projections run on a rank's share of the rows, and DeepGEMM's MegaMoE
// takes the experts in place of TRT-LLM's kernel and its all-reduce.
func lowerMuseSpark(p *plan.PoolPlan, a *config.ServerArgs, g, draft *model.Graph, chip *hardware.Chip, rel config.Release) error {
	arch, tp, par := g.Global.Architecture, a.TpSize, ParallelOf(a)
	refuse := func(format string, args ...any) error {
		return &NotLowered{Name: "the layered forward of " + arch + " " + fmt.Sprintf(format, args...), Issue: issueLower}
	}
	major, _ := chip.CapabilityMajor()
	mega := a.EnableMegamoeForLayernormSp != nil && *a.EnableMegamoeForLayernormSp
	switch {
	case major != 10:
		return refuse("on compute capability %d", major)
	case a.PpSize > 1 || a.AttnCpSize > 1 || par.AttnDPEnabled || par.AttnTPSize != tp || a.EpSize != tp:
		return refuse("beyond tensor parallelism with the experts split over its ranks (pp %d, cp %d, tp %d, ep %d, attention dp %t)", a.PpSize, a.AttnCpSize, tp, a.EpSize, par.AttnDPEnabled)
	case a.SpeculativeAlgorithm != nil && (*a.SpeculativeAlgorithm != "DFLASH" || draft == nil || draft.Speculator == nil):
		return refuse("under speculative decoding %s", *a.SpeculativeAlgorithm)
	case a.AttentionBackend == nil || *a.AttentionBackend != "trtllm_mha":
		return refuse("on an attention backend other than trtllm_mha")
	case a.MoeRunnerBackend != "flashinfer_trtllm" || a2aBackend(a) != "none":
		return refuse("with moe_runner_backend %s, a2a %s", a.MoeRunnerBackend, a2aBackend(a))
	case a.EnableLayernormSp && !mega:
		return refuse("with sequence-sharded layer norms over FlashInfer's all-to-all")
	case p.Graphs.Decode != plan.LaunchGraph || p.Graphs.Other == plan.LaunchGraph:
		return refuse("with decode graphs %s and prefill graphs %s", p.Graphs.Decode, p.Graphs.Other)
	}
	const sm = "sm_100a"
	mode := shapeflag.OwnTokens | shapeflag.SeparateSelection
	if a.FlashinferAutotuneSkipOps != nil { // config accepts the 4-bit experts' kernel alone
		mode |= shapeflag.Untuned
	}
	f := museSparkForward{sharded: a.EnableLayernormSp, gather: projectionGather(tp, chip.ComputeCapability)}
	f.deepseekForward = deepseekForward{into: &p.Forward, mode: mode, p: p, tp: tp, attnTP: tp, ep: tp, rel: rel, stored: g.Global.WeightDType,
		H: g.Global.HiddenSize, arRow: rowJITAR, cache: plan.DtypeBF16}
	if kvFP8[a.KvCacheDtype] {
		f.cache = plan.DtypeFP8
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
	stack, V, H := g.Stack.Expand(), g.Global.VocabSize, f.H
	last := len(stack) - 1
	f.entry(0, plan.RoleEmbedding, rowTritonGat, plan.PrimitiveShape{N: H}, true)
	f.stream(0, H, H*bf16Bytes, H*bf16Bytes, normOps) // embed_norm
	f.split(func() { f.stream(0, H, H*bf16Bytes, H*(fp32Bytes+bf16Bytes), normOps) })
	for i, id := range stack {
		if kinds[id] == nil {
			return fmt.Errorf("layer 6 (engine lowering): layer %d's kind %q is not in the graph", i, id)
		}
		if err := f.layer(i, i == last, kinds[id]); err != nil {
			return err
		}
	}
	f.split(func() { f.stream(last, H, H*fp32Bytes, H*bf16Bytes, normOps) }) // the stream's cast and the final norm
	if f.sharded {                                                           // the exit gather, before the last rows are picked
		f.entry(last, plan.RoleAllReduce, rowJITAR, plan.PrimitiveShape{N: H / tp}, true).When = plan.StepWhen{Prompt: true}
	}
	if p.Drafts.BlockQueries > 0 { // the drafter reads the layers it names, whole on every rank (sp_exit_gather)
		taps := len(draft.Speculator.AuxHiddenStateLayers)
		f.split(func() { f.stream(last, taps*H, taps*H*fp32Bytes, taps*H*bf16Bytes, 1) })
		if f.sharded {
			f.entry(last, plan.RoleAllReduce, rowJITAR, plan.PrimitiveShape{N: taps * H / tp}, true).When = plan.StepWhen{Prompt: true}
		}
	}
	f.entry(last, plan.RoleLMHead, rowCublas, plan.PrimitiveShape{N: V / tp, K: H, Format: bf16Format}, false)
	if tp > 1 {
		f.entry(last, plan.RoleLogitsGather, rowGather, plan.PrimitiveShape{N: V}, true)
	}
	f.entry(last, plan.RoleGreedySampler, rowJIT, plan.PrimitiveShape{N: V}, false).Eager = true
	f.entry(last, plan.RolePrepareInputs, rowTritonEW, plan.PrimitiveShape{}, false).Eager = true
	p.Forward = append(p.Forward, plan.LoweredLayer{Layer: last, Role: plan.RoleHost, Eager: true,
		KernelImpl: plan.KernelImpl{Library: "sglang", Version: blissglang.Upstream.Version, Variant: "engine-host", Arch: sm,
			CodeHash: blissglang.Upstream.Commit, Toolkit: "cpython"}})
	if p.Drafts.BlockQueries > 0 {
		cache := f.cache
		if d := a.SpeculativeDraftKvCacheDtype; d != nil && *d != "auto" { // else the target's
			if cache = plan.DtypeBF16; kvFP8[*d] {
				cache = plan.DtypeFP8
			}
		}
		f.into = &p.DraftLayers
		if err := f.dflash(draft, cache); err != nil {
			return err
		}
	}
	seen := map[plan.KernelImpl]bool{}
	for _, r := range auxRows {
		if k := f.row(r); f.err == nil && !seen[k] {
			seen[k] = true
			p.ForwardRows = append(p.ForwardRows, k)
		}
	}
	if p.Graphs.Other == plan.LaunchPiecewise {
		p.HostActions = hostActions(a, len(stack))
	} else {
		p.HostActions = hostActions(a, 0)
		p.HostActions.Pieces, p.HostActions.PieceGlue = 0, plan.HostCount{}
	}
	p.Launches = nil
	return f.err
}

// museSparkForward is what Muse Spark's layers share.
type museSparkForward struct {
	deepseekForward
	sharded bool // a prefill's hidden states are split over the ranks between the attentions
	gather  int  // projectionGather
}

// stream is a streaming kernel over n elements a token, rd bytes read and wr written.
func (f *museSparkForward) stream(i, n, rd, wr, ops int) *plan.LoweredLayer {
	return f.entry(i, plan.RoleTokenStream, rowJIT, plan.PrimitiveShape{N: n, K: rd, M: wr, Heads: ops}, false)
}

// split states the entries of emit once for every step, or, where a prefill is sharded, once over the whole rows of a step
// without prompt tokens and once over a rank's share of a prefill's.
func (f *museSparkForward) split(emit func()) {
	from := len(*f.into)
	emit()
	if !f.sharded {
		return
	}
	for i, n := from, len(*f.into); i < n; i++ {
		share := (*f.into)[i]
		(*f.into)[i].When = plan.StepWhen{NoPrompt: true}
		share.When, share.Ranks, share.Join = plan.StepWhen{Prompt: true}, f.tp, false
		*f.into = append(*f.into, share)
	}
}

// projection is one of the experts' width changes: whole, or a rank's columns and their gather in a small step
// (MuseSpark1xMoE._forward_experts and _reduce_and_unpool). A sharded prefill always runs it whole, on its share of rows.
func (f *museSparkForward) projection(i int, n *model.Node) {
	add := func(N int, w plan.StepWhen, ranks int) {
		l := f.entry(i, plan.RoleLinear, rowCublas, plan.PrimitiveShape{N: N, K: n.K, Format: bf16Format}, false)
		l.When, l.Ranks = w, ranks
	}
	small, large := plan.StepWhen{NoPrompt: f.sharded, MaxTokens: f.gather}, plan.StepWhen{NoPrompt: f.sharded, MinTokens: f.gather + 1}
	if f.tp > 1 {
		add(n.N/f.tp, small, 0)
		f.entry(i, plan.RoleAllReduce, rowJITAR, plan.PrimitiveShape{N: n.N / f.tp}, true).When = small // a rank's columns to every peer
	} else {
		large.MinTokens = 0
	}
	add(n.N, large, 0)
	if f.sharded {
		add(n.N, plan.StepWhen{Prompt: true}, f.tp)
	}
}

// layer is one decoder layer (MuseSpark1xDecoderLayer.forward): the fused query, key, value and gate projection, their
// norms and rotation, the cache write (inside that kernel in a decode), TRT-LLM's attention, the gated output norm and the
// output projection with its all-reduce; the boundary (post-norm, gated residual, next pre-norm) in one kernel; and the
// routed experts between a projection down to their width and one back up. A sharded prefill scatters the output
// projection's sums and gathers the next layer's input, which moves the all-reduce's bytes.
func (f *museSparkForward) layer(i int, last bool, kind *model.LayerKind) error {
	gemm := func(role string) *model.Node { return nodeOf(kind, model.Op("GEMM"), role) }
	att, qkv, o, router := cacheAttention(kind), gemm("qkv_gate_proj"), gemm("o_proj"), gemm("router")
	down, up, ex := gemm("routed_expert_down_proj"), gemm("routed_expert_up_proj"), nodeOf(kind, model.Op("GroupedGEMM"), "experts")
	if att == nil || qkv == nil || o == nil || router == nil || down == nil || up == nil || ex == nil || ex.TopK <= 0 || ex.LatentSize != down.N {
		return fmt.Errorf("layer 6 (engine lowering): layer kind %q lacks its attention, its projections or its experts", kind.ID)
	}
	H, d, L := f.H, att.HeadDim, ex.LatentSize
	if att.NumQHeads%f.tp != 0 || L%f.tp != 0 || H%f.tp != 0 || qkv.N != 2*(att.NumQHeads+att.NumKVHeads)*d {
		return fmt.Errorf("layer 6 (engine lowering): layer kind %q: %d query and %d key heads of %d and a fused projection of %d over %d ranks", kind.ID, att.NumQHeads, att.NumKVHeads, d, qkv.N, f.tp)
	}
	format, ok := map[model.DType]units.QuantFormat{model.DTypeBF16: bf16Format, model.DTypeNVFP4: nvfp4Format}[ex.WeightDType]
	if !ok {
		return &NotLowered{Name: fmt.Sprintf("Muse Spark's experts over %s weights on the layered core", ex.WeightDType), Issue: issueLower}
	}
	hq, hkv := att.NumQHeads/f.tp, max(att.NumKVHeads/f.tp, 1)
	dense := func(N, K int) {
		f.entry(i, plan.RoleLinear, rowCublas, plan.PrimitiveShape{N: N, K: K, Format: bf16Format}, false)
	}

	dense(2*(hq+hkv)*d, H)
	qk, kv := (hq+hkv)*d, 2*hkv*d
	cached := kv * f.cache.Bits() / 8
	f.stream(i, qk+kv/2, (qk+kv/2)*bf16Bytes, qk*bf16Bytes+cached, normOps+streamOps).When = plan.StepWhen{NoPrompt: true} // stores the cache too
	f.stream(i, qk, qk*bf16Bytes, qk*bf16Bytes, normOps+streamOps).When = plan.StepWhen{Prompt: true}
	f.stream(i, kv, kv*bf16Bytes, cached, 1).When = plan.StepWhen{Prompt: true}
	f.entry(i, plan.RoleAttention, rowTRTAttention, plan.PrimitiveShape{Heads: hq, KVHeads: hkv, HeadDim: d, Window: att.Window, Dtype: f.cache}, false)
	f.entry(i, plan.RoleTokenStream, rowJIT, plan.PrimitiveShape{N: hq * d, K: 2 * hq * d * bf16Bytes, M: hq * d * bf16Bytes, Heads: gatedNormOps, KVHeads: sigmoidPerElem}, false)
	dense(H, hq*d)
	f.entry(i, plan.RoleAllReduce, f.arRow, plan.PrimitiveShape{N: H}, true)
	residual, hidden := H*fp32Bytes, H*bf16Bytes
	f.split(func() { f.stream(i, H, residual+hidden, 2*residual+hidden, boundaryOps) }) // and the router's fp32 input

	// The router runs on the side stream beside the projection down (MuseSpark1xMoE._forward_experts).
	f.opens = true
	f.split(func() {
		f.entry(i, plan.RoleGateFP32, rowCublas, plan.PrimitiveShape{N: router.N, K: H, Heads: shapeflag.AboveLinearTF32, Format: fp32Format}, false).Stream = 1
	})
	f.projection(i, down)
	stored := L * (format.PayloadBits*max(format.BlockElements, 1) + format.ScaleBits) / max(format.BlockElements, 1) / 8
	f.split(func() { f.stream(i, L, L*bf16Bytes, stored, fp4QuantOps) })
	f.opens = true
	decode, prefill := plan.StepWhen{NoPrompt: f.sharded}, plan.StepWhen{Prompt: true}
	shape := plan.PrimitiveShape{M: ex.TopK, N: ex.N, K: L, Heads: f.mode | shapeflag.QuantizedApart, KVHeads: f.ep, Experts: ex.Experts, Spread: ex.SpreadMilli(), SpreadGrowth: ex.GrowthMilli(), Format: format}
	f.entry(i, plan.RoleExperts, rowTRTExperts, shape, false).When = decode
	sum := plan.PrimitiveShape{N: L} // before the norm: the ranks hold different experts
	if (f.tp == 4 || f.tp == 8) && !f.rel.MuseStepsApart {
		sum.M = shapeflag.SameLaunch // muse_spark_finalize_workspace.py: a generation step's rows are summed where they are pushed
		f.entry(i, plan.RoleAllReduce, f.arRow, sum, true).When = plan.StepWhen{NoPrompt: true}
		sum.M = 0
		if !f.sharded {
			f.entry(i, plan.RoleAllReduce, f.arRow, sum, true).When = prefill
		}
	} else {
		f.entry(i, plan.RoleAllReduce, f.arRow, sum, true).When = decode
	}
	if f.sharded {
		on := func(l *plan.LoweredLayer) { l.When, l.Ranks = prefill, f.tp }
		on(f.entry(i, plan.RoleMoEDispatch, rowGather, plan.PrimitiveShape{N: L, M: ex.TopK, Format: format}, true))
		shape.Heads = shapeflag.SeparateSelection | shapeflag.QuantizedApart // DeepGEMM's MegaMoE, which FlashInfer does not tune
		on(f.entry(i, plan.RoleExperts, rowTRTExperts, shape, false))
		on(f.entry(i, plan.RoleMoECombine, rowReduceScatter, plan.PrimitiveShape{N: L}, true))
	}
	f.projection(i, up)
	from := len(*f.into)
	f.split(func() { f.stream(i, H, residual+hidden, residual+hidden, boundaryOps) })
	if f.tp > 1 && !last && !f.rel.MuseStepsApart && f.gather > 0 {
		// all_gather_norm_residual: the ranks' columns are gathered by the kernel that norms and adds them.
		l := &(*f.into)[from]
		one := *l
		one.When.NoPrompt, one.When.MaxTokens, one.Shape.Window = true, f.gather, shapeflag.SameLaunch
		many := *l
		many.When.NoPrompt, many.When.MinTokens = true, f.gather+1
		rest := append([]plan.LoweredLayer(nil), (*f.into)[from+1:]...)
		if !f.sharded {
			p := *l
			p.When = plan.StepWhen{Prompt: true}
			rest = append(rest, p)
		}
		*f.into = append(append((*f.into)[:from], one, many), rest...)
	}
	return nil
}
