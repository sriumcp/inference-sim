// Original to blis-sglang. EXPERIMENTAL (substrate/registry/experiments/invariance/DESIGN_R4.md §2, Layer 6).

package lower

import (
	"github.com/inference-sim/inference-sim/engines/sglang/config"
	"github.com/inference-sim/inference-sim/engines/sglang/kernels/dispatch"
	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/contracts/units"
)

// endsOf is an entry's ends in the release, read from each kernel's launcher and body. A row that is not named has neither:
// PyTorch, NCCL and cuBLAS launch no dependents (SGLang's own bf16 products do), nor does FlashInfer's compiled attention, and TensorRT-LLM's own linear is not public.
func endsOf(l *plan.LoweredLayer, rel config.Release) plan.LaunchEnds {
	switch (forwardRow{l.Primitive, l.KernelImpl.Library, l.KernelImpl.Variant}) {
	case rowCublas:
		return smallProductEnds(l)
	case rowARFusion: // flashinfer_comm_fusion.py launch_with_pdl=True, trigger_completion_at_end=False@v0.5.12
		return plan.LaunchEnds{First: true, Last: true}
	case rowJITAR: // jit_kernel/csrc/distributed/custom_all_reduce.cuh, from v0.5.12; NCCL gathers and scatters
		jit := rel.AllReduceBuild != config.AllReduceWheel && (l.Role == plan.RoleAllReduce || l.Role == plan.RoleAllReduceNorm)
		return plan.LaunchEnds{First: jit, Last: jit}
	case rowJIT:
		switch l.Role {
		case plan.RoleGateFP32: // dsv3_router_gemm: FlashInfer's with launch_with_pdl=True, then jit_kernel/csrc/gemm/
			return plan.LaunchEnds{First: true, Last: true}
		case plan.RoleLinear: // dsv3_fused_a_gemm: sgl_kernel's reads TRTLLM_ENABLE_PDL, unset; the JIT one is dependent
			return plan.LaunchEnds{First: !rel.OneShapeFewRows, Last: true}
		}
		// jit_kernel's launcher (include/sgl_kernel/utils.cuh kUsePDL), from v0.5.9: every kernel of the model's forward depends on
		// the one before and triggers. The sampler's torch reductions do not.
		jit := l.Role != plan.RoleGreedySampler
		return plan.LaunchEnds{First: jit, Last: jit}
	case rowTritonEW, rowRecurrent:
		return tritonEnds(l, rel)
	case rowTRTAttention: // enable_pdl is on where the GPU has it, and each kernel waits for the one before and triggers
		on := l.Role == plan.RoleAttention // latent and selected attention begin and end in other kernels
		return plan.LaunchEnds{First: on, Last: on}
	case rowRMSNorm: // sgl_kernel/elementwise.py: enable_pdl is on where the GPU has it
		return plan.LaunchEnds{First: true, Last: true}
	case rowFP4Linear: // FlashInfer's nvfp4_quantize before its product (dense_blockscaled_gemm_sm100.py)
		return plan.LaunchEnds{First: !rel.SerialFP4Quantizer, Last: true}
	case rowDeepGEMM: // SGLang's quantizer before CUTLASS's warp-specialized product (launch_dependent_grids)
		return plan.LaunchEnds{First: !rel.SerialQuantizer, Last: true}
	case rowTRTLinear:
		return plan.LaunchEnds{First: !rel.SerialQuantizer}
	case rowFICutlass: // enable_pdl is on where the GPU has it (flashinfer/fused_moe/core.py:1265@v0.7.4); read for NVFP4's kernels
		on := l.Shape.Format == nvfp4Format
		return plan.LaunchEnds{First: on, Last: on}
	case rowTRTExperts: // FlashInfer's routing kernels before its finalize (RoutingKernel.cuh), enable_pdl on by default
		return plan.LaunchEnds{First: !quantizesSerially(l.Shape.Format, rel), Last: true}
	}
	return plan.LaunchEnds{}
}

// quantizesSerially is whether the release quantizes the activations of weights in f, before FlashInfer's experts, in a launch that
// is neither dependent nor triggers.
func quantizesSerially(f units.QuantFormat, rel config.Release) bool {
	return rel.SerialQuantizer && f == fp8Block128 || rel.SerialFP4Quantizer && f.PayloadBits == 4
}

// smallProductEnds is the ends of a bf16 product, which SGLang's own kernels run as dependent launches up to some tokens
// (layers/quantization/unquant.py, use_pdl). A gated MLP's first product is its up, its last its down.
func smallProductEnds(l *plan.LoweredLayer) plan.LaunchEnds {
	if l.Shape.Format != bf16Format {
		return plan.LaunchEnds{}
	}
	n, k := int64(l.Shape.N), int64(l.Shape.K)
	first := dispatch.OwnUpTo(l.KernelImpl.Version, n, k)
	last := first
	if l.Role == plan.RoleGatedMLP {
		first, last = dispatch.OwnUpTo(l.KernelImpl.Version, 2*n, k), dispatch.OwnUpTo(l.KernelImpl.Version, k, n)
	}
	return plan.LaunchEnds{First: first > 0, Last: last > 0, FirstUpTo: first, LastUpTo: last}
}

// tritonEnds is the ends of a Triton kernel, known by its work, as few of them pass launch_pdl or trigger (kernels/ops@v0.5.22): the
// gated norm after the linear attention and the sum of the shared and the routed experts do both from v0.5.14
// (config.Release.SerialTriton); the fused norms and rotary embedding of the queries and keys only trigger. Nemotron-H's Mamba2
// decode does both, the convolution's step and the state's (kernels/ops/mamba/triton_ops/causal_conv1d_triton.py:787,1323 and
// mamba_ssm.py:167,348,498@c4af57ff), and its gated norm is the linear attention's.
func tritonEnds(l *plan.LoweredLayer, rel config.Release) plan.LaunchEnds {
	s := &l.Shape
	switch {
	case l.Role == plan.RoleRotary: // jit_kernel's rope, on the row of the Triton launches beside it
		return plan.LaunchEnds{First: true, Last: true}
	case l.Role == plan.RoleGDNStream && s.Heads == gatedNormOps, l.Role == plan.RoleTokenStream && l.Join && s.Heads == streamOps:
		return plan.LaunchEnds{First: !rel.SerialTriton, Last: !rel.SerialTriton}
	case l.Role == plan.RoleMamba2Core, l.Role == plan.RoleMamba2Norm:
		return plan.LaunchEnds{First: true, Last: true}
	case l.Role == plan.RoleTokenStream && s.Heads == qkNormRopeOps && s.K > s.M: // the embedding's angles are read beside the values
		return plan.LaunchEnds{Last: true}
	}
	return plan.LaunchEnds{}
}
