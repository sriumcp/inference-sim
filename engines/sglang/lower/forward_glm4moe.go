// Original to blis-sglang. EXPERIMENTAL (substrate/registry/experiments/invariance/DESIGN_R4.md §2, Layer 6).
// GLM-4.6's forward on the layered core, on compute capabilities 9 and 10, by code analysis of SGLang v1.0.0+c4af57ff93f3: GLM
// is models/glm4_moe.py.

package lower

import (
	"fmt"

	blissglang "github.com/inference-sim/inference-sim/engines/sglang"
	"github.com/inference-sim/inference-sim/engines/sglang/config"
	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan/shapeflag"
	"github.com/inference-sim/inference-sim/substrate/contracts/spec/hardware"
	"github.com/inference-sim/inference-sim/substrate/contracts/spec/model"
)

const glm4MoeArch = "Glm4MoeForCausalLM"

// lowerGlm4Moe states the forward of a tensor-parallel pool of a bf16 checkpoint: on compute capability 9 FlashAttention 3 and
// SGLang's Triton experts, on 10 TRT-LLM's attention and experts, over a bf16 cache, the decode in a full graph and the
// prefill eager or in graph pieces.
func lowerGlm4Moe(p *plan.PoolPlan, a *config.ServerArgs, g *model.Graph, chip *hardware.Chip, rel config.Release) error {
	tp, par := a.TpSize, ParallelOf(a)
	refuse := func(format string, args ...any) error {
		return &NotLowered{Name: "the layered forward of " + glm4MoeArch + " " + fmt.Sprintf(format, args...), Issue: issueLower}
	}
	major, _ := chip.CapabilityMajor()
	backend, runners := map[int]string{9: "fa3", 10: "trtllm_mha"}[major], map[int][2]string{9: {"auto", "triton"}, 10: {"flashinfer_trtllm", "flashinfer_trtllm"}}[major]
	switch b := a.AttentionBackend; {
	case major != 9 && major != 10:
		return refuse("on compute capability %d", major)
	case rel.Name != "":
		return refuse("in SGLang %s, whose code was read at %s alone", rel.Name, blissglang.Upstream.Commit)
	case a.PpSize > 1 || a.AttnCpSize > 1 || a.EpSize > 1 || par.AttnDPEnabled || par.AttnTPSize != tp:
		return refuse("beyond tensor parallelism (pp %d, cp %d, ep %d, attention dp %t)", a.PpSize, a.AttnCpSize, a.EpSize, par.AttnDPEnabled)
	case a.SpeculativeAlgorithm != nil:
		return refuse("under speculative decoding %s", *a.SpeculativeAlgorithm)
	case b == nil || *b != backend || a.KvCacheDtype != "auto" && a.KvCacheDtype != "bfloat16" && a.KvCacheDtype != "bf16":
		return refuse("on an attention backend other than %s over a bf16 cache", backend)
	case a.MoeRunnerBackend != runners[0] && a.MoeRunnerBackend != runners[1] || a2aBackend(a) != "none" || a.EnableEplb:
		return refuse("with moe_runner_backend %s, a2a %s", a.MoeRunnerBackend, a2aBackend(a))
	case a.EnableTf32Matmul == nil || !*a.EnableTf32Matmul || a.EnableFusedMoeSumAllReduce || a.EnableDeterministicInference:
		return refuse("without TF32 products, with the experts' sum inside their second product, or with deterministic inference")
	case g.Global.WeightDType != model.DTypeBF16:
		return refuse("over weights stored as %s", g.Global.WeightDType)
	case p.Graphs.Decode != plan.LaunchGraph || p.Graphs.Other == plan.LaunchGraph:
		return refuse("with decode graphs %s and prefill graphs %s", p.Graphs.Decode, p.Graphs.Other)
	}
	sm := map[int]string{9: "sm_90a", 10: "sm_100a"}[major]
	f := gqaMoEForward{arch: glm4MoeArch, V: g.Global.VocabSize, sm90: major == 9, headNorm: true}
	f.deepseekForward = deepseekForward{into: &p.Forward, p: p, tp: tp, attnTP: tp, ep: 1, headTP: tp, fp8Row: rowDeepGEMM, stored: model.DTypeBF16, H: g.Global.HiddenSize,
		arRow: rowJITAR, cache: plan.DtypeBF16, rel: rel, expertsRow: rowTRTExperts, attentionRow: rowTRTAttention}
	if f.sm90 {
		f.expertsRow, f.aligned, f.attentionRow = rowTritonMoE, shapeflag.AlwaysAlignedUntuned, rowFA3GQA
	}
	if fusesAllReduce(a) && tp > 1 {
		f.arRow = rowARFusion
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
	kinds, stack := kindsOf(g), g.Stack.Expand()
	f.entry(0, plan.RoleEmbedding, rowTritonGat, plan.PrimitiveShape{N: f.H}, true)
	for i, id := range stack {
		if kinds[id] == nil {
			return fmt.Errorf("layer 6 (engine lowering): layer %d's kind %q is not in the graph", i, id)
		}
		if err := f.glm4Layer(i, kinds[id]); err != nil {
			return err
		}
	}
	last := len(stack) - 1
	f.head(last, f.V)
	f.entry(last, plan.RoleGreedySampler, rowJIT, plan.PrimitiveShape{N: f.V}, false).Eager = true
	f.entry(last, plan.RolePrepareInputs, rowTritonEW, plan.PrimitiveShape{}, false).Eager = true
	p.Forward = append(p.Forward, plan.LoweredLayer{Layer: last, Role: plan.RoleHost, Eager: true,
		KernelImpl: plan.KernelImpl{Library: "sglang", Version: blissglang.Upstream.Version, Variant: "engine-host", Arch: sm,
			CodeHash: blissglang.Upstream.Commit, Toolkit: "cpython"}})
	seen := map[plan.KernelImpl]bool{}
	for _, r := range auxRows {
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

// glm4Layer is Glm4MoeDecoderLayer.forward: the grouped-query attention with each query and key head normed in one kernel
// (Glm4MoeAttention.forward_prepare; use_qk_norm, which GLM-4.6's configuration sets and the graph does not carry), then the
// dense gated MLP or Glm4MoeSparseMoeBlock. Its gate is a linear over fp32 weights that SGLang lets run in TF32
// (Glm4MoeGate.forward, model_overrides/glm4_moe.py:47), its experts are chosen by the DeepSeek-V3 method, in SGLang's fused
// gate kernel before Triton's experts and inside TRT-LLM's kernel, and a captured decode runs them on the other stream
// beside the shared expert (forward_normal_dual_stream), whose output is then added.
func (f *gqaMoEForward) glm4Layer(i int, kind *model.LayerKind) error {
	f.join(i, false)
	if err := f.attention(i, kind, f.H, f.H); err != nil {
		return err
	}
	f.join(i, true)
	ex, up := nodeOf(kind, model.Op("GroupedGEMM"), "experts"), nodeOf(kind, model.Op("GEMM"), "mlp_gate_up")
	if ex != nil {
		up = nodeOf(kind, model.Op("GEMM"), "shared_gate_up")
	}
	if up == nil || up.N%(2*f.tp) != 0 {
		return fmt.Errorf("layer 6 (engine lowering): layer kind %q lacks its gated MLP, or does not shard over %d ranks", kind.ID, f.tp)
	}
	r, format, err := f.linear(up)
	if err != nil {
		return err
	}
	mlp := plan.PrimitiveShape{N: up.N / 2 / f.tp, K: f.H, Format: format}
	if ex == nil {
		f.entry(i, plan.RoleGatedMLP, r, mlp, false)
		return nil
	}
	router := nodeOf(kind, model.Op("GEMM"), "router")
	if d := ex.WeightDType; router == nil || ex.TopK <= 0 || ex.N%f.tp != 0 || d != "" && d != model.DTypeBF16 {
		return fmt.Errorf("layer 6 (engine lowering): layer kind %q lacks its router or its bf16 experts, or does not shard over %d ranks", kind.ID, f.tp)
	}
	f.opens = true
	f.entry(i, plan.RoleGateFP32, rowCublas, plan.PrimitiveShape{N: router.N, K: f.H, Heads: shapeflag.AboveLinearTF32, Format: fp32Format}, false)
	f.entry(i, plan.RoleExperts, f.expertsRow, plan.PrimitiveShape{M: ex.TopK, N: ex.N / f.tp, K: f.H, Heads: f.mode, HeadDim: f.aligned, KVHeads: 1,
		Experts: ex.Experts, Spread: ex.SpreadMilli(), SpreadGrowth: ex.GrowthMilli(), Format: bf16Format}, false)
	mlp.M = f.decodeMax
	f.entry(i, plan.RoleGatedMLP, r, mlp, false)
	f.addShared(i)
	return nil
}
