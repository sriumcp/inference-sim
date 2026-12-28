// Original to blis-vllm. EXPERIMENTAL (DESIGN_R4 §2, Layer 6).

package lowering

import (
	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/contracts/units"
)

// The block-FP8 linear's and the Triton experts' rows and formats, as their Layer 5 roles state
// them (substrate/kernel/layered/op/forward/linear FP8Block128; op/forward/experts triton.go):
// the linear's entry names FlashInfer's swap-AB kernel (M < 32) and lists DeepGEMM and the group
// quant (M >= 32; scaled_mm/flashinfer.py:298-313@3b3ffc97); the experts list the routing and
// activation rows, and aten for the naive block assignment's torch.full.
var (
	rowFP8Linear      = forwardRow{plan.PrimGEMM, "flashinfer", "fp8_blockscale_gemm_sm90[jit]"}
	fp8LinearRows     = []forwardRow{{plan.PrimGEMM, "deep_gemm", "fp8_gemm_nt[jit]"}, {plan.PrimElementwise, "vllm-csrc", "_C.per_token_group_fp8_quant"}}
	tritonMoERows     = []forwardRow{rowMoERouting, rowActAndMul, rowAten}
	fp8BlockFormat    = units.QuantFormat{PayloadBits: 8, ScaleBits: 32, BlockElements: 128 * 128}
	fp8BlockMoEFormat = fp8BlockFormat
)

// blockFP8Row is the block-FP8 linear's row: FlashInfer's swap-AB kernel needs compute capability 9.0 exactly
// (is_device_capability(90), vllm/utils/flashinfer.py:915-921, v0.24.0), so that DeepGEMM serves every size elsewhere.
func (f *forwardBuilder) blockFP8Row() forwardRow {
	if computeCapability10(f.arch) {
		return rowDeepGEMM
	}
	return rowFP8Linear
}
