// Original to blis-sglang. EXPERIMENTAL (substrate/registry/experiments/invariance/DESIGN_R4.md §2, Layer 6).
// Inkling's forward on the layered core, on compute capability 10, by code analysis of SGLang v1.0.0+c4af57ff93f3: INK is
// models/inkling.py, IA models/inkling_common/attention.py, IM models/inkling_common/moe.py, IC
// models/inkling_common/utils/comm.py, SC models/inkling_common/sconv.py and JIT kernels/jit/csrc/inkling.

package lower

import (
	"fmt"

	blissglang "github.com/inference-sim/inference-sim/engines/sglang"
	"github.com/inference-sim/inference-sim/engines/sglang/config"
	"github.com/inference-sim/inference-sim/engines/sglang/kernels/dispatch"
	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan/shapeflag"
	"github.com/inference-sim/inference-sim/substrate/contracts/spec/hardware"
	"github.com/inference-sim/inference-sim/substrate/contracts/spec/model"
)

var (
	rowSymm = forwardRow{plan.PrimAllReduce, "pytorch", "symmetric_memory"}
	rowFA4  = forwardRow{plan.PrimAttentionDecode, "sglang", "flash_attn.cute[jit]"}
)

// What the checkpoint's config.json states and its graph does not (configs/inkling.py InklingModelConfig): the width of every
// short convolution, the relative projection's inner width and the positions it reaches in a full layer (a windowed layer's
// reach is its window).
const (
	inklingConvWidth  = 4    // sconv_kernel_size
	inklingRelWidth   = 16   // d_rel
	inklingRelExtent  = 1024 // rel_extent
	inklingGateColumn = 264  // the gate's 258 columns padded to a multiple of 8 (IM:91-100)
)

// The bands of a step's tokens in which other kernels run.
const (
	inklingFusedDecode = 96   // the all-reduce, the convolution and the norm are one kernel up to it (IC:239-288)
	inklingFullWidth   = 3072 // the all-reduce and the convolution are one from it, in a prompt (_INKLING_AR_FW_MIN_TOKENS, IC:1011)
	inklingGateTokens  = 4    // the gate is a product of a block an expert up to it (IM:351-398, GateGemvMode.PAIR)
	inklingTauTokens   = 32   // the scaled relative projection is one kernel up to it (IA:114)
	inklingRowsTokens  = 48   // and the bare one runs on the strided rows (IA:107)
)

// Operations an element takes.
const (
	convTapOps  = 4 // two conversions, a product and a sum a tap
	gateTopkOps = 8 // the sigmoid's two, the bias, and the insertion among the six kept
)

// lowerInkling states the forward of a tensor-parallel pool of eight ranks of the NVFP4 checkpoint: FlashAttention 4 with a
// relative bias, TRT-LLM's routed experts, and all-reduces in symmetric memory, the decode and the prefill each in a full
// graph.
func lowerInkling(p *plan.PoolPlan, a *config.ServerArgs, g *model.Graph, chip *hardware.Chip, rel config.Release) error {
	tp, par := a.TpSize, ParallelOf(a)
	refuse := func(format string, args ...any) error {
		return &NotLowered{Name: "the layered forward of " + config.InklingArch + " " + fmt.Sprintf(format, args...), Issue: issueLower}
	}
	major, _ := chip.CapabilityMajor()
	switch b := a.AttentionBackend; {
	case major != 10:
		return refuse("on compute capability %d", major)
	case rel.Name != "":
		return refuse("in SGLang %s, whose code was read at %s alone", rel.Name, blissglang.Upstream.Commit)
	case a.PpSize > 1 || a.AttnCpSize > 1 || a.EpSize > 1 || par.AttnDPEnabled || par.AttnTPSize != tp || tp != 8:
		return refuse("on other than eight tensor-parallel ranks (tp %d, pp %d, cp %d, ep %d, attention dp %t)", tp, a.PpSize, a.AttnCpSize, a.EpSize, par.AttnDPEnabled)
	case a.SpeculativeAlgorithm != nil:
		return refuse("under speculative decoding %s", *a.SpeculativeAlgorithm)
	case b == nil || *b != "fa4" || a.KvCacheDtype != "auto" && a.KvCacheDtype != "bfloat16" && a.KvCacheDtype != "bf16":
		return refuse("on an attention backend other than fa4 over a bf16 cache")
	case a.PageSize == nil || *a.PageSize != motifFA4Page:
		return refuse("at a page size other than %d", motifFA4Page)
	case a.MoeRunnerBackend != "flashinfer_trtllm_routed" || a2aBackend(a) != "none" || a.EnableEplb:
		return refuse("with moe_runner_backend %s, a2a %s", a.MoeRunnerBackend, a2aBackend(a))
	case !a.EnableTorchSymmMem:
		return refuse("without --enable-torch-symm-mem, whose buffer its own all-reduces run in")
	case !a.UsesMambaRadixCache || a.MambaRadixCacheStrategy != "extra_buffer":
		return refuse("without the extra buffer of convolution states (strategy %s)", a.MambaRadixCacheStrategy)
	case a.EnableTf32Matmul != nil && *a.EnableTf32Matmul || a.EnableFusedMoeSumAllReduce || a.EnableDeterministicInference:
		return refuse("with TF32 products, the experts' sum inside their second product, or deterministic inference")
	case g.Global.WeightDType != model.DTypeBF16 || !storesNVFP4(g):
		return refuse("over a checkpoint other than its bf16 one with NVFP4 experts (%s)", g.Global.WeightDType) // a bf16 one takes TRT-LLM's bf16 kernel (IM:940-948)
	case p.Graphs.Decode != plan.LaunchGraph || p.Graphs.Other != plan.LaunchGraph:
		return refuse("with decode graphs %s and prefill graphs %s", p.Graphs.Decode, p.Graphs.Other)
	}
	const sm = "sm_100a"
	f := gqaMoEForward{arch: config.InklingArch, V: g.Global.VocabSize}
	f.deepseekForward = deepseekForward{into: &p.Forward, p: p, tp: tp, attnTP: tp, ep: 1, headTP: tp, fp8Row: rowDeepGEMM, stored: model.DTypeBF16,
		H: g.Global.HiddenSize, arRow: rowJITAR, cache: plan.DtypeBF16, rel: rel, attentionRow: rowFA4, decodeMax: int(p.Graphs.Ceiling)}
	f.row = func(r forwardRow) plan.KernelImpl {
		k, err := blissglang.LayeredImplementation(string(r.prim), r.lib, r.variant, sm)
		if err != nil && f.err == nil {
			f.err = err
		}
		if r == rowTritonMoE {
			k.Version = dispatch.InklingMoE
		}
		return k
	}
	kinds, stack := kindsOf(g), g.Stack.Expand()
	H, last := f.H, len(stack)-1
	// The embedding, its sum over the ranks (the custom all-reduce up to its workspace, PyTorch's symmetric memory above it,
	// distributed/parallel_state.py:1010-1026) and its norm.
	f.entry(0, plan.RoleEmbedding, rowTritonGat, plan.PrimitiveShape{N: H}, false)
	most := customARMaxBytes / (H * bf16Bytes)
	f.entry(0, plan.RoleAllReduce, rowJITAR, plan.PrimitiveShape{N: H}, true).When.MaxTokens = most
	f.entry(0, plan.RoleAllReduce, rowSymm, plan.PrimitiveShape{N: H}, true).When.MinTokens = most + 1
	f.stream(0, rowJIT, H, H*bf16Bytes, H*bf16Bytes, normOps, 0)
	f.entry(0, plan.RoleAllReduceNorm, rowJITAR, plan.PrimitiveShape{N: H}, false)
	for i, id := range stack {
		if kinds[id] == nil {
			return fmt.Errorf("layer 6 (engine lowering): layer %d's kind %q is not in the graph", i, id)
		}
		if err := f.inklingLayer(i, kinds[id]); err != nil {
			return err
		}
	}
	f.stream(last, rowAt, H, H*bf16Bytes, H*bf16Bytes, 1, 0) // over logits_mup_width_multiplier (INK:1140-1146)
	f.entry(last, plan.RoleLMHead, rowCublas, plan.PrimitiveShape{N: f.V / tp, K: H, Format: bf16Format}, false)
	f.entry(last, plan.RoleLogitsGather, rowGather, plan.PrimitiveShape{N: f.V}, true)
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
	p.HostActions = hybridHostActions(a, p.Graphs.Other, len(stack)) // the convolutions' states take the hybrid models' metadata
	p.Launches = nil
	return f.err
}

// motifFA4Page is the page size of the cache FlashAttention 4 reads in tiles of its own (model_overrides/inkling.py).
const motifFA4Page = 128

// when states the entries of emit for the steps w holds; where joined, the first waits for the other stream.
func (f *gqaMoEForward) when(w plan.StepWhen, joined bool, emit func()) {
	from := len(*f.into)
	emit()
	for i := from; i < len(*f.into); i++ {
		(*f.into)[i].When = w
	}
	(*f.into)[from].Join = joined
}

// convolution is a launch or two of a short convolution over width channels a token (SC): a decode reads each request's last
// rows, and shifts the token in, in the same kernel; a prompt's kernel reads its neighbours' rows, and another keeps the last.
func (f *gqaMoEForward) convolution(i, width int, prompt bool) {
	row, kept := width*bf16Bytes, (inklingConvWidth-1)*width*bf16Bytes
	if !prompt {
		f.stream(i, rowJIT, width, row+kept, row+kept, convTapOps*inklingConvWidth, 0)
		return
	}
	f.stream(i, rowJIT, width, row, row, convTapOps*inklingConvWidth, 0)
	f.stream(i, rowJIT, 1, bf16Bytes, bf16Bytes, 1, 0)
}

// inklingBoundary is the sum of the ranks' partial outputs, its short convolution, the residual and the next norm
// (_inkling_fused_read, INK:228-269). A decode of few rows runs them in one kernel, a long prompt the first two in one and the
// norm after it, and the other steps, and every dense layer's (ar_fusable), each in its own over the symmetric buffer the
// last product wrote into. The shared experts' output is added inside that one kernel, whose read of it is not counted, by
// one launch before it otherwise.
func (f *gqaMoEForward) inklingBoundary(i int, fuses, shared bool) {
	hidden := f.H * bf16Bytes
	add := func() {
		if shared {
			f.stream(i, rowAt, f.H, 2*hidden, hidden, 1, 0)
		}
	}
	whole := func() {
		f.entry(i, plan.RoleAllReduceNorm, rowJITAR, plan.PrimitiveShape{N: f.H, K: inklingConvWidth}, true)
	}
	apart := func(w plan.StepWhen) {
		f.when(w, shared, func() {
			add()
			f.entry(i, plan.RoleAllReduce, rowSymm, plan.PrimitiveShape{N: f.H, Heads: shapeflag.SummedInPlace}, true)
			f.convolution(i, f.H, w.Prompt)
			f.entry(i, plan.RoleAllReduceNorm, rowJITAR, plan.PrimitiveShape{N: f.H}, false)
		})
	}
	if !fuses {
		apart(plan.StepWhen{NoPrompt: true})
		apart(plan.StepWhen{Prompt: true})
		return
	}
	f.when(plan.StepWhen{NoPrompt: true, MaxTokens: inklingFusedDecode}, shared, whole)
	apart(plan.StepWhen{NoPrompt: true, MinTokens: inklingFusedDecode + 1})
	apart(plan.StepWhen{Prompt: true, MaxTokens: inklingFullWidth - 1})
	f.when(plan.StepWhen{Prompt: true, MinTokens: inklingFullWidth}, shared, func() { add(); whole() })
}

// inklingLayer is InklingDecoderLayer.forward (INK:584-626).
func (f *gqaMoEForward) inklingLayer(i int, kind *model.LayerKind) error {
	if err := f.inklingAttention(i, kind); err != nil {
		return err
	}
	f.inklingBoundary(i, true, false)
	ex, up, role := nodeOf(kind, model.Op("GroupedGEMM"), "experts"), nodeOf(kind, model.Op("GEMM"), "mlp_gate_up"), "mlp_gate_up"
	if ex != nil {
		up, role = nodeOf(kind, model.Op("GEMM"), "shared_gate_up"), "shared_gate_up"
	}
	if up == nil || up.N%(2*f.tp) != 0 {
		return fmt.Errorf("layer 6 (engine lowering): layer kind %q lacks its %s, or does not shard over %d ranks", kind.ID, role, f.tp)
	}
	r, format, err := f.linear(up)
	if err != nil {
		return err
	}
	mlp := plan.PrimitiveShape{N: up.N / 2 / f.tp, K: f.H, Format: format}
	if ex == nil { // InklingDenseMLP.forward: the gated product and the layer's own scale
		f.entry(i, plan.RoleGatedMLP, r, mlp, false)
		f.stream(i, rowAt, f.H, f.H*bf16Bytes, f.H*bf16Bytes, 1, 0)
		f.inklingBoundary(i, false, false)
		return nil
	}
	if err := f.inklingExperts(i, kind, ex); err != nil {
		return err
	}
	// The two shared experts, weighted by the gate, in one gated product on the other stream (InklingMoE.forward, IM:1020-1075).
	mlp.M = f.decodeMax
	f.entry(i, plan.RoleGatedMLP, r, mlp, false)
	f.inklingBoundary(i, true, true)
	return nil
}

// inklingExperts is the gate, its choice of six experts with the weights of the two shared ones, packed as TRT-LLM's kernel
// reads them, and the routed experts: that kernel over NVFP4 weights, Inkling's own Triton functions (moe_tp_forward,
// IM:581-646) over the bf16 ones of the layer the checkpoint left alone.
func (f *gqaMoEForward) inklingExperts(i int, kind *model.LayerKind, ex *model.Node) error {
	router := nodeOf(kind, model.Op("GEMM"), "router")
	if router == nil || router.N > inklingGateColumn || ex.TopK <= 0 || ex.N%f.tp != 0 {
		return fmt.Errorf("layer 6 (engine lowering): layer kind %q lacks its router, or does not shard over %d ranks", kind.ID, f.tp)
	}
	f.entry(i, plan.RoleGateFP32, rowJIT, plan.PrimitiveShape{M: inklingGateTokens, N: inklingGateColumn, K: f.H, Format: bf16Format}, false).When.MaxTokens = inklingGateTokens
	f.entry(i, plan.RoleRouter, rowCublas, plan.PrimitiveShape{N: inklingGateColumn, K: f.H, Format: bf16Format}, false).When.MinTokens = inklingGateTokens + 1
	const chosen = 4 // a packed id and weight, and a shared expert's weight
	f.entry(i, plan.RoleTokenStream, rowJIT, plan.PrimitiveShape{N: inklingGateColumn, K: inklingGateColumn * fp32Bytes, M: (ex.TopK + router.N - ex.Experts) * chosen,
		Heads: gateTopkOps, KVHeads: 1}, false).Linked = inklingGateTokens
	s := plan.PrimitiveShape{M: ex.TopK, N: ex.N / f.tp, K: f.H, KVHeads: 1, Experts: ex.Experts, Spread: ex.SpreadMilli(), SpreadGrowth: ex.GrowthMilli()}
	f.opens = true
	switch ex.WeightDType {
	case model.DTypeNVFP4:
		s.Format = nvfp4Format
		f.entry(i, plan.RoleExperts, rowTRTExperts, s, false)
	case model.DTypeBF16:
		s.Format, s.HeadDim = bf16Format, shapeflag.AlwaysAlignedUntuned
		f.entry(i, plan.RoleExperts, rowTritonMoE, s, false)
	default:
		return &NotLowered{Name: "Inkling's routed experts over " + string(ex.WeightDType) + " weights on the layered core", Issue: issueLower}
	}
	return nil
}

// inklingAttention is InklingAttention.forward (IA): the fused projection to the queries, keys, values and relative rows; one
// kernel for the convolutions of the keys and values, the norms of the queries and keys and the cache write
// (inkling_attn_prologue_fused.cuh), beside which the relative rows are projected to a bias a position on the other stream;
// the bias's shear into the keys' places; the attention, launched behind it; and the output projection.
func (f *gqaMoEForward) inklingAttention(i int, kind *model.LayerKind) error {
	att, qkv, o := nodeOf(kind, model.Op("Attention"), ""), nodeOf(kind, model.Op("GEMM"), "qkv_proj"), nodeOf(kind, model.Op("GEMM"), "o_proj")
	if att == nil || qkv == nil || o == nil || att.HeadDim <= 0 || att.NumQHeads%f.tp != 0 || att.NumKVHeads%f.tp != 0 ||
		qkv.N != (att.NumQHeads+2*att.NumKVHeads)*att.HeadDim || qkv.K != f.H {
		return fmt.Errorf("layer 6 (engine lowering): layer kind %q is not Inkling's attention with its projections over %d ranks", kind.ID, f.tp)
	}
	d, hq, hk, extent := att.HeadDim, att.NumQHeads/f.tp, att.NumKVHeads/f.tp, inklingRelExtent
	if att.Window > 0 {
		extent = att.Window
	}
	r, format, err := f.linear(qkv)
	if err != nil {
		return err
	}
	relative := hq * inklingRelWidth
	f.entry(i, plan.RoleLinear, r, plan.PrimitiveShape{N: (hq+2*hk)*d + relative, K: f.H, Format: format}, false)

	q, kv, kept := hq*d, 2*hk*d, (inklingConvWidth-1)*2*hk*d
	ops := (kv*convTapOps*inklingConvWidth + (q+kv/2)*normOps + q + kv - 1) / (q + kv)
	f.when(plan.StepWhen{NoPrompt: true}, true, func() {
		f.stream(i, rowJIT, q+kv, (q+kv+kept)*bf16Bytes, (q+kv+kept)*bf16Bytes, ops, 0)
	})
	f.when(plan.StepWhen{Prompt: true}, true, func() {
		f.stream(i, rowJIT, q+kv, (q+kv)*bf16Bytes, (q+kv)*bf16Bytes, ops, 0)
		f.stream(i, rowJIT, 1, bf16Bytes, bf16Bytes, 1, 0) // each prompt's last rows, for the next step's convolution
	})

	beside := func(l *plan.LoweredLayer) *plan.LoweredLayer {
		l.Stream, l.StreamMaxTokens = 1, f.decodeMax
		return l
	}
	product := func() *plan.LoweredLayer {
		return beside(f.entry(i, plan.RoleLinear, rowCublas, plan.PrimitiveShape{M: hq, N: extent, K: inklingRelWidth, Format: bf16Format}, false))
	}
	rows := func(ops int) *plan.LoweredLayer { // its rows apart from the projection's, contiguous
		return beside(f.entry(i, plan.RoleTokenStream, rowJIT, plan.PrimitiveShape{N: relative, K: relative * bf16Bytes, M: relative * bf16Bytes, Heads: ops}, false))
	}
	if att.Window > 0 { // RelLogitsProj._project (IA:203-225)
		rows(1).When.MinTokens = inklingRowsTokens + 1
		product()
	} else { // and forward's scale by the token's position (IA:227-262)
		small := beside(f.entry(i, plan.RoleTokenStream, rowJIT, plan.PrimitiveShape{N: hq * extent, K: relative * bf16Bytes, M: hq * extent * bf16Bytes,
			Heads: 2 * inklingRelWidth}, false))
		small.When.MaxTokens = inklingTauTokens
		rows(2).When.MinTokens = inklingTauTokens + 1
		product().When.MinTokens = inklingTauTokens + 1
	}

	f.opens = true
	sheared := hq * (extent + fa4BiasPad)
	f.stream(i, rowJIT, sheared, hq*extent*bf16Bytes, sheared*bf16Bytes, 1, 0) // shearing_bias.py
	f.entry(i, plan.RoleAttention, f.attentionRow, plan.PrimitiveShape{Heads: hq, KVHeads: hk, HeadDim: d, Window: att.Window, Spread: extent, Dtype: f.cache}, false)
	if r, format, err = f.linear(o); err != nil {
		return err
	}
	f.entry(i, plan.RoleLinear, r, plan.PrimitiveShape{N: f.H, K: hq * d, Format: format}, false)
	return nil
}

// fa4BiasPad is the columns a sheared bias has beyond its reach (interface.py:1146).
const fa4BiasPad = 256

// inklingStateBytes is what a request's convolutions keep on one rank (mamba2_cache_params, configs/inkling.py): the last
// rows, in bf16, of six streams a layer, the keys and values of a full and of a windowed layer among them whichever the layer
// is, and its two outputs.
func inklingStateBytes(g *model.Graph, tp int) int64 {
	widths := map[bool]int{}
	for _, k := range mainStackKinds(g) {
		if att := nodeOf(&k, model.OpAttention, ""); att != nil {
			widths[att.Window > 0] = max(att.NumKVHeads/tp, 1) * att.HeadDim
		}
	}
	row := 2 * (widths[true] + widths[false] + g.Global.HiddenSize) * bf16Bytes
	return int64(len(g.Stack.Expand())) * (inklingConvWidth - 1) * int64(row)
}
