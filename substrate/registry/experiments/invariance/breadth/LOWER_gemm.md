# GEMM lowering notes (lower_gemm.py)

The v4/v5 lowerings live in ../gemm_hw.py and ../lowering/*.md. This file logs breadth-round changes to
lower_gemm.py.

## Round 3k: TRT `torch_flow` fp8 per-tensor (dynamic) quant launches (`C_TRT_PT_DYN`)

**Bug.** `lowering/sglang_trtllm_fp8.py quant_pass("trtllm_per_tensor_dynamic")` reports its launches as
`n_kernels = 4`, but `gemm_hw._lowered_v5` reads `kernels_launched` (default 1). Three of the four launches were
dropped, so `gemm/trtllm.fp8` was priced as quant-apply + GEMM only.

**Structure, from code** (TRT-LLM v1.3.0rc20 / rc29):
- `linear.py` (rc20 :641-651, rc29 :753-763): no input_scale in the collector -> `quantize_e4m3_per_tensor`, then
  `cur_input_scale.to(torch.float32)` (a 1-element cast kernel).
- `thop/fp8Op.cpp:40-65,96-148` -> `invokeComputeScalesAndQuantizeMatrix(PER_TENSOR)` (`common/cudaFp8Utils.cu`
  rc20 :536-545, rc29 :597-626): `cudaMemsetAsync(scale)` (a memset node), the amax kernel, then
  `invokeQuantizeMatrix` (the vectorised apply kernel, the existing `act_quant` launch).
- amax kernel: rc20 `computeFP8QuantizeScale<PER_TENSOR>` on a fixed grid of 1024 CTAs x 1024 threads (2 CTAs/SM,
  so 4 waves however small the input; rc29's own comment calls this "a data-independent ~6us floor"); rc29
  `computeFP8QuantizeScalePerTensorVec` on `scaleMatrixVecGridSize(MK)` x 256. Per CTA: grid-stride element loads,
  `blockReduceMax` (warp shuffles, smem + barrier, warp shuffles: u_chain 12, the Triton-quant convention), then
  the bf16 `atomicMaxExtd` (load + atomicCAS loop: u_gdep 2).
- `act_quant` keeps the apply's read + write; the amax read is charged to the amax launch.

**Effect** (refit r3k, physical-safe): `gemm/trtllm.fp8` bias -0.210 -> +0.299, error 0.194 -> 0.348. The family is
now over-predicted. Each of its 5 graph nodes (memset, amax, apply, cast, GEMM) measures about 2.4 us at small M
(rows of ~12 us), while the fit charges every node t_launch + c_cta = 3.06 us plus its chain. This family is
direct evidence that the per-node constant is too high (LEVERAGE.md "Per-node constant drivers"); it is kept
because the launches are in the code and the combined refit improves (in 0.1528 -> 0.1519, S2 0.1657 -> 0.1653).
