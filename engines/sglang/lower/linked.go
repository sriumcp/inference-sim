// Original to blis-sglang. EXPERIMENTAL (substrate/registry/experiments/invariance/DESIGN_R4.md §2, Layer 6).

package lower

import (
	"github.com/inference-sim/inference-sim/engines/sglang/config"
	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/contracts/units"
)

// endsOf is an entry's ends in the release, read from each kernel's launcher and body. A row that is not named has neither:
// Triton, PyTorch, NCCL and cuBLAS launch no dependents, and TensorRT-LLM's own linear is not public.
func endsOf(l *plan.LoweredLayer, rel config.Release) plan.LaunchEnds {
	switch (forwardRow{l.Primitive, l.KernelImpl.Library, l.KernelImpl.Variant}) {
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
	case rowRMSNorm: // sgl_kernel/elementwise.py: enable_pdl is on where the GPU has it
		return plan.LaunchEnds{First: true}
	case rowFP4Linear: // FlashInfer's nvfp4_quantize before its product (dense_blockscaled_gemm_sm100.py)
		return plan.LaunchEnds{First: !rel.SerialFP4Quantizer, Last: true}
	case rowDeepGEMM: // SGLang's quantizer before CUTLASS's warp-specialized product (launch_dependent_grids)
		return plan.LaunchEnds{First: !rel.SerialQuantizer, Last: true}
	case rowTRTLinear:
		return plan.LaunchEnds{First: !rel.SerialQuantizer}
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
