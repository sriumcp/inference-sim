// Original to blis-vllm. EXPERIMENTAL (substrate/registry/experiments/invariance/DESIGN_R4.md §2, Layer 6).

package lowering

import (
	"github.com/inference-sim/inference-sim/engines/vllm/core/engineconfig"
	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan/shapeflag"
)

// endsOf is an entry's ends in the build, read from each kernel's launcher and body (csrc/libtorch_stable, vllm/utils/deep_gemm.py,
// vllm/kernels, FlashInfer's launchers). A row that is not named has neither: Triton, Inductor, PyTorch, NCCL, cuBLAS, FlashMLA and
// vLLM's own all-reduce launch no dependents.
func endsOf(l *plan.LoweredLayer, build engineconfig.Runs, blackwell bool) plan.LaunchEnds {
	switch (forwardRow{l.Primitive, l.KernelImpl.Library, l.KernelImpl.Variant}) {
	case rowARNorm, // passes/fusion/allreduce_rms_fusion.py launch_with_pdl; trtllm_allreduce_fusion.cuh
		rowFP32Router, // moe/dsv3_router_gemm_*.cu, dsv3_fused_a_gemm.cu, fp32_router_gemm.cu
		rowMoERouting: // moe/grouped_topk_kernels.cu, moe/topk_softplus_sqrt_kernels.cu
		return plan.LaunchEnds{First: true, Last: true}
	case rowLamportQK: // minimax_reduce_rms_kernel.cu, fused_{deepseek_v4_qnorm,minimax_m3_qknorm}_rope_kv_insert_kernel.cu
		return plan.LaunchEnds{First: true, Last: true}
	case rowTileLang:
		return plan.LaunchEnds{First: !build.SerialHyperConn, Last: !build.SerialHyperConn}
	case rowCuteDSLLinear:
		// vLLM's NVFP4 quantizer triggers and depends from v0.28.0, FlashInfer's MXFP8 one always.
		return plan.LaunchEnds{First: build.FlashInfer == "" || l.Shape.Format.PayloadBits != 4, Last: true}
	case rowDeepGEMM:
		serial := build.SerialDeepGEMM || build.SerialBlockQuantizer && !blackwell
		switch l.Role {
		case plan.RoleLinear:
			return plan.LaunchEnds{First: !serial, Last: true}
		case plan.RoleGroupedOProj: // fused_inv_rope_fp8_quant.py launch_pdl, then DeepGEMM's einsum
			return plan.LaunchEnds{First: !build.SerialDeepGEMM, Last: true}
		}
	case rowTRTLLMMoE:
		return plan.LaunchEnds{First: !quantizesSerially(l, build), Last: true}
	}
	return plan.LaunchEnds{}
}

// linkLaunches states where the forward's launches are dependent ones: an entry behind the one before it, and FlashInfer's experts
// behind the quantizer of their activations.
func linkLaunches(p *plan.PoolPlan, build engineconfig.Runs, arch string) {
	blackwell := computeCapability10(arch)
	for _, ls := range [][]plan.LoweredLayer{p.Forward, p.DraftLayers} {
		plan.LinkLaunches(ls, func(l *plan.LoweredLayer) plan.LaunchEnds { return endsOf(l, build, blackwell) })
		for i := range ls {
			if l := &ls[i]; l.Role == plan.RoleExperts && endsOf(l, build, blackwell).First {
				l.Shape.Heads |= shapeflag.LinkedToQuantizer
			}
		}
	}
}

// quantizesSerially is whether a launch that is neither dependent nor triggers comes first in an entry of FlashInfer's experts: vLLM's
// quantizer of the activations, or the selection it packs in torch.
func quantizesSerially(l *plan.LoweredLayer, build engineconfig.Runs) bool {
	switch f := l.Shape.Format; {
	case l.Shape.Heads&(shapeflag.PackInTorch|shapeflag.CastsBias) != 0:
		return true
	case f == nvfp4Format:
		return build.FlashInfer != ""
	case f == fp8BlockFormat:
		return build.SerialBlockQuantizer
	}
	return false
}
