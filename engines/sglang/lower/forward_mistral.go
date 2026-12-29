// Original to blis-sglang. EXPERIMENTAL (substrate/registry/experiments/invariance/DESIGN_R4.md §2, Layer 6). Mistral-Large-3's
// forward on the layered core, on compute capability 10, by code analysis of SGLang c4af57ff (python/sglang/srt/models/
// mistral_large_3.py and pixtral.py over models/deepseek_v2.py; hf_transformers/mistral_utils.py; layers/moe/topk.py, TOP below;
// layers/quantization/compressed_tensors).

package lower

import (
	"fmt"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan/shapeflag"
	"github.com/inference-sim/inference-sim/substrate/contracts/spec/hardware"
	"github.com/inference-sim/inference-sim/substrate/contracts/spec/model"

	"github.com/inference-sim/inference-sim/engines/sglang/config"
)

const mistralLarge3 = "MistralLarge3ForCausalLM"

// refuseMistral refuses the pools of Mistral-Large-3 whose code was not read, on either pricing core.
func refuseMistral(p *plan.PoolPlan, a *config.ServerArgs) error {
	refuse := func(format string, args ...any) error {
		return &NotLowered{Name: mistralLarge3 + " " + fmt.Sprintf(format, args...), Issue: issueLower}
	}
	switch {
	case ParallelOf(a).AttnDPEnabled || a.EpSize > 1 || a.PpSize > 1 || a.AttnCpSize > 1:
		return refuse("beyond tensor parallelism (attention dp %d, ep %d, pp %d, cp %d)", a.AttnDpSize, a.EpSize, a.PpSize, a.AttnCpSize)
	case a.SpeculativeAlgorithm != nil:
		return refuse("under speculative decoding %s", *a.SpeculativeAlgorithm)
	case a.AttentionBackend == nil || *a.AttentionBackend != "trtllm_mla" || kvFP8[a.KvCacheDtype]:
		return refuse("on an attention backend other than trtllm_mla over a bf16 cache (over fp8 the kernel scales the query, trtllm_mla_backend.py)")
	case a.MoeRunnerBackend != "flashinfer_trtllm" || a2aBackend(a) != "none" || a.Fp8GemmRunnerBackend != "auto" && a.Fp8GemmRunnerBackend != "flashinfer_trtllm":
		return refuse("with moe_runner_backend %s, a2a %s, fp8_gemm_runner_backend %s", a.MoeRunnerBackend, a2aBackend(a), a.Fp8GemmRunnerBackend)
	case a.EnableDeterministicInference:
		return refuse("under deterministic inference (its experts' outputs are summed in a fixed order, flashinfer_trtllm.py _finalize_in_order)")
	case p.Graphs.Other == plan.LaunchPiecewise:
		return refuse("with captured prefills")
	}
	return nil
}

// lowerMistral states the forward of a tensor-parallel pool: DeepSeek-V3's layers on trtllm_mla over a bf16 cache, the prefill
// eager, and the routed experts on FlashInfer's kernel with their ids chosen before it.
func lowerMistral(p *plan.PoolPlan, a *config.ServerArgs, g *model.Graph, chip *hardware.Chip, rel config.Release) error {
	if rel.Name != "" {
		return &NotLowered{Name: "the layered forward of " + mistralLarge3 + " on release " + rel.Name + " (only the pin's is read)", Issue: issueLower}
	}
	return lowerDeepseek(p, a, g, chip, rel)
}

// asMistral is what Mistral-Large-3's checkpoint changes in DeepSeek-V3's forward. The NVFP4 projections and experts are
// compressed-tensors': no kernel fuses the shared expert's activation, and the routed experts' last reduction does not add the
// shared output, both ModelOpt's alone (deepseek_v2.py:918-948; fused_moe_triton/layer.py:584-631).
func (f *deepseekForward) asMistral() {
	f.rel.AddsSharedApart, f.rel.ActivatesApart = true, true
	stream := func(i int, r forwardRow, n, rd, wr, ops int) {
		f.entry(i, plan.RoleTokenStream, r, plan.PrimitiveShape{N: n, K: rd, M: wr, Heads: ops}, false)
	}
	// The attention's scale of every position: a division, a floor, a sum, a logarithm, a product and a sum
	// (deepseek_common/utils.py _get_llama_4_scaling). The bf16 cache's kernels do not read it (forward_mla.py forward_absorb_core).
	f.opening = func() {
		stream(0, rowAt, 1, int64Bytes, fp32Bytes, 1)
		for range 5 {
			stream(0, rowAt, 1, fp32Bytes, fp32Bytes, 1)
		}
	}
	// TOP grouped_topk_gpu, compiled by Inductor around torch.topk, over the checkpoint's one group: the softmax with the group's
	// best score, the best group, the group's mask and its scatter, the masked scores, the choice, the renormalized weights, and
	// the ids cast to int32.
	f.selects = func(i, experts, k int) {
		e := experts * fp32Bytes
		stream(i, rowJIT, experts, e, e+fp32Bytes, softmaxOps)
		f.entry(i, plan.RoleTopK, rowAt, plan.PrimitiveShape{N: 1, K: 1, Heads: shapeflag.TopKAlone}, false)
		stream(i, rowJIT, 1, 0, fp32Bytes, 0)
		stream(i, rowJIT, 1, int64Bytes, fp32Bytes, 0)
		stream(i, rowJIT, experts, e+fp32Bytes, e, 2)
		f.entry(i, plan.RoleTopK, rowAt, plan.PrimitiveShape{N: experts, K: k, Heads: shapeflag.TopKAlone}, false)
		stream(i, rowJIT, k, k*fp32Bytes, k*fp32Bytes, 3)
		stream(i, rowJIT, k, k*int64Bytes, k*int32Bytes, 1)
	}
}

// softmaxOps is the operations of one score of the softmax and of the group's best: the maximum, the difference, the exponential
// (some eight), the sum, the quotient and the second maximum.
const softmaxOps = 5 + 8
