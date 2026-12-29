// Original to blis-sglang. EXPERIMENTAL (substrate/registry/experiments/invariance/DESIGN_R4.md §2, Layer 6).
// Laguna's forward on the layered core, on compute capability 10, by code analysis of SGLang v1.0.0+c4af57ff93f3: LAG is
// models/laguna.py, CT layers/quantization/compressed_tensors/, FIC layers/moe/moe_runner/flashinfer_cutlass.py.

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

// lowerLaguna states the forward of a tensor-parallel pool of a bf16 checkpoint, or of a compressed-tensors one whose routed
// experts, and shared one where the graph says so, are NVFP4: TRT-LLM attention over a bf16 cache, the decode in a full graph
// and the prefill eager or in graph pieces.
func lowerLaguna(p *plan.PoolPlan, a *config.ServerArgs, g *model.Graph, chip *hardware.Chip, rel config.Release) error {
	tp, par := a.TpSize, ParallelOf(a)
	refuse := func(format string, args ...any) error {
		return &NotLowered{Name: "the layered forward of " + lagunaArch + " " + fmt.Sprintf(format, args...), Issue: issueLower}
	}
	major, _ := chip.CapabilityMajor()
	switch b := a.AttentionBackend; {
	case major != 10:
		return refuse("on compute capability %d", major)
	case rel.Name != "":
		return refuse("in SGLang %s, whose code was read at %s alone", rel.Name, blissglang.Upstream.Commit)
	case a.PpSize > 1 || a.AttnCpSize > 1 || a.EpSize > 1 || par.AttnDPEnabled || par.AttnTPSize != tp:
		return refuse("beyond tensor parallelism (pp %d, cp %d, ep %d, attention dp %t)", a.PpSize, a.AttnCpSize, a.EpSize, par.AttnDPEnabled)
	case a.SpeculativeAlgorithm != nil:
		return refuse("under speculative decoding %s", *a.SpeculativeAlgorithm)
	case b == nil || *b != "trtllm_mha" || a.KvCacheDtype != "auto" && a.KvCacheDtype != "bfloat16" && a.KvCacheDtype != "bf16":
		return refuse("on an attention backend other than trtllm_mha over a bf16 cache")
	case a.MoeRunnerBackend != "auto" || a2aBackend(a) != "none" || a.EnableEplb:
		return refuse("with moe_runner_backend %s, a2a %s", a.MoeRunnerBackend, a2aBackend(a))
	case a.Fp4GemmRunnerBackend != "auto" && a.Fp4GemmRunnerBackend != "flashinfer_cutedsl":
		return refuse("with fp4_gemm_runner_backend %s", a.Fp4GemmRunnerBackend)
	case a.EnableTf32Matmul != nil && *a.EnableTf32Matmul || a.EnableFusedMoeSumAllReduce || a.EnableDeterministicInference:
		return refuse("with TF32 products, the experts' sum inside their second product, or deterministic inference")
	case g.Global.WeightDType != model.DTypeBF16:
		return refuse("over weights stored as %s", g.Global.WeightDType)
	case p.Graphs.Decode != plan.LaunchGraph || p.Graphs.Other == plan.LaunchGraph:
		return refuse("with decode graphs %s and prefill graphs %s", p.Graphs.Decode, p.Graphs.Other)
	}
	const sm = "sm_100a"
	f := gqaMoEForward{arch: lagunaArch, V: g.Global.VocabSize, headNorm: true}
	f.deepseekForward = deepseekForward{into: &p.Forward, p: p, tp: tp, attnTP: tp, ep: 1, headTP: tp, fp8Row: rowDeepGEMM, stored: model.DTypeBF16, H: g.Global.HiddenSize,
		arRow: rowJITAR, cache: plan.DtypeBF16, rel: rel, aligned: tritonFiles(chip), attentionRow: rowTRTAttention}
	if fusesAllReduce(a) && tp > 1 {
		f.arRow = rowARFusion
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
		if err := f.lagunaLayer(i, kinds[id]); err != nil {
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
	for _, r := range append([]forwardRow{rowFP4Linear}, auxRows...) {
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

// headGate is LagunaAttention's gate of the attention's output (LAG:399-409): a column-parallel projection to one number a head,
// its softplus in fp32 (three PyTorch launches: the cast, the softplus, the cast back) and the product with each head's output.
func (f *gqaMoEForward) headGate(i int, gate *model.Node, heads, dim int) error {
	if gate.N != heads*f.attnTP {
		return fmt.Errorf("layer 6 (engine lowering): the gate of the attention's output has %d columns for %d heads on each of %d ranks", gate.N, heads, f.attnTP)
	}
	r, format, err := f.linear(gate)
	if err != nil {
		return err
	}
	const softplusSFU, softplusOps = 2, 3 // an exponential and a logarithm; the scale, the sum and the test of the linear part
	f.entry(i, plan.RoleLinear, r, plan.PrimitiveShape{N: heads, K: f.H, Format: format}, false)
	f.stream(i, rowAt, heads, heads*bf16Bytes, heads*fp32Bytes, 1, 0)
	f.stream(i, rowAt, heads, heads*fp32Bytes, heads*fp32Bytes, softplusOps, softplusSFU)
	f.stream(i, rowAt, heads, heads*fp32Bytes, heads*bf16Bytes, 1, 0)
	w := heads * dim
	f.stream(i, rowAt, w, (w+heads)*bf16Bytes, w*bf16Bytes, 1, 0)
	return nil
}

// lagunaLayer is LagunaDecoderLayer.forward (LAG:496-525): the residual with the input norm, the attention (LagunaAttention.forward,
// LAG:371-412), the residual with the second norm, and the dense MLP or LagunaMoE.forward (LAG:211-251): the shared expert, then
// the router over fp32 weights (LAG:130-131, F.linear at torch's default precision: SGLang declares no override for the model),
// one kernel that scores, picks and weighs the experts (biased_topk_jit_kernel_impl, layers/moe/topk.py:2917-2965), and the
// routed experts, then their sum. All run on one stream. moe_routed_scaling_factor and moe_router_logit_softcapping, which the
// graph does not carry, are taken at LagunaConfig's defaults (1 and 0), where neither launches anything.
func (f *gqaMoEForward) lagunaLayer(i int, kind *model.LayerKind) error {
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
	f.entry(i, plan.RoleGatedMLP, r, plan.PrimitiveShape{N: up.N / 2 / f.tp, K: f.H, Format: format}, false)
	if ex == nil {
		return nil
	}
	router := nodeOf(kind, model.Op("GEMM"), "router")
	if router == nil || ex.TopK <= 0 || ex.N%f.tp != 0 {
		return fmt.Errorf("layer 6 (engine lowering): layer kind %q lacks its router, or does not shard over %d ranks", kind.ID, f.tp)
	}
	f.entry(i, plan.RoleGateFP32, rowCublas, plan.PrimitiveShape{N: router.N, K: f.H, Heads: shapeflag.AboveLinear, Format: fp32Format}, false)
	s := plan.PrimitiveShape{M: ex.TopK, N: ex.N / f.tp, K: f.H, Heads: shapeflag.ScoringSigmoidBias, KVHeads: 1, Experts: ex.Experts, Spread: ex.SpreadMilli(), SpreadGrowth: ex.GrowthMilli()}
	row := rowFICutlass
	switch ex.WeightDType {
	case model.DTypeNVFP4: // CompressedTensorsW4A4Nvfp4MoE (CT compressed_tensors.py:1103-1108), the scaling none (FIC:396)
		s.Format = nvfp4Format
	case model.DTypeBF16, "": // a layer the method ignores (CT compressed_tensors.py:291-299), or an unquantized checkpoint
		row, s.Format, s.HeadDim = rowTritonMoE, bf16Format, f.aligned
	default:
		return &NotLowered{Name: "Laguna's routed experts over " + string(ex.WeightDType) + " weights on the layered core", Issue: issueLower}
	}
	f.entry(i, plan.RoleExperts, row, s, false)
	f.stream(i, rowAt, f.H, 2*f.H*bf16Bytes, f.H*bf16Bytes, 1, 0) // routed + shared
	return nil
}
