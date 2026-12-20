"""Breadth-pass lowering of the AISimulate h200_sxm `moe/*` tables into the launch schema (SCHEMA.md).

Group "moe": tables moe, wideep_context_moe, wideep_generation_moe, wideep_moe.
Companion notes, citations per (table, kernel_source) and the list of guesses: LOWER_moe.md.

Every row is one timed MoE call: routing (top-k), token permutation / block alignment, the two
grouped GEMMs (w13 gated or non-gated, w2), activation, quantisation where the dtype needs it,
and un-permute / reduce. Token distribution (balanced / power_law_a / uniform) is turned into
per-expert token counts on the measured rank (EP rank 0 = the max-load rank, helper.py:3150-3162)
by re-running the collector's generators (helper.py balanced_logits :2780, power-law generator
:3076, DeepEP generators :3467,:3508) with a numpy RNG; power-law rows average 5 draws, exactly
as the collectors average 5 logits sets per timed call.

Citation keys (all paths are inside the scratchpad clones named in BRIEF.md):
  COL   = the collector file@commit that PRODUCED each collection (Round 2, audit/AUDIT_moe_sparse_comm.md):
          src-aic = ai-dynamo/aiconfigurator clone, AISim = aisim-src/repo; per collection in COLLECTOR below,
          appended to every launch's cite by _recite().
  VLLM@<tag>, SGL@<tag>, TRT@<tag>, FI@<tag> = engine / library source at the tag whose lines were read;
          every launch also carries the row's own engine tag (_recite), with moved files re-pathed.
"""
from __future__ import annotations

import functools
import json
import math
import os
import subprocess
import sys
import zlib

import numpy as np
import pandas as pd

sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
sys.path.insert(0, os.path.join(os.path.dirname(os.path.dirname(os.path.abspath(__file__))), "lowering"))
import launch  # noqa: E402
import triton_mma  # noqa: E402  (lowering/triton_mma.py)

HERE = os.path.dirname(os.path.abspath(__file__))
SCR = os.environ.get("BLIS_INV_CACHE", os.path.expanduser("~/.cache/blis-invariance"))
CFG_CACHE = os.path.join(SCR, "moe_triton_configs.json")   # generated snapshot of the tuned JSONs
SMS = 132
SMEM_SM = 228 * 1024        # hopper_facts.yaml: 228 KB smem / SM (227 KB opt-in per block)
REGS_SM = 65536
THREADS_SM = 2048
BMS = (1, 8, 16, 32, 48, 64, 128, 256)

# ------------------------------------------------------------------------------------ citations
# Round 2: every engine cite names the tag whose lines were read; _recite() appends the row's own tag and
# the producing collector (COLLECTOR) to every launch.
C_COL_V = "COL (per collection, see COLLECTOR): FusedMoE module forward incl. router; benchmark_with_power CUDA graph (no allow_graph_fail -> capture failure raises); power_law 5 forwards/replay /5"
C_COL_V19 = ("src-aic@ed15900c6:collector/vllm/collect_moe_v2.py:450-480 (topk+softmax outside the timed call), :554-607 "
             "(timed region = fused_experts only), :602 (benchmark_with_power allow_graph_fail=True: graph w/ silent eager fallback)")
C_COL_S = "COL (per collection): direct fused_moe w/ override_config (select_experts + 3 copies, or rank-0 clamp when EP>1) or framework layer (TopK + FusedMoE); graph"
C_COL_T = "COL (per collection): create_moe().forward, autotuned, benchmark_with_power allow_graph_fail=True"
C_COL_DE = "src-aic@9bfd8e68c (0.5.6.post2) / @feebdae3d (0.5.10):collector/wideep/sglang/collect_deepep_moe.py (context: run_moe_core eager, cuda events; fake dispatch, compute only) / (generation: graph)"
C_COL_WT = "src-aic@297f15061:collector/wideep/trtllm/collect_wideep_moe_compute.py (router on dp tokens + fused_moe on rank0 tokens, compute only; graph)"
C_TOPK_V = "VLLM@v0.24.0:csrc/libtorch_stable/moe/topk_softmax_kernels.cu:602-616 (topkGating, WARPS_PER_TB rows/CTA)"
C_ALIGN_V = "VLLM@v0.24.0:csrc/libtorch_stable/moe/moe_align_sum_kernels.cu:497-585 (small-batch 1 CTA if numel<1024&&E<=64 else align<<<2,1024>>> + sort<<<numel/256>>>)"
C_ALIGN_V19 = "VLLM@v0.19.0:csrc/moe/moe_align_sum_kernels.cu:491-590 (same small-batch / align+sort split)"
C_PAD_V = "VLLM@v0.24.0:vllm/model_executor/layers/fused_moe/moe_align_block_size.py:74-80 (max_num_tokens_padded)"
C_TRI_V = "VLLM@v0.24.0:vllm/model_executor/layers/fused_moe/fused_moe.py:706-770 (grid=cdiv(EM,BM)*cdiv(N,BN)), :1425-1471 (_prepare_expert_assignment: naive block assignment), :999-1075 (E=..,N=..,device_name=NVIDIA_H200 JSON), :1203-1300 (default config)"
C_TRI_V19 = "VLLM@v0.19.0:vllm/model_executor/layers/fused_moe/fused_moe.py:725-860 (grid), :1018-1030,:1323-1352 (config: E=local,N=local H200 JSON), :1223-1320 (default), :1796-1806 (naive block assignment)"
C_TRI_S = "SGL@v0.5.14:python/sglang/srt/layers/moe/moe_runner/triton_utils/fused_moe_triton_config.py:52-150 (configs/triton_*/E=..,N=..,device_name=NVIDIA_H200 JSON, exact then newest-first), :153-240 (default); same config both GEMMs on the direct path (override_config)"
C_TRI_S10 = "SGL@v0.5.10:python/sglang/srt/layers/moe/fused_moe_triton/fused_moe_triton_config.py:60-115 (get_moe_configs: exact triton_3_5_1 then [3.4.0,3.3.1,3.2.0,3.1.0], else default); override_config both GEMMs"
C_FLOW_V = "VLLM@v0.24.0:vllm/model_executor/layers/fused_moe/experts/triton_moe.py:198-528 (TritonExperts.apply: quant a1, _prepare_expert_assignment, w13, act(+quant), w2, moe_sum)"
C_FLOW_V19 = "VLLM@v0.19.0:vllm/model_executor/layers/fused_moe/fused_moe.py:1633-1890 (fused_experts_impl: quant a1, align, w13, act, quant a2, cache3.zero_() if expert_map :1849, w2, moe_sum)"
C_FLOW_S = "SGL@v0.5.14:python/sglang/srt/layers/moe/moe_runner/triton_utils/fused_moe.py:358-760 (align, w13, act, w2, moe_sum_reduce)"
C_FLOW_S10 = "SGL@v0.5.10:python/sglang/srt/layers/moe/fused_moe_triton/fused_moe.py (align, w13, silu_and_mul, w2; k=2 torch.add, T<=32&k>2 collector-patched torch.sum+mul_, else moe_sum_reduce :637-658)"
C_MARLIN = "VLLM@v0.24.0:vllm/model_executor/layers/fused_moe/experts/marlin_moe.py:315-381 (block_size_m loop, 2x moe_wna16_marlin_gemm, act, sum), :175-176 (output.zero_() if expert_map); VLLM@v0.24.0:csrc/libtorch_stable/moe/marlin_moe_wna16/ops.cu:132-146,488-533 (thread cfg, grid=sms*blocks_per_sm)"
C_MARLIN30 = "VLLM@v0.30.0:vllm/model_executor/layers/fused_moe/experts/marlin_moe.py:300-330 (M=ceil(M*E_local/E_global) for block_size_m when global_num_experts given), :366-372 (pad-aware moe_sum, no output.zero_)"
# Round 3: Marlin issues warp-level mma.sync only (no wgmma anywhere in the kernel): mma_v2 = 1.
# Dequant per B element per CTA (2 ops per instruction issue slot, as for the wna16 paths):
#  int4 (kU4B8, bf16, group scales; dequant_skip_flop false): per 4 elements 2 lop3 + 1 shift + 2 hsub2 + 2 hmul2 scale
#  = 7 instr -> 3.5 ops/elem; mxfp4 (kFE2M1f, e8m0 scales): per 4 elements 2x(and, shr, lop3) + 1 shl + 2 hmul2 bias
#  + 2 hmul2 scale = 11 instr -> 5.5 ops/elem.
C_SWAP_V = ("VLLM@v0.25.0:vllm/model_executor/layers/fused_moe/utils.py:452-458 (enable_swap_ab: sm90 and BLOCK_SIZE_M < 64 and "
            "BLOCK_SIZE_N >= 64), fused_moe.py:761-764 (fp8_w8a8 only), :437-454,492-495,522-530,541-542 (SWAP_AB dot(b, a) + "
            "trans); VLLM@v0.30.0:fused_moe.py:790-792, utils.py:629; absent at v0.24.0")
# Round 3b: the block-fp8 Triton fused_moe k-loop, from the compiler that ran (torch 2.11 -> triton 3.6.0 for vLLM
# 0.24/0.25 and SGLang 0.5.14; torch 2.13 -> 3.7.1 for vLLM 0.30, SGLang 0.5.20/0.5.21: pytorch@v2.11.0/v2.13.0
# .ci/docker/triton_version.txt). The dot's result feeds the scale multiply unconditionally, so it is never properly
# async: warp_group_dot_wait{pendings=0} right after every dot (triton@v3.6.0 and @v3.7.1:lib/Dialect/TritonGPU/
# Transforms/Pipeliner/WGMMAPipeline.cpp dotCanBeProperlyAsync rule 2). One warpgroup per CTA issues MMA, waits, then
# promotes: one lockstep stream (SCHEMA.md ilp: lockstep = 1; resident CTAs are occ). Promote issue slots per
# accumulator element per k-block, from the expression the kernel writes (fp contraction fuses the final add):
#   vLLM: dot * a_scale[:, None] * b_scale[None, :] (or * b_scale scalar at the pin) + acc -> FMUL + FFMA = 2 slots
#         (VLLM@v0.19.0 fused_moe.py:521, v0.24.0 :502, v0.25.0 :523-525, v0.30.0 :550-552, v0.31.0 :548-550,
#         3b3ffc977c2a :615-623);
#   SGLang, BLOCK_SIZE_N <= group_n: dot * (a_scale[:, None] * b_scale) + acc -> 1 FFMA (the row product is per row)
#         (SGL@v0.5.10 srt/layers/moe/fused_moe_triton/fused_moe_triton_kernels.py:494-497,570-573; v0.5.14
#         moe_runner/triton_utils/fused_moe_triton_kernels.py:498; v0.5.20/v0.5.21 kernels/ops/moe/
#         fused_moe_triton_kernels.py:513); BLOCK_SIZE_N > group_n: the vector form, 2 slots.
# u_cc counts FP32 ops with an issue slot = 2 (FMA = 2), so 2 slots = 4 ops, 1 slot = 2 ops (was 3 for both).
C_TRI_KLOOP = ("TRI@v3.6.0/v3.7.1:lib/Dialect/TritonGPU/Transforms/Pipeliner/WGMMAPipeline.cpp (dotCanBeProperlyAsync "
               "rule 2: wait 0 after each dot) -> ilp 1; promote slots VLLM fused_moe.py (dot*a_scale*b_scale+acc: FMUL+FFMA) / "
               "SGL fused_moe_triton_kernels.py (BLOCK_SIZE_N<=group_n: dot*(a_scale*b_scale)+acc: FFMA)")
C_TRI_WAITS = ("Round 7, compiled (lowering/cubin_facts.yaml jit findings, runs 50378783672 / 50395682447, all 176 "
               "fused_moe_kernel launches): per k-step every wgmma config has DEPBAR.LE SB0 (cp.async) -> BAR.SYNC, "
               "WARPGROUP.DEPBAR 0, and STS -> BAR.SYNC -> LDS (scale vectors re-laid for the accumulator layout): 3 on-chip "
               "waits; the mma.sync configs (BM8, BK32) 2")
C_MARLIN_MMA = ("VLLM@v0.24.0/v0.25.0/v0.30.0:csrc/libtorch_stable/quantization/marlin/marlin_mma.h:9-126 (mma.sync m16n8k16 only); "
                "csrc/libtorch_stable/moe/marlin_moe_wna16/marlin_template.h:1416-1421 (v0.25; v0.30 :1208-1213) mma/mma_trans, "
                ":364-368 dequant_skip_flop, :1297-1305 dequant_data, :1392-1411 scale; "
                "quantization/marlin/dequant.h:173-199 (kU4B8 bf16), :433-470 (kFE2M1f bf16) @v0.25.0; "
                "SGL@v0.5.10/v0.5.14:python/sglang/jit_kernel/csrc/gemm/marlin_moe/marlin_template.h:1314-1317/1300-1303, "
                "SGL@v0.5.21:python/sglang/kernels/jit/csrc/gemm/marlin_moe/marlin_template.h:1310-1313 + marlin/marlin_template.h:88-130 (mma.sync)")
C_MARLIN_S = "SGL@<tag>:python/sglang/srt/layers/moe/fused_moe_triton/fused_marlin_moe.py (v0.5.10 :103-215, v0.5.14 :138-152,174-320, v0.5.21 :240-425): workspace torch.zeros, use_atomic_add on sm90 except mxfp4, cache3.zero_ if expert_map, moe_sum_reduce / torch.sum (mxfp4 0.5.14) / moe_topk_sum (mxfp4 0.5.21)"
C_CUT_T = "TRT@v1.3.0rc20:cpp/tensorrt_llm/kernels/cutlass_kernels/moe_gemm/moe_kernels.cu:4232-4300 (prologue fused<=256 tok else 3-step, expandInputRows, setupTmaWS, gemm1, act, gemm2, finalize), :511-576 (fused prologue only for topk in {1,2,4,6,8} and log2(El+1)+1<=9), :4429 (strides kernel)"
C_TILE_T = "TRT@v1.3.0rc20:cpp/tensorrt_llm/kernels/cutlass_kernels/cutlass_heuristic.cpp:221-241 (grouped sm90 tiles 128x{16,32,64,128,256},256x128; swap_ab tactic moe_kernels.cu:4490) - autotuner choice -> alts"
C_ROUTE_T = ("TRT@<tag>:tensorrt_llm/_torch/modules/fused_moe/routing.py RenormalizeMoeRoutingMethod.apply (renorm_moe_routing_op, "
             "else apply_pytorch: topk, idx .to(int32), values .to(float32), softmax): torch path if E>128|k>8 at rc10 (:465), "
             "E>512|k>16 at rc20 (:757) / rc23 (:764) / rc29 (moe/fused_moe/routing.py:828)")
C_ROUTE_T29 = ("TRT@v1.3.0rc29:tensorrt_llm/_torch/moe/fused_moe/routing.py:348-470 (Deepseekv3RoutingImpl.noaux_tc: fused "
               "torch.ops.trtllm.noaux_tc_op unless n_group>1&(k>8|E>256|E/ng>32) or E>1024|k>32), :464-470 (idx .to(int32)); "
               "AISim@3c6b058f:python/aisimulate/collector/trtllm/collect_moe.py:543-566 (DeepseekV3Gate for shapes whose case YAML "
               "declares routing DeepSeekV3; fp32 router logits)")
C_OAI = "VLLM@v0.24.0:vllm/model_executor/layers/fused_moe/experts/gpt_oss_triton_kernels_moe.py (OAITritonMxfp4ExpertsMonolithic: triton_kernels routing + 2x matmul_ogs, fused swiglu); opt_flags heuristic not traced"
C_OAI_T = ("TRT@<tag>:tensorrt_llm/_torch/modules/fused_moe/fused_moe_triton.py TritonEPRouter.__call__ (rc20 :183-240: triton_kernels "
           "topk -> bitmatrix metadata -> ragged metadata -> gate gather; ep>1 adds _routing_shift_bitmatrix_range, "
           "_routing_clear_bitmatrix, compaction, metadata recompute), matmul_ogs w13 (fused swiglu iff beta==1) + w2 scatter")
C_OAI_T_GLUE = ("TRT@v1.3.0rc10/rc20:tensorrt_llm/_torch/modules/fused_moe/fused_moe_triton.py (rc20 :1295-1315 "
                "_maybe_pad_activation, :1368-1376 slice view), rc29 tensorrt_llm/_torch/moe/fused_moe/fused_moe_triton.py "
                ":303-330 (scatter_valid_mask != -1, torch.div gather_indx), :1452-1458,1534-1547 (pad; unpad .contiguous()), "
                ":984 k_alignment 128; pytorch@v2.9.0:aten/src/ATen/native/PadNd.cpp:29-108 (clone if no positive pad, "
                "else empty + fill_ + copy_)")
C_DG = ("SGL@v0.5.6.post2/v0.5.10:python/sglang/srt/layers/quantization/fp8.py Fp8MoEMethod.apply (v0.5.10 :1575-1611) -> "
        "moe_runner/deep_gemm.py (v0.5.10 :134-215 _run_contiguous_gemm, :254,:320 masked path get_mn_major_tma_aligned_tensor, "
        ":497-614 pre/post permute); ep_moe/kernels.py (ep_scatter :715-790, silu_and_mul_masked_post_quant :390-410)")
C_DG_HEUR = ("DeepGEMM sgl-project@ffe2b6b9:csrc/jit_kernels/heuristics/common.hpp:153-220 (get_best_config: block_m 128 for "
             "contiguous / {64,128} masked, block_n by waves then last-wave util), sm90.hpp:14-20,44-70 (block_n 16..256 step 16, "
             "1D2D block_n>128 only 144/160/192); impls/smxx_layout.hpp:111-141 (transpose_fp32 grid (cdiv(mn,64), groups), 512 thr)")
C_DG_VALID = ("Round 3c: DeepGEMM sgl-project@ffe2b6b9:deep_gemm/include/deep_gemm/common/scheduler.cuh:226-234 "
              "is_computation_valid (one __ldg per WG per tile): masked -> a 64-row warpgroup past masked_m[g] skips its "
              "WGMMA and promotion (MMA rows = sum cdiv(c,64)*64); contiguous -> grouped_layout[row] >= 0, and ep_scatter "
              "writes the expert id over each padded range (SGL@v0.5.10 ep_moe/kernels.py:612-640), so no rows are skipped")
C_BS_T = ("TRT@v1.3.0rc20 (identical rc10, rc29):cpp/tensorrt_llm/kernels/cutlass_kernels/fp8_blockscale_gemm/fp8_blockscale_gemm_kernel.cuh:854-893 "
          "(grouped_gemm_dispatch: expected_m>=32 on 132 SMs -> GroupedWithOffset, else swapAB), cpp/include/tensorrt_llm/deep_gemm/"
          "jit_utils.cuh:144-245 (get_best_gemm_config: block_m 64 if m<=64 else 128, block_n 16..128 step 8 by waves / last-wave "
          "util), fp8_blockscale_gemm.cu:93-140 (moeGemm internal 1x128 act quant), moe_kernels.cu:4188 (expected_m = "
          "cdiv(rows*k, E_global)), :3259-3305 (BlockScaleFC1/FC2: gemm, doActivation, gemm, finalize)")
C_BS_FI = ("FI@v0.6.12/v0.6.13/v0.6.18.post1 (identical):csrc/nv_internal/tensorrt_llm/kernels/cutlass_kernels/fp8_blockscale_gemm/"
           "fp8_blockscale_gemm_kernel.cuh:1461-1500 (grouped_gemm_dispatch, same code as TRT), csrc/nv_internal/tensorrt_llm/"
           "deep_gemm/jit_utils.cuh:64-200 (get_best_gemm_config)")

C_EXPM_FI = ("FI@v0.6.13:csrc/fused_moe/cutlass_backend/flashinfer_cutlass_fused_moe_binding.cu:378 (getWorkspaceInfo(num_rows)), "
             "cutlass_fused_moe_kernels.cuh:2732-2735 (blockscale getWorkspaceSize(num_rows, ...)), :2960 (moeGemm, no expected_m), "
             "nv_internal/.../fp8_blockscale_gemm/fp8_blockscale_gemm.cu:254 (expected_m_ = shape_m), :140-155 -> "
             "fp8_blockscale_gemm_kernel.cuh:1463-1500 (expected_m >= 32 -> grouped, tile_m 64 if <= 64 else 128)")

# Producing collector per (table, collection) (audit_moe_sparse_comm.json "collector"; hashes matched by the audit)
COLLECTOR = {
    ("moe", "vllm/0.19.0"): "src-aic@ed15900c6:collector/vllm/collect_moe_v2.py:554-607",
    ("moe", "vllm/0.24.0"): "src-aic@d5bad971c:collector/vllm/collect_moe.py:565-583 (+ rows appended by @04036a56c, @dbb322e6f, @1982d8d4b; timed region byte-identical)",
    ("moe", "vllm/0.25.0"): "AISim@cbaf51b6:python/aisimulate/collector/vllm/collect_moe.py:815-833",
    ("moe", "vllm/0.30.0"): "AISim@ee219cc6:python/aisimulate/collector/vllm/collect_moe.py:833-851",
    ("moe", "vllm/0.31.0"): "collector 572c7ba3 NOT RECOVERABLE (UNVERIFIABLE, audit); lowered as the HEAD-equivalent vLLM region",
    ("moe", "sglang/0.5.10"): "src-aic@af05a670a:collector/sglang/collect_moe.py:187-345 (Marlin), :470-560 (Triton direct), :756-775 (rank-0 workloads + clamp when EP>1); no framework path",
    ("moe", "sglang/0.5.14"): "src-aic@e23be5a79:collector/sglang/collect_moe.py:1069-1081 (framework-layer condition), :700-760 (framework TopK + FusedMoE), :340-400 (direct path)",
    ("moe", "sglang/0.5.20"): "collector 572c7ba3 NOT RECOVERABLE (UNVERIFIABLE, audit); lowered as the 0.5.21-equivalent region",
    ("moe", "sglang/0.5.21"): "AISim@5c0f54a5:python/aisimulate/collector/sglang/collect_moe.py:1509-1521 (framework-layer condition)",
    ("moe", "trtllm/1.3.0rc10"): "src-aic@512d2d362:collector/trtllm/collect_moe_v3.py (pipeline 48436666)",
    ("moe", "trtllm/1.3.0rc20"): "src-aic@dec5f4cd2:collector/trtllm/collect_moe.py",
    ("moe", "trtllm/1.3.0rc23"): "src-aic@1982d8d4b:collector/trtllm/collect_moe.py",
    ("moe", "trtllm/1.3.0rc29"): "AISim@3c6b058f:python/aisimulate/collector/trtllm/collect_moe.py:407-419 (gating), :543-569 (routing), :589-590 (activation_type passed only if create_moe accepts it)",
    ("wideep_moe", "trtllm/1.3.0rc10"): "src-aic@297f15061:collector/wideep/trtllm/collect_wideep_moe_compute.py",
    ("wideep_context_moe", "sglang/0.5.6.post2"): "src-aic@9bfd8e68c:collector/wideep/sglang/collect_deepep_moe.py:207 (num_recv unpadded for uniform)",
    ("wideep_context_moe", "sglang/0.5.10"): "src-aic@feebdae3d:collector/wideep/sglang/collect_deepep_moe.py:241,339-351",
    ("wideep_generation_moe", "sglang/0.5.6.post2"): "src-aic@9bfd8e68c:collector/wideep/sglang/collect_deepep_moe.py (graph)",
    ("wideep_generation_moe", "sglang/0.5.10"): "src-aic@feebdae3d:collector/wideep/sglang/collect_deepep_moe.py (graph)",
}
# (table, kernel_source, collection) the audit could not verify -> guessed=1 with the reason
UNVERIFIABLE = {
    ("moe", "vllm_mxfp4_moe", "vllm/0.19.0"): "backend (OAI Triton / FI cutlass / Marlin) depends on the unrecorded contributor env; src-aic@5ca6469e8:collector/vllm/collect_moe_v2.py:551-571",
    ("moe", "vllm_fp8moe_triton_tritonexperts", "vllm/0.31.0"): "producing collector 572c7ba3 not recoverable",
    ("moe", "vllm_fp8moe_flashinfer_cutlass_flashinferexperts", "vllm/0.31.0"): "producing collector 572c7ba3 not recoverable",
    ("moe", "sglang_fused_moe_triton", "sglang/0.5.20"): "producing collector 572c7ba3 not recoverable",
}

# Model per shape (H, I, E, k) from the case YAMLs + packaged HF configs at the producing collectors
# (src-aic@1982d8d4b:collector/cases/models/*_cases.yaml, aic-core/src/aiconfigurator_core/model_configs/*_config.json;
# same shapes at d5bad971c/e23be5a79 and AISim@5c0f54a5/3c6b058f):
#   relu2 non-gated: nemotron_h (mlp_hidden_act relu2) -> vLLM relu2_no_mul (collect_moe.py@d5bad971c:96-101),
#   SGLang sglang_moe_is_gated: false, TRT NON_GATED_MOE_MODELS ["Nemotron-3"] (AISim@3c6b058f:47-50).
RELU2_SHAPES = {(1024, 2688, 512, 22), (2048, 5120, 512, 22), (2688, 1856, 128, 6), (4096, 2688, 512, 22),
                (8192, 5120, 512, 22)}
# vLLM >=0.24 router per model_type (collect_moe.py@d5bad971c:50-146 _resolve_moe_runtime_config ->
# VLLM@v0.24.0 fused_moe/router/router_factory.py:112-207):
#   grouped : deepseek_v3/kimi_k2/mimo_v2_flash/glm_moe_dsa/nemotron_h (+kimi_linear @04036a56c:79-86) with bias ->
#             grouped_topk_router.py:80-110 fused_grouped_topk -> ops.grouped_topk, one launch, grid=T,
#             block = E-sized (single group) or n_group*32 (csrc/libtorch_stable/moe/grouped_topk_kernels.cu:925-975)
#   bias    : deepseek_v4/deepseek_ref (ungrouped noaux_tc, sqrtsoftplus), minimax (sigmoid) -> FusedTopKBiasRouter,
#             one fused kernel (fused_topk_bias_router.py:27-131 ops.topk_softmax/topk_sigmoid/topk_*softplus_sqrt)
#   llama4  : CustomRoutingRouter -> models/llama4.py:75-84 (fast_topk, .float(), sigmoid, idx .to(int32)) +
#             prepare_finalize/no_dp_ep.py:68-74 (a1 * topk_weights.to(dtype))
#   gemma4  : gemma4_fused_routing_kernel_triton (one Triton launch; collect_moe.py@d5bad971c:335-343)
#   softmax : FusedTopKRouter topk_softmax (qwen*, mixtral, gpt_oss)
VLLM_ROUTER = {(7168, 2048, 256, 8): ("grouped", 8), (7168, 2048, 384, 8): ("grouped", 1),
               (4096, 2048, 256, 8): ("grouped", 1), (6144, 2048, 256, 8): ("grouped", 1),
               (3584, 3072, 896, 16): ("grouped", 1),
               (4096, 2048, 256, 6): ("bias", 1), (7168, 3072, 384, 6): ("bias", 1),
               (3072, 1536, 256, 8): ("bias", 1), (6144, 3072, 128, 4): ("bias", 1), (4096, 1280, 288, 8): ("bias", 1),
               (5120, 8192, 16, 1): ("llama4", 1), (5120, 8192, 128, 1): ("llama4", 1),
               (2816, 704, 128, 8): ("gemma4", 1)}
for _s in RELU2_SHAPES:
    VLLM_ROUTER[_s] = ("grouped", 1)


# ------------------------------------------------------------------------------------ workloads
def _sample_power_law(rng, n, alpha, xmin, xmax):          # COL:helper.py:2799-2819
    u = rng.random(n)
    if alpha == 1:
        return xmin * np.exp(u * math.log(xmax / xmin))
    return ((xmax ** (1 - alpha) - xmin ** (1 - alpha)) * u + xmin ** (1 - alpha)) ** (1 / (1 - alpha))


def _waterfill_add(c, r, cap):
    """Add r units to the lowest entries without exceeding cap (the argmin round-robin of
    helper.py:3047-3073 converges to this water level)."""
    if r <= 0:
        return c
    lo, hi = c.min(), cap
    for _ in range(60):
        mid = 0.5 * (lo + hi)
        if np.clip(mid - c, 0, cap - c).sum() < r:
            lo = mid
        else:
            hi = mid
    add = np.floor(np.clip(hi - c, 0, cap - c))
    rest = int(r - add.sum())
    out = c + add
    if rest > 0:
        idx = np.argsort(out, kind="stable")
        idx = idx[out[idx] < cap][:rest]
        out[idx] += 1
    return out


def _waterfill_drain(c, r):
    if r <= 0:
        return c
    lo, hi = 0.0, c.max()
    for _ in range(60):
        mid = 0.5 * (lo + hi)
        if np.clip(c - mid, 0, None).sum() > r:
            lo = mid
        else:
            hi = mid
    sub = np.floor(np.clip(c - hi, 0, None))
    out = c - sub
    rest = int(r - sub.sum())
    if rest > 0:
        idx = np.argsort(-out, kind="stable")[:rest]
        out[idx] -= 1
    return out


def _power_law_counts(rng, T, E, topk, ep, alpha):
    """helper.py:3076-3176: sampled per-expert counts, max-load EP rank swapped to rank 0."""
    if T * topk > E:
        x = _sample_power_law(rng, E, alpha, 1, T * 0.8)
    else:
        x = _sample_power_law(rng, E, alpha, 0.01, 2)
    target = T * topk
    c = np.round(x / x.sum() * target).astype(np.float64)
    over = np.clip(c - T, 0, None).sum()
    c = np.minimum(c, T)
    c = _waterfill_add(c, over, T)
    delta = target - c.sum()
    c = _waterfill_add(c, delta, T) if delta > 0 else _waterfill_drain(c, -delta)
    g = c.reshape(ep, E // ep)
    j = int(g.sum(1).argmax())
    if j:
        g[[0, j]] = g[[j, 0]]
    return g.reshape(-1).astype(np.int64)


def _assign(counts, T, topk):                               # helper.py:3021-3044
    order = np.argsort(-counts, kind="stable")
    flat = np.repeat(order, counts[order])
    if flat.size != T * topk:                               # rounding residue: pad/trim like a
        flat = np.resize(flat, T * topk)                    # best-effort fill (rare)
    return flat.reshape(topk, T).T


def _balanced_sel(T, E, topk):                              # helper.py:2780-2796
    stride = math.ceil(E / topk)
    ti = np.arange(T)[:, None].astype(np.float64)
    kj = np.arange(topk)[None, :].astype(np.float64)
    if T >= stride:
        sel = (ti + kj * stride) % E
    else:
        sel = (ti * stride / T + kj * stride) % E
    sel = sel.astype(np.int64)
    # duplicate ids in a row: topk of the one-hot softmax keeps each once and fills with the
    # lowest unused expert ids (ties).  Rare; handled approximately.
    return sel


def _stats(counts_local, tok0, topk, clamp_extra=0):
    c = counts_local.astype(np.int64).copy()
    if clamp_extra:
        c[0] += clamp_extra
    d = {"tok0": float(tok0), "pairs": float(c.sum()), "n_act": float((c > 0).sum()),
         "maxc": float(c.max() if c.size else 0)}
    for bm in BMS:
        d[f"t{bm}"] = float(np.ceil(c / bm).sum())
    return d


@functools.lru_cache(maxsize=None)
def workload(T, E, topk, ep, dist, draws=5):
    """Per-key token statistics on the measured rank (rank 0) for its E/ep local experts.

    std    : local token-expert pairs only (vLLM expert_map / TRT start..end expert / SGLang
             framework dispatcher drop remote pairs).
    clamp  : SGLang direct-Triton EP path: remote ids clamped to expert 0 with weight 0
             (COL:sglang/collect_moe.py:567-578), M = rank-0 tokens only.
    """
    T, E, topk, ep = int(T), int(E), int(topk), int(ep)
    El = E // ep
    acc_s, acc_c = [], []
    if dist in ("balanced", "uniform_bal"):
        sel = _balanced_sel(T, E, topk)
        it = [sel]
    else:
        alpha = float(dist.split("_")[-1])
        rng = np.random.default_rng(zlib.crc32(repr((T, E, topk, ep, dist)).encode()))
        it = []
        for _ in range(draws):
            cnt = _power_law_counts(rng, T, E, topk, ep, alpha)
            it.append(_assign(cnt, T, topk))
    acc_g = []
    for sel in it:
        loc = sel < El
        tok0 = int(loc.any(1).sum())
        cl = np.bincount(sel[loc], minlength=El)[:El]
        acc_s.append(_stats(cl, tok0, topk))
        acc_c.append(_stats(cl, tok0, topk, clamp_extra=int(tok0 * topk - cl.sum())))
        # Round 2: all experts' tiles (vLLM >=0.24 TritonExperts aligns over global E under EP and the
        # remote expert -1 tiles still launch: VLLM@v0.24.0 fused_moe.py:1425-1471, moe_align_block_size.py:97-101)
        cg = np.bincount(sel.ravel(), minlength=E)[:E]
        acc_g.append({f"g{bm}": float(np.ceil(cg / bm).sum()) for bm in BMS})
    out = {k: float(np.mean([a[k] for a in acc_s])) for k in acc_s[0]}
    out.update({k + "_c": float(np.mean([a[k] for a in acc_c])) for k in acc_c[0]})
    out.update({k: float(np.mean([a[k] for a in acc_g])) for k in acc_g[0]})
    return out


def _rowstats(keys: pd.DataFrame, draws=5):
    """keys: columns T,E,topk,ep,dist -> DataFrame of workload stats aligned to keys."""
    u = keys.drop_duplicates().reset_index(drop=True)
    st = pd.DataFrame([workload(*r, draws=draws) for r in u.itertuples(index=False)])
    u = pd.concat([u, st], axis=1)
    return keys.merge(u, on=list(keys.columns), how="left")


# ------------------------------------------------------------------------------------ helpers
def cdiv(a, b):
    return -(-np.asarray(a, dtype=np.float64) // b)


def occ_of(threads, smem, regs):
    """CTAs/SM from the three sm_90 limits (hopper_facts.yaml; occupancy.py reproduces the
    header; this is its first-order form): threads 2048, regs 64K, smem 228 KB (+1 KB/CTA)."""
    threads = np.asarray(threads, float)
    a = np.floor(THREADS_SM / threads)
    b = np.floor(REGS_SM / (threads * np.asarray(regs, float)))
    c = np.floor(SMEM_SM / (np.asarray(smem, float) + 1024))
    return np.clip(np.minimum(np.minimum(a, b), np.minimum(c, 32)), 1, 32)


class Acc:
    def __init__(self, n):
        self.n, self.frames = n, []

    def add(self, mask, alt=0, **kw):
        idx = np.nonzero(mask)[0] if mask is not None else np.arange(self.n)
        if not len(idx):
            return
        sub = {}
        for k, v in kw.items():
            if isinstance(v, np.ndarray) and v.ndim == 1 and len(v) == self.n:
                sub[k] = v[idx]
            elif isinstance(v, pd.Series):
                sub[k] = v.to_numpy()[idx]
            else:
                sub[k] = v
        f = launch.frame(idx, alt=alt, **sub)
        self.frames.append(f)

    def out(self):
        L = pd.concat(self.frames, ignore_index=True)
        num = [c for c in launch.NUM if c in L.columns]
        L[num] = L[num].astype(float)
        L["alt"] = L["alt"].astype(np.int64)
        return L


def small(A, mask, name, grid, total_cc, hbm, sfu=0.0, threads=256, l2=None, dep=1.0, graph=1,
          cite="", guessed=0, alt=0, host_ops=0.0):
    grid = np.maximum(1.0, np.asarray(grid, float))
    occ = min(32.0, THREADS_SM // threads)
    A.add(mask, alt=alt, name=name, grid=grid, occ=occ, u_cc=np.asarray(total_cc, float) / grid,
          u_sfu=np.asarray(sfu, float) / grid, hbm_bytes=hbm, l2_bytes=hbm if l2 is None else l2,
          dep=dep, graph=graph, cite=cite, guessed=guessed, host_ops=host_ops)


def ew(A, mask, name, elems, rbytes, wbytes, cc=2.0, sfu=0.0, threads=256, vec=8, graph=1, cite="",
       guessed=0, alt=0, dep=1.0, maxgrid=None, l2=None):
    elems = np.asarray(elems, float)
    grid = np.maximum(1.0, cdiv(elems, threads * vec))
    if maxgrid is not None:
        grid = np.minimum(grid, maxgrid)
    small(A, mask, name, grid, cc * elems, np.asarray(rbytes, float) + wbytes, sfu=sfu * elems,
          threads=threads, l2=l2, dep=dep, graph=graph, cite=cite, guessed=guessed, alt=alt)


def gemm(A, mask, name, *, m_tiles, BM, BN, K, N, n_act, a_rows, pairs, wb, ab, ob, tc,
         grid_total=None, occ=1.0, persistent=0, dep=2.0, graph=1, cite="", guessed=0, alt=0,
         cc_per_welem_tile=0.0, k_parts=1.0, extra_hbm=0.0, mma_v2=0.0, ilp=1.0, u_chain=0.0,
         u_gdep=0.0, cc_per_acc_k=0.0, BK=None, l2_a_rows=None, mma_rows=None, u_mchain=0.0, smem_tile=0.0, pack=False):
    """Grouped GEMM over the active experts: m_tiles row-tiles of BM (summed over experts),
    cdiv(N,BN) column tiles, full K.  Padding rows/cols count as tensor work (the MMA runs them).
    grid_total > units adds idle (early-exit) CTAs: per-unit work is the mean over all CTAs.
    Round 1: mma_v2 / ilp / u_chain / u_gdep are passed through (per unit, SCHEMA.md);
    cc_per_acc_k = CUDA-core ops per accumulator element per k-block (block-scale promotion);
    l2_a_rows: A rows actually fetched per n-tile (TMA per-group descriptors do not fetch the
    out-of-bound rows of a partial tile) instead of m_tiles*BM.
    Round 3c: mma_rows = token rows the MMA and promotion actually run (summed over experts) when a kernel skips
    whole warpgroups of a tile (DeepGEMM is_computation_valid); default m_tiles*BM."""
    m_tiles = np.asarray(m_tiles, float)
    n_tiles = cdiv(N, BN)
    work = np.maximum(m_tiles * n_tiles, 1.0)
    rows_mma = m_tiles * BM if mma_rows is None else np.asarray(mma_rows, float)
    flops = rows_mma * n_tiles * BN * np.asarray(K, float) * 2.0
    deq = m_tiles * n_tiles * BN * np.asarray(K, float) * cc_per_welem_tile
    if BK is not None:
        deq = deq + rows_mma * n_tiles * BN * cdiv(K, BK) * cc_per_acc_k
    if persistent:
        units = work * k_parts
        grid = np.minimum(units, SMS * occ)
    else:
        units = work if grid_total is None else np.maximum(grid_total, work)
        grid = units
        # idle CTAs return before the k-loop (fused_moe_kernel: pid_m*BM >= num_tokens_post_padded /
        # expert -1): their per-unit serial terms are 0, so the mean over all CTAs is chain*work/units
        u_chain = np.asarray(u_chain, float) * work / units
        u_gdep = np.asarray(u_gdep, float) * work / units
        u_mchain = np.asarray(u_mchain, float) * work / units
        smem_tile = np.asarray(smem_tile, float) * work / units
    hbm = (np.asarray(n_act, float) * N * K * wb + np.asarray(a_rows, float) * K * ab
           + np.asarray(pairs, float) * N * ob + extra_hbm)
    if l2_a_rows is None:
        l2 = m_tiles * n_tiles * (BM * K * ab + BN * K * wb) + np.asarray(pairs, float) * N * ob
    else:
        l2 = (n_tiles * np.asarray(l2_a_rows, float) * K * ab + m_tiles * n_tiles * BN * K * wb
              + np.asarray(pairs, float) * N * ob)
    u_cc = deq / units
    if persistent and pack:
        # Round 11 (C_PERSIST): one unit per resident CTA, its busiest tile loop (ceil(units / grid) tiles); per-tile
        # serial steps scale with the tiles it runs. The CTA is launched once: c_cta is paid per launch wave, not per tile
        r = cdiv(units, grid)
        flops = flops * r * grid / units
        u_cc = u_cc * r
        u_chain = np.asarray(u_chain, float) * r; u_gdep = np.asarray(u_gdep, float) * r
        u_mchain = np.asarray(u_mchain, float) * r; smem_tile = np.asarray(smem_tile, float) * r
        units = grid
    kw = {f"u_tc_{tc}": flops / units}
    A.add(mask, alt=alt, name=name, grid=grid, occ=occ, persistent=persistent, units=units,
          u_cc=u_cc, hbm_bytes=hbm, l2_bytes=np.maximum(l2, hbm), dep=dep, graph=graph,
          cite=cite, guessed=guessed, mma_v2=mma_v2, ilp=ilp, u_chain=u_chain, u_gdep=u_gdep, u_mchain=u_mchain, smem_bytes=smem_tile, **kw)


# ------------------------------------------------------------------------------------ row prep
def prep(df, T=None):
    d = {}
    d["T"] = df["num_tokens"].to_numpy(float) if T is None else T
    d["H"] = df["hidden_size"].to_numpy(float)
    d["E"] = df["num_experts"].to_numpy(float)
    d["k"] = df["topk"].to_numpy(float)
    d["tp"] = df["moe_tp_size"].to_numpy(float)
    d["ep"] = df["moe_ep_size"].to_numpy(float)
    d["I"] = np.floor(df["inter_size"].to_numpy(float) / d["tp"])
    d["El"] = np.floor(d["E"] / d["ep"])
    return d


def attach_stats(df, d, dist_col="distribution", E=None, ep=None, T=None, draws=5):
    keys = pd.DataFrame({"T": (df["num_tokens"] if T is None else pd.Series(T)).astype(np.int64).to_numpy(),
                         "E": (df["num_experts"] if E is None else pd.Series(E)).astype(np.int64).to_numpy(),
                         "topk": df["topk"].astype(np.int64).to_numpy(),
                         "ep": (df["moe_ep_size"] if ep is None else pd.Series(ep)).astype(np.int64).to_numpy(),
                         "dist": df[dist_col].astype(str).to_numpy()})
    st = _rowstats(keys, draws)
    for c in st.columns:
        if c not in ("T", "E", "topk", "ep", "dist"):
            d[c] = st[c].to_numpy(float)
    return d


WB = {"bfloat16": 2.0, "fp8": 1.0, "fp8_block": 1.0 + 4.0 / (128 * 128), "int4_wo": 0.5 + 2.0 / 128,
      "w4a16_mxfp4": 0.5 + 1.0 / 32}
TC = {"bfloat16": "bf16", "fp8": "fp8", "fp8_block": "fp8", "int4_wo": "bf16", "w4a16_mxfp4": "bf16"}
AB = {"bfloat16": 2.0, "fp8": 1.0, "fp8_block": 1.0, "int4_wo": 2.0, "w4a16_mxfp4": 2.0}
# Round 3b: MXFP8 MoE on sm90 at the BLIS pin is Humming, weight-only (fp8 e4m3 weights + one e8m0 scale per 32,
# bf16 activations): select_mxfp8_moe_backend tries FLASHINFER_TRTLLM, DEEPGEMM, FLASHINFER_CUTEDSL_BATCHED (all
# SM100-only for MXFP8 at 3b3ffc977c2a: experts/trtllm_fp8_moe.py:201-208, deep_gemm_moe.py:203-212,
# flashinfer_cutedsl_batched_moe.py:100-106), then prioritize_humming moves HUMMING ahead of MARLIN on cc 90
# (quantization/utils/humming/priority.py:11-48); HummingExperts accepts (kMxfp8Static, kMxfp8Dynamic) and runs it
# with unquantized activations (experts/fused_humming_moe.py:447-462,465-522,561-566); humming-kernels==0.1.20 is a
# pinned requirement (requirements/cuda.txt:32-33) (VLLM@3b3ffc977c2a:vllm/model_executor/layers/fused_moe/oracle/
# mxfp8.py:17-33,119-160). The Humming kernel source is not in the clones: priced with the Triton bf16 fused_moe
# structure (WGMMA bf16, pin bf16 configs) over 1-byte weights, guessed=1.
WB["w8a16_mxfp8"] = 1.0 + 1.0 / 32
TC["w8a16_mxfp8"] = "bf16"
AB["w8a16_mxfp8"] = 2.0


# ------------------------------------------------------------------------------------ Triton configs
def _git_show(repo, tag, path):
    try:
        return subprocess.run(["git", "-C", repo, "show", f"{tag}:{path}"], capture_output=True,
                              text=True, check=True, timeout=120).stdout
    except Exception:
        return None


@functools.lru_cache(maxsize=None)
def _git_ls(repo, tag, path):
    try:
        out = subprocess.run(["git", "-C", repo, "ls-tree", "-r", "--name-only", tag, path],
                             capture_output=True, text=True, check=True).stdout
        return out.split("\n")
    except Exception:
        return []


_CFG = None


def _cfg_cache():
    global _CFG
    if _CFG is None:
        _CFG = json.load(open(CFG_CACHE)) if os.path.exists(CFG_CACHE) else {}
    return _CFG


def build_config_cache(needed):
    """Snapshot the tuned fused_moe JSONs the rows can hit (needed: set of (fw, tag, E, N, dtype))."""
    cache = _cfg_cache()
    vllm, sgl = f"{SCR}/src-vllm/repo", f"{SCR}/src-sglang"
    for fw, tag, E, N, dt in sorted(needed):
        key = f"{fw}|{tag}|{E}|{N}|{dt}"
        if key in cache:
            continue
        hit = None
        if fw == "vllm":
            sel = {"bfloat16": "", "fp8": ",dtype=fp8_w8a8", "fp8_block": ",dtype=fp8_w8a8,block_shape=[128,128]"}[dt]
            p = f"vllm/model_executor/layers/fused_moe/configs/E={E},N={N},device_name=NVIDIA_H200{sel}.json"
            s = _git_show(vllm, tag, p) if p in _git_ls(vllm, tag, "vllm/model_executor/layers/fused_moe/configs") else None
            if s:
                hit = (p, json.loads(s))
        else:
            sel = {"bfloat16": "", "fp8_block": ",dtype=fp8_w8a8,block_shape=[128, 128]"}.get(dt, "")
            names = [x for x in _git_ls(sgl, tag, "python/sglang/srt/layers/moe")
                     if f"/E={E},N={N},device_name=NVIDIA_H200{sel}.json" in x and "/configs/triton_" in x]
            def ver(p):
                v = p.split("/configs/triton_")[1].split("/")[0]
                return tuple(int(t) for t in v.split("_"))
            for p in sorted(names, key=ver, reverse=True):            # newest-first fallback
                s = _git_show(sgl, tag, p)
                if s:
                    hit = (p, json.loads(s))
                    break
        if hit:
            js = {k: v for k, v in hit[1].items() if k != "triton_version"}
            cache[key] = {"file": f"{fw}@{tag}:{hit[0]}", "cfg": js}
        else:
            cache[key] = None
        print("cfg", key, "->", cache[key]["file"] if cache[key] else "default", file=sys.stderr, flush=True)
    json.dump(cache, open(CFG_CACHE, "w"), indent=0, sort_keys=True)
    return cache


SGL_TRITON = {"v0.5.10": (3, 5, 1), "v0.5.14": (3, 6, 0), "v0.5.20": (3, 7, 1), "v0.5.21": (3, 7, 1)}   # audit "versions"


def build_down_cache(needed):
    """Round 2: SGLang framework rows also load <name>_down.json for w2 (SGL@v0.5.21:python/sglang/srt/layers/moe/
    moe_runner/triton_utils/fused_moe_triton_config.py:54-177 get_moe_configs(down_moe=True): exact installed
    triton dir, then newest-first; absent -> the up config, no TMA; :264-330 try_get_optimal_moe_config, down
    BLOCK_SIZE_M forced to the up config's). needed: set of (tag, E, N, dtype)."""
    cache = _cfg_cache()
    sgl = f"{SCR}/src-sglang"
    for tag, E, N, dt in sorted(needed):
        key = f"sglang|{tag}|{E}|{N}|{dt}|down"
        if key in cache:
            continue
        sel = {"bfloat16": "", "fp8_block": ",dtype=fp8_w8a8,block_shape=[128, 128]"}.get(dt, "")
        names = [x for x in _git_ls(sgl, tag, "python/sglang/srt/layers/moe")
                 if x.endswith(f"/E={E},N={N},device_name=NVIDIA_H200{sel}_down.json") and "/configs/triton_" in x]
        def ver(p):
            return tuple(int(t) for t in p.split("/configs/triton_")[1].split("/")[0].split("_"))
        inst = SGL_TRITON.get(tag)
        order = sorted(names, key=lambda p: (ver(p) != inst, tuple(-v for v in ver(p))))
        hit = None
        for pth in order:
            txt = _git_show(sgl, tag, pth)
            if txt:
                hit = {"file": f"sglang@{tag}:{pth}", "cfg": json.loads(txt)}
                break
        cache[key] = hit
        print("cfg", key, "->", hit["file"] if hit else "up", file=sys.stderr, flush=True)
    json.dump(cache, open(CFG_CACHE, "w"), indent=0, sort_keys=True)
    return cache


def down_cfg(tag, M, E, N, dt):
    c = _cfg_cache().get(f"sglang|{tag}|{E}|{N}|{dt}|down")
    if not c:
        return None
    keys = sorted(int(k) for k in c["cfg"])
    m = min(keys, key=lambda x: abs(x - M))
    cfg = dict(c["cfg"][str(m)])
    cfg.setdefault("num_warps", 4)
    cfg.setdefault("num_stages", 3)
    return cfg, c["file"].split("/")[-1]


def _default_cfg(fw, tag, M, E, N, dt):
    if fw == "vllm":
        new = tag >= "v0.25.0"
        if dt == "fp8_block":                     # VLLM fused_moe.py get_default_config
            if new and M <= 8:
                bn, st = 64, (4 if M <= 4 else 3)
            else:
                bn, st = 128, 3
            return dict(BLOCK_SIZE_M=16 if M <= 64 else 64, BLOCK_SIZE_N=bn, BLOCK_SIZE_K=128,
                        GROUP_SIZE_M=1 if M <= 16 else 32, num_warps=4, num_stages=st)
        bm = 16 if M <= 32 else 32 if M <= 96 else 64 if M <= 512 else 128
        return dict(BLOCK_SIZE_M=bm, BLOCK_SIZE_N=64 if M <= 64 else 128,
                    BLOCK_SIZE_K=128 if (dt == "fp8" or M <= 64) else 64, GROUP_SIZE_M=16 if M // max(E, 1) > 128 else 1,
                    num_warps=4 if M <= 128 else 8, num_stages=4 if M <= 32 else 3)
    if dt == "fp8_block":                         # SGL fused_moe_triton_config.py:198-207
        return dict(BLOCK_SIZE_M=64, BLOCK_SIZE_N=128, BLOCK_SIZE_K=128, GROUP_SIZE_M=32, num_warps=4, num_stages=3)
    if M <= E:                                    # :208-221
        return dict(BLOCK_SIZE_M=16, BLOCK_SIZE_N=32, BLOCK_SIZE_K=64, GROUP_SIZE_M=1)
    return dict(BLOCK_SIZE_M=64, BLOCK_SIZE_N=64, BLOCK_SIZE_K=32, GROUP_SIZE_M=8)


JIT_FACTS = os.path.join(os.path.dirname(HERE), "lowering", "cubin_facts.yaml")


@functools.lru_cache(maxsize=None)
def _jit_moe_facts():
    """Compiled block-fp8 fused_moe_kernel facts (lowering/cubin_facts.yaml jit.kernels.moe_triton_fp8_block: sm_90a
    cubins built on the fork's CI through each engine's own launch code). Key (fw, compiler, BM, BN, BK, warps, stages,
    gemm) and (fw, None, ...) -> dict(regs, smem, slots, v2): smem = static + dynamic bytes; slots = non-MMA SASS
    instructions per warp in the k-loop (mma_loop.instructions - mma); v2 = 1 when the tensor-core SASS is mma.sync
    (HMMA: BLOCK_SIZE_M 8 and BLOCK_SIZE_K 32 configs upcast fp8), 0 for wgmma (QGMMA). Registers and the k-loop depend on the config
    (constexprs), not the shape (N, K, strides are runtime ints)."""
    import yaml
    out = {}
    for e in yaml.safe_load(open(JIT_FACTS))["jit"]["kernels"].get("moe_triton_fp8_block", []):
        if "regs" not in e or "config" not in e:
            continue
        c, ml = e["config"], e.get("mma_loop") or {}
        fw = e["engine"].split("-")[0]
        comp = e.get("compiler", "").split(" ")[-1]
        v = dict(regs=float(e["regs"]), smem=float(e.get("smem_static", 0) + e.get("smem_dynamic", 0)),
                 slots=float(ml["instructions"] - ml["mma"]) if ml.get("instructions") else None,
                 v2=1.0 if "mma.sync" in str(e.get("mma_kind", "")) else 0.0)
        k = (c["BLOCK_SIZE_M"], c["BLOCK_SIZE_N"], min(c["BLOCK_SIZE_K"], 128), c["num_warps"], c["num_stages"],
             e["shape"]["gemm"])
        for kk in ((fw, comp) + k, (fw, None) + k):
            old = out.get(kk)
            out[kk] = v if old is None else {f: max(old[f], v[f]) if old[f] is not None and v[f] is not None
                                             else (old[f] if v[f] is None else v[f]) for f in v}
    return out


def _triton_compiler(fw, ver):
    """Triton the engine image ran: torch 2.11 -> 3.6.0 (vLLM 0.24/0.25, SGLang 0.5.14), torch 2.13 -> 3.7.1 (vLLM 0.30/
    0.31, SGLang 0.5.20/0.5.21) (pytorch@v2.11.0/v2.13.0 .ci/docker/triton_version.txt); others: nearest by config."""
    v = tuple(int(x) for x in str(ver).lstrip("v").split(".")[:3] if x.isdigit())
    if fw == "vllm":
        return "3.7.1" if v >= (0, 30) else "3.6.0" if v >= (0, 24) else None
    return "3.7.1" if v >= (0, 5, 20) else "3.6.0" if v >= (0, 5, 14) else None


def jit_lookup(fw, ver, BM, BN, BK, W, S, gemm):
    """Per row: (regs, smem, slots, v2) arrays from _jit_moe_facts, NaN where no compiled config matches."""
    F = _jit_moe_facts()
    n = len(BM)
    out = np.full((4, n), np.nan)
    for i in range(n):
        k = (int(BM[i]), int(BN[i]), int(BK[i]), int(W[i]), int(S[i]), gemm)
        v = F.get((fw, _triton_compiler(fw, ver[i])) + k) or F.get((fw, None) + k)
        if v:
            out[:, i] = (v["regs"], v["smem"], np.nan if v["slots"] is None else v["slots"], v["v2"])
    return out


def triton_cfg(fw, tag, M, E, N, dt):
    c = _cfg_cache().get(f"{fw}|{tag}|{E}|{N}|{dt}")
    if c:
        keys = sorted(int(k) for k in c["cfg"])
        m = min(keys, key=lambda x: abs(x - M))
        cfg = dict(c["cfg"][str(m)])
        src = c["file"].split("/")[-1]
    else:
        cfg, src = _default_cfg(fw, tag, M, E, N, dt), "default"
    cfg.setdefault("num_warps", 4)
    # Round 2: SGLang passes **config to the kernel launch; a config without num_stages gets Triton's default 3
    # (audit: the round-1 value 2 was a guess)
    cfg.setdefault("num_stages", 3)
    return cfg, src


FW_TAG = {"0.19.0": "v0.19.0", "0.19.1": "v0.19.1", "0.24.0": "v0.24.0", "0.25.0": "v0.25.0", "0.30.0": "v0.30.0",
          "0.31.0": "v0.31.0", "0.5.10": "v0.5.10", "0.5.14": "v0.5.14", "0.5.20": "v0.5.20", "0.5.21": "v0.5.21",
          "0.5.6.post2": "v0.5.6.post2"}


# ------------------------------------------------------------------------------------ families
def _shape_keys(df):
    return list(zip(df["hidden_size"].astype(int), df["inter_size"].astype(int), df["num_experts"].astype(int),
                    df["topk"].astype(int)))


def relu2_mask(df):
    return np.array([s in RELU2_SHAPES for s in _shape_keys(df)])


def vllm_router_kind(df):
    """Router per row for the vLLM >=0.24 FusedMoE collectors (VLLM_ROUTER); 0.19 rows: none (topk outside)."""
    kind = np.array([VLLM_ROUTER.get(s, ("softmax", 1))[0] for s in _shape_keys(df)], object)
    ng = np.array([VLLM_ROUTER.get(s, ("softmax", 1))[1] for s in _shape_keys(df)], float)
    v19 = df["version"].astype(str).str.startswith("0.19").to_numpy()
    kind[v19] = "none"
    return kind, ng


TRT_DSV3 = None


def trt_router_kind(df, E=None):
    """TRT routing per row: rc29 DeepSeekV3-declared shapes -> fused noaux_tc (C_ROUTE_T29); else
    Renormalize with the tag's torch-path threshold (C_ROUTE_T)."""
    tag = df["version"].astype(str).to_numpy()
    E = df["num_experts"].to_numpy(float) if E is None else np.asarray(E, float)
    k = df["topk"].to_numpy(float)
    rc10 = np.array([t.endswith("rc10") for t in tag])
    torch_path = np.where(rc10, (E > 128) | (k > 8), (E > 512) | (k > 16))
    kind = np.where(torch_path, "torch", "renorm").astype(object)
    dsv3 = _trt_dsv3_shapes()
    rc29 = np.array([t.endswith("rc29") for t in tag])
    decl = np.array([s in dsv3 for s in _shape_keys(df)])
    kind[rc29 & decl] = "noaux_tc"
    return kind


@functools.lru_cache(maxsize=None)
def _trt_dsv3_shapes():
    """Shapes whose case YAML at AISim@3c6b058f declares sglang_moe_routing_method_type DeepSeekV3
    (collect_moe.py@3c6b058f:543-566 _declared_moe_routing)."""
    return frozenset(s for s, v in _case_moe("aisim", "3c6b058f").items()
                     if any(e.get("sglang_moe_routing_method_type") == "DeepSeekV3" for e in v))


CASE_CACHE = os.path.join(SCR, "moe_case_shapes.json")   # generated snapshot of the case YAMLs read below


@functools.lru_cache(maxsize=None)
def _case_moe(repo, commit):
    """{(H,I,E,k): [case entries]} from the model case YAMLs at a collector commit (snapshot in CASE_CACHE)."""
    import yaml
    snap = json.load(open(CASE_CACHE)) if os.path.exists(CASE_CACHE) else {}
    key0 = f"{repo}|{commit}"
    if key0 not in snap:
        if repo == "aisim":
            rp, root = f"{SCR}/aisim-src/repo", "python/aisimulate/collector/cases/models"
        else:
            rp, root = f"{SCR}/src-aic", "collector/cases/models"
        ent = []
        for f in _git_ls(rp, commit, root):
            if not f.endswith(".yaml"):
                continue
            try:
                y = yaml.safe_load(_git_show(rp, commit, f) or "") or {}
            except Exception:
                continue
            mv = (y.get("model_case_values") or {}).get("moe") or []
            for c in ([mv] if isinstance(mv, dict) else mv):
                try:
                    k = [int(c["hidden_size"]), int(c["inter_size"]), int(c["num_experts"]), int(c["topk"])]
                except Exception:
                    continue
                ent.append([k, {kk: vv for kk, vv in c.items() if kk.startswith("sglang_moe") or kk == "frameworks"
                                and not isinstance(vv, dict)}])
        snap[key0] = ent
        json.dump(snap, open(CASE_CACHE, "w"), default=str)
    out = {}
    for k, c in snap[key0]:
        out.setdefault(tuple(k), []).append(c)
    return out


def _router(A, d, mask, fw, graph=1, T=None, E=None, alt=0, cite=None, kind=None, ng=None):
    """Routing launches. kind (per row): vllm softmax/grouped/bias/llama4/gemma4/none; trtllm renorm/torch/noaux_tc;
    sglang softmax (select_experts topk_softmax) / grouped (framework biased grouped TopK)."""
    T = d["T"] if T is None else T
    E = d["E"] if E is None else E
    k = d["k"]
    n = len(k)
    elems = T * E
    if mask is None:
        mask = np.ones(n, bool)
    if kind is None:
        kind = np.full(n, "renorm" if fw == "trtllm" else "softmax", object)
    kind = np.asarray(kind, object)
    ng = np.ones(n) if ng is None else np.asarray(ng, float)
    if fw == "trtllm":
        m = mask & (kind == "renorm")
        small(A, m, "renorm_routing", cdiv(T, 4), elems * (3 + k), T * E * 2 + T * k * 8,
              sfu=T * k, threads=128, graph=graph, cite=C_ROUTE_T, alt=alt)
        m = mask & (kind == "torch")
        small(A, m, "torch_topk", cdiv(T, 1), elems * (3 + k), T * E * 2 + T * k * 6, threads=256,
              graph=graph, cite=C_ROUTE_T, alt=alt, guessed=1)
        ew(A, m, "topk_idx_cast", T * k, T * k * 8, T * k * 4, graph=graph, cite=C_ROUTE_T, alt=alt)
        ew(A, m, "topk_val_cast", T * k, T * k * 2, T * k * 4, cc=1, graph=graph, cite=C_ROUTE_T, alt=alt)
        ew(A, m, "softmax", T * k, T * k * 4, T * k * 4, sfu=1.0, cc=4, graph=graph, cite=C_ROUTE_T, alt=alt)
        m = mask & (kind == "noaux_tc")
        small(A, m, "noaux_tc", T, elems * (4 + k), T * E * 4 + E * 4 + T * k * 8, sfu=elems, threads=256,
              graph=graph, cite=C_ROUTE_T29, alt=alt, guessed=1)
        ew(A, m, "topk_idx_cast", T * k, T * k * 4, T * k * 4, cc=0, graph=graph, cite=C_ROUTE_T29, alt=alt)
        return
    m = mask & (kind == "softmax")
    small(A, m, "topk_softmax", cdiv(T, 4), elems * (3 + 2 * k), T * E * 2 + T * k * 8, sfu=elems,
          threads=128, graph=graph, cite=cite or C_TOPK_V, alt=alt)
    if fw == "sglang":
        m = mask & (kind == "grouped")
        # biased grouped / sigmoid TopK (framework TopK layer, fp32 logits): one fused gate kernel per token
        small(A, m, "biased_grouped_topk", T, elems * (4 + k), T * E * 4 + E * 4 + T * k * 8, sfu=elems,
              threads=256, graph=graph, guessed=1,
              cite="SGL@<tag>:python/sglang/srt/layers/moe/topk.py (TopK.forward_cuda -> biased_grouped_topk / moe_fused_gate)",
              alt=alt)
        return
    m = mask & (kind == "grouped")
    small(A, m, "grouped_topk", T, elems * (4 + k), T * E * 4 + E * 4 + T * k * 8, sfu=elems, threads=256,
          graph=graph, alt=alt,
          cite="VLLM@<tag>:vllm/model_executor/layers/fused_moe/router/grouped_topk_router.py:80-110 (fused_grouped_topk, "
               "VLLM_USE_FUSED_MOE_GROUPED_TOPK default) -> csrc/libtorch_stable/moe/grouped_topk_kernels.cu:925-975 "
               "(grid=num_tokens, block=E-sized single group or n_group*32)")
    m = mask & (kind == "bias")
    small(A, m, "fused_topk_bias", cdiv(T, 4), elems * (4 + 2 * k), T * E * 4 + E * 4 + T * k * 8, sfu=elems,
          threads=128, graph=graph, alt=alt, guessed=1,
          cite="VLLM@<tag>:vllm/model_executor/layers/fused_moe/router/fused_topk_bias_router.py:27-131,159-237 "
               "(one fused topk kernel with correction bias: topk_sigmoid / topk_*softplus_sqrt)")
    m = mask & (kind == "gemma4")
    small(A, m, "gemma4_routing_triton", cdiv(T, 4), elems * (3 + 2 * k), T * E * 2 + T * k * 8, sfu=elems,
          threads=128, graph=graph, alt=alt, guessed=1,
          cite="VLLM@<tag>:vllm/model_executor/models/gemma4.py gemma4_fused_routing_kernel_triton (one Triton launch)")
    m = mask & (kind == "llama4")
    c4 = ("VLLM@<tag>:vllm/model_executor/models/llama4.py:75-84 (fast_topk, .float(), sigmoid, idx .to(int32)); "
          "prepare_finalize/no_dp_ep.py:68-74 (a1 * topk_weights.to(a1.dtype))")
    small(A, m, "llama4_topk", T, elems * 2, T * E * 2 + T * k * 10, threads=256, graph=graph, alt=alt, cite=c4)
    ew(A, m, "llama4_score_float", T * k, T * k * 2, T * k * 4, cc=0, graph=graph, alt=alt, cite=c4)
    ew(A, m, "llama4_sigmoid", T * k, T * k * 4, T * k * 4, sfu=1.0, cc=2, graph=graph, alt=alt, cite=c4)
    ew(A, m, "llama4_idx_cast", T * k, T * k * 8, T * k * 4, cc=0, graph=graph, alt=alt, cite=c4)
    ew(A, m, "router_w_cast", T * k, T * k * 4, T * k * 2, cc=0, graph=graph, alt=alt, cite=c4)
    ew(A, m, "apply_router_weight_on_input", T * d["H"], T * d["H"] * 2 + T * 2, T * d["H"] * 2, cc=1, graph=graph,
       alt=alt, cite=c4)


def _align(A, d, mask, numel, Eg, BM, graph=1, cite=C_ALIGN_V, alt=0):
    numel = np.asarray(numel, float)
    if mask is None:
        mask = np.ones(len(numel), bool)
    mpad = numel + Eg * (BM - 1)
    mpad = np.where(numel < Eg, np.minimum(numel * BM, mpad), mpad)
    sm = (numel < 1024) & (Eg <= 64)
    small(A, mask & sm, "moe_align_small", 1, numel * 4 + mpad, numel * 4 + mpad * 4 + Eg * 8, threads=1024,
          dep=4, graph=graph, cite=cite, alt=alt)
    small(A, mask & ~sm, "moe_align", 2, numel * 4 + mpad + Eg * 16, numel * 4 + mpad * 4 + Eg * 8, threads=1024,
          dep=4, graph=graph, cite=cite, alt=alt)
    small(A, mask & ~sm, "count_and_sort", np.minimum(cdiv(numel, 256), 65535), numel * 6, numel * 12, threads=256,
          dep=2, graph=graph, cite=cite, alt=alt)
    return mpad


def _act(A, mask, rows, I, gated, out_b, graph=1, cite="", alt=0, name="silu_and_mul", relu2_torch=False):
    """Gated: one act_and_mul kernel. Non-gated relu2 on the vLLM / SGLang Triton paths runs two torch ops
    (VLLM@v0.24.0 fused_moe/activation.py:167-169 relu_ + square; SGL@v0.5.14 triton_utils/fused_moe.py:673-674
    square(relu)); in TRT/FlashInfer CUTLASS doActivation it is one kernel either way."""
    gated = np.broadcast_to(np.asarray(gated, bool), np.shape(rows) if np.ndim(rows) else (A.n,))
    n_in = rows * I * np.where(gated, 2.0, 1.0)
    m_all = np.ones(A.n, bool) if mask is None else mask
    if not relu2_torch:
        ew(A, m_all, name, rows * I, n_in * 2, rows * I * out_b, cc=6, sfu=2, graph=graph, cite=cite, alt=alt)
        return
    ew(A, m_all & gated, name, rows * I, n_in * 2, rows * I * out_b, cc=6, sfu=2, graph=graph, cite=cite, alt=alt)
    ew(A, m_all & ~gated, "relu_", rows * I, rows * I * 2, rows * I * 2, cc=1, graph=graph, cite=cite, alt=alt)
    ew(A, m_all & ~gated, "square", rows * I, rows * I * 2, rows * I * out_b, cc=1, graph=graph, cite=cite, alt=alt)


def _quant_group(A, mask, rows, K, graph=1, cite="", alt=0, name="per_token_group_quant_fp8", guessed=0):
    # 1x128 groups: read bf16, write fp8 + fp32 scale per group
    ew(A, mask, name, rows * K, rows * K * 2, rows * K * (1 + 4.0 / 128), cc=5, graph=graph, cite=cite,
       alt=alt, guessed=guessed)


C_SC1X128 = ("Round 3c. FI@v0.6.12/v0.6.13/v0.6.18 (identical) and TRT@v1.3.0rc10/rc20/rc29 (identical): "
             "csrc/nv_internal/tensorrt_llm/kernels/cutlass_kernels/fp8_blockscale_gemm/fp8_blockscale_gemm_kernel.cuh "
             "(FI line numbers) :1517-1534 fp8_grouped_gemm_run internal_quantize_a: scale_1x128_kernel<UseBinarySearch>, "
             "256 threads, grid min(num_SMs, cdiv(max_shape_m*cdiv(K,128), 8)); binary search iff "
             "max_shape_m*nk/(8*grid) <= E_l/log2(E_l); :895-1000 kernel: one warp per 1x128 group, grid-stride over all "
             "groups, per iteration 4 scalar 64 B loads (input_line[lane]) -> 5-round __shfl_xor __hmax reduction "
             "(warpReduceSum<bf16> :108-114) -> 4 stores; no __restrict__ and no unroll, so the next iteration's loads "
             "stay behind this iteration's stores: one unpipelined round trip + 5 dependent shuffles per iteration; "
             "expert walk in smem (linear: once over E_l; binary: log2(E_l) per expert crossing). cubin "
             "flashinfer_trtllm_scale_1x128 (cubin_facts.yaml): 28-39 regs, no frame. max_shape_m is the workspace maximum "
             "(fp8_blockscale_gemm.cu:219, monotone across calls): taken = this call's rows")
C_DG_TILE = ("Round 3c, per persistent tile: B scales __ldg -> st_shared by the math WGs then NamedBarrier sync before the "
             "k-loop (1 unpipelined global round trip + 1 step); epilogue STSM -> NamedBarrier -> TMA store -> "
             "cp.async.bulk.wait_group.read 0 (2 steps). FI@v0.6.13:csrc/nv_internal/tensorrt_llm/deep_gemm/"
             "fp8_gemm_impl.cuh:262-285,384-400; DeepGEMM sgl-project@ffe2b6b9:deep_gemm/include/deep_gemm/impls/"
             "sm90_fp8_gemm_1d2d.cuh:213-223,331-334,383 (lazy store wait + 2 syncs); cute tma_store_wait = "
             "cp.async.bulk.wait_group.read (CUTLASS v4.9.0 include/cute/arch/copy_sm90_tma.hpp:1248-1254)")


C_SMEM_TMAWS = ("Round 3x smem_bytes (SCHEMA.md), per tile: per 128 B of K, TMA writes the full A box (OOB rows "
                "zero-filled in smem: the box is written whole) and the B box, and each consumer warpgroup's wgmma reads "
                "its 64-row A slice and the whole B tile from smem; epilogue = accumulators st.shared + TMA-store read of "
                "BM x BN x out bytes. FI/TRT CUTLASS TMA-WS grouped: KernelPtrArrayTmaWarpSpecializedCooperative "
                "(launchers/moe_gemm_tma_ws_launcher.inl:436-442; 2 consumer WGs split M), SS wgmma, TMA epilogue; "
                "DeepGEMM: FI@v0.6.13 deep_gemm/fp8_gemm_impl.cuh:205-240 (TMA A, scales_a, B per stage), :316-338 "
                "(make_smem_desc A slice per math WG + B), :365-400 (STSM + TMA store); sgl-project DeepGEMM@ffe2b6b9 "
                "sm90_fp8_gemm_1d2d.cuh:160-190,250-290,340-383 (same; scales_a BM x 4 B per stage)")


def _smem_tile(Ma, Nb, K_bytes, wgs, epi_bytes, sfa=0.0):
    """smem bytes of one output tile (C_SMEM_TMAWS): A operand tile Ma rows (the side the math WGs split), B operand
    Nb rows, K_bytes of K per row; sfa = per-k-block A-scale bytes (TMA write + ld.shared)."""
    kb = cdiv(np.asarray(K_bytes, float), 128.0)
    Ma = np.asarray(Ma, float); Nb = np.asarray(Nb, float); wgs = np.asarray(wgs, float)
    per_k = 128.0 * ((Ma + Nb) + (Ma + wgs * Nb)) + 2.0 * np.asarray(sfa, float)
    return kb * per_k + 2.0 * np.asarray(epi_bytes, float)


C_PTR_ARRAY = ("Round 3x per-tile fixed work on the consumer path of the CUTLASS ptr-array grouped kernel "
               "(CUTLASS v4.4.0, FI@v0.6.13 3rdparty/cutlass = v4.4.0-30-gb46b16d0): kernel/"
               "sm90_gemm_array_tma_warpspecialized_cooperative.hpp:961-1021 - on every group change the consumer WGs "
               "acquire the epilogue store tensormap (fence.proxy.tensormap acquire, 1 round trip) before the TMA store, "
               "then rewrite it for the next group: ptr_D/stride loads (1) and tensormap.cp_fenceproxy release to global "
               "(1) -> 3 unpipelined round trips; +1 for the per-group alpha (fp8 per-expert dequant scale) in the "
               "epilogue. The producer's A/B descriptor update (:698-720; collective/"
               "sm90_mma_array_tma_gmma_ss_warpspecialized.hpp:716-756: ptr loads, tensormap.replace, release, acquire, "
               "descriptor fetch) runs ahead of the consumers and is hidden. kernel/sm90_tile_scheduler_group.hpp:"
               "334-372: each warp walks the groups 32 at a time (1 load + 5 shuffle prefix + ballot per step). "
               "Epilogue: NamedBarrier + store-read wait (2 steps) per tile. Group changes per CTA = min(tiles per CTA, "
               "active experts) (raster AlongN, linear stride gridDim)")


def _ptr_array_chain(work, nact, El, extra=0.0):
    work = np.maximum(np.asarray(work, float), 1.0)
    tpc = work / np.minimum(work, float(SMS))
    gch = np.minimum(tpc, np.maximum(np.asarray(nact, float), 1.0))
    steps = cdiv(np.maximum(np.asarray(El, float), 1.0), 32.0)
    return dict(u_gdep=(gch * (3.0 + np.asarray(extra, float)) + steps) / tpc, u_chain=2.0 + 7.0 * steps / tpc)


R11_PACK, R11_SLOTS = False, False   # Round 11 (a) C_PERSIST, (b) C_DG_SLOTS: not kept (ITERATIONS.md Round 11 results); r10a lowering


C_PERSIST = ("Round 11: a persistent kernel launches min(tiles, SMs x occ) CTAs once; each loops over its tiles with the "
             "per-tile scheduler / prologue / epilogue steps the lowering states (u_chain, u_gdep). The launch-form c_cta "
             "(per-wave CTA scheduling + prologue/epilogue) is paid per wave of CTAs, i.e. once, not once per tile round: "
             "the unit is the busiest CTA's tile loop (ceil(tiles / CTAs) tiles), gemm(pack=True)")


C_DG_LOCK = ("Round 7, compiled: FI@v0.6.13 deep_gemm fp8_gemm_kernel GroupedWithOffset, sm_90a (lowering/cubin_facts.yaml jit "
             "moe_fi_deepgemm_fp8_block, fork CI run 50404956492): block_m 64 1 math WG, 232 regs, 8 stages; block_m 128 2 math "
             "WGs, 168 regs (setmaxnreg 232/40), 5 stages. Per stage and per math WG the same code: mbarrier wait on the stage "
             "full barrier, WARPGROUP.ARRIVE, 4 QGMMA.64x128x32, WARPGROUP.DEPBAR 0, empty arrive, 2 FMUL + 64 FFMA promotion; "
             "the next QGMMA rewrites the promoted accum registers, so it waits for the promotion. Both WGs wait on the same "
             "full-barrier phase with identical work and re-align at the per-tile NamedBarrier (fp8_gemm_impl.cuh:284): "
             "lockstep, their MMAs share the tensor pipe and their drains and promotions coincide -> ilp 1, nk drains on u_chain")


C_DG_DRAIN = ("Round 8, compiled (same kernels as C_DG_LOCK): per stage and math WG the k-loop is mbarrier wait, ARRIVE, "
              "4 QGMMA, WARPGROUP.DEPBAR.LE 0, empty arrive, 2 FMUL + 64 FFMA: one drain per k-block (5 per 5-stage unroll, 8 per "
              "8-stage), no other blocking wait; TMA loads are issued by the producer warp, so neither the drain nor the promotion "
              "waits on a load once the stage is full. The drain returns when this WG's 4 QGMMA (both WGs' 8 in lockstep) have "
              "run on the tensor pipe: that time is the unit's tc, so the drain is a dependent MMA k-step (u_mchain, max with the "
              "pipe time), not an added on-chip step (u_chain, which double-counted it). Promotion: 2 WGs x 4 warps x 64 FFMA "
              "over 4 SM sub-partitions = 128 issue cycles per k-block = 128x128 acc x 2 ops at the FP32 rate (cc_per_acc_k 2), "
              "serial with the MMA (ilp 1)")

def _dg_kchain(wgs, nk, gdep, lockstep=False):
    """DeepGEMM-family k-loop (FI fp8_gemm_impl.cuh:316-354, sgl DeepGEMM sm90_fp8_gemm_1d2d.cuh:250-310): per k-block
    each math WG issues its WGMMA batch, warpgroup_wait<0>, then promotes. With 2 math WGs (BLOCK_M 128) that drift,
    one WG's drain + promote runs under the other's WGMMA on the shared tensor pipe -> the nk drains are u_mchain
    (overlap the pipe time, SCHEMA.md); with 1 math WG (BLOCK_M 64) nothing hides them -> u_chain. Plus the per-tile
    steps of C_DG_TILE (3 on-chip, gdep global).
    Round 7 (C_DG_LOCK): lockstep=True for the FlashInfer / TRT-LLM deep_gemm port, whose compiled block_m 128 k-loop gates
    both math WGs on the same full barrier per stage: no drift, the drains stay on u_chain. SGLang DeepGEMM (lower_deepep)
    keeps the drift reading (its kernel is not compiled here)."""
    nk = np.asarray(nk, float)
    if lockstep:
        # Round 8 (C_DG_DRAIN): the drain waits on the MMAs its own warpgroup(s) just issued, whose time is already the
        # unit's tensor-pipe work (per_unit); it adds no step of its own -> u_mchain (max with the pipe time). ilp stays
        # 1: the promotion FFMA follows the drain with the tensor pipe idle (lockstep), so tc + cc still add.
        return dict(u_chain=0.0 * nk + 3.0, u_mchain=nk, u_gdep=gdep)
    two = np.asarray(wgs, float) >= 2
    return dict(u_chain=np.where(two, 0.0, nk) + 3.0, u_mchain=np.where(two, nk, 0.0), u_gdep=gdep)


def _scale_1x128_grouped(A, mask, rows, K, El, graph=1, cite="", alt=0):
    """FI/TRT moeGemm internal_quantize_a (C_SC1X128): units = warps (grid*8, 8 resident per SM, one CTA per SM),
    each a serial chain of `it` iterations of one round trip + 5 shuffle rounds."""
    rows = np.asarray(rows, float)
    nk = cdiv(K, 128)
    El = np.maximum(np.asarray(El, float), 1.0)
    groups = np.maximum(rows * nk, 1.0)
    nb = np.minimum(float(SMS), cdiv(cdiv(rows, 4) * 4 * nk, 8))
    nw = np.maximum(nb, 1.0) * 8.0
    it = cdiv(groups, nw)
    l2E = np.ceil(np.log2(np.maximum(El, 2.0)))
    binary = rows * nk / nw <= El / l2E
    walk = np.where(binary, np.minimum(it, El) * l2E, El)
    hbm = rows * K * 2 + rows * K + rows * nk * 4 + El * 8
    A.add(mask, alt=alt, name="scale_1x128_kernel", grid=nw, occ=8.0, units=nw, u_cc=it * 128 * 5.0,
          hbm_bytes=hbm, l2_bytes=hbm, u_gdep=it, u_chain=5.0 * it + walk, dep=1.0, graph=graph, cite=cite,
          guessed=0)


# ---------- Triton fused_moe (vLLM, SGLang)
SGL_CASES = {"0.5.14": ("src-aic", "e23be5a79"), "0.5.20": ("aisim", "5c0f54a5"), "0.5.21": ("aisim", "5c0f54a5")}
_FW_KEYS = ("sglang_moe_routing_method_type", "sglang_moe_num_expert_group", "sglang_moe_topk_group",
            "sglang_moe_routed_scaling_factor")


def _sgl_case_flags(ver, shape):
    """(framework_layer, biased/grouped TopK) for a Triton-backend shape from the case YAML at the producing
    collector: use_framework_layer = scoring_func != softmax or routing_method_type / routed_scaling_factor /
    num_expert_group / topk_group set or not renormalize or correction bias or apply_router_weight_on_input
    (src-aic@e23be5a79:collector/sglang/collect_moe.py:1069-1081; AISim@5c0f54a5 :1509-1521).
    0.5.10 (src-aic@af05a670a) has no framework path: every row is the direct call."""
    if ver not in SGL_CASES:
        return False, False
    ents = _case_moe(*SGL_CASES[ver]).get(tuple(int(x) for x in shape), [])
    fw = grp = False
    for c in ents:
        f = (any(c.get(x) is not None for x in _FW_KEYS) or c.get("sglang_moe_scoring_func", "softmax") != "softmax"
             or c.get("sglang_moe_renormalize", True) is False or bool(c.get("sglang_moe_has_correction_bias"))
             or bool(c.get("sglang_moe_apply_router_weight_on_input")))
        fw |= f
        grp |= bool(c.get("sglang_moe_has_correction_bias")) or c.get("sglang_moe_scoring_func", "softmax") != "softmax"
    return fw, grp


def sgl_framework(df):
    ver = df["version"].astype(str).to_numpy()
    dt = df["moe_dtype"].astype(str).to_numpy()
    out = np.zeros(len(df), bool); grp = np.zeros(len(df), bool)
    for i, (v, s) in enumerate(zip(ver, _shape_keys(df))):
        out[i], grp[i] = _sgl_case_flags(v, s)
    # quantised modes always take the framework layer at 0.5.14+ (collect_moe.py@e23be5a79:1070)
    q = np.isin(dt, ["int4_wo", "w4a16_mxfp4"]) & (ver != "0.5.10")
    return out | q, grp


def lower_triton(df, d, fw, ks):
    n = len(df)
    A = Acc(n)
    dt = df["moe_dtype"].astype(str).to_numpy().copy()
    vs = df["version"].astype(str).to_numpy()
    ver = df["version"].astype(str).map(FW_TAG).to_numpy()
    H, I, E, El, k, T, ep = d["H"], d["I"], d["E"], d["El"], d["k"], d["T"], d["ep"]
    graph = 1
    relu2 = relu2_mask(df)
    v19 = (ver < "v0.24.0") if fw == "vllm" else np.zeros(n, bool)
    s10 = (vs == "0.5.10") if fw == "sglang" else np.zeros(n, bool)
    # Round 2: gated follows what each collector ran: vLLM >=0.24 builds FusedMoE with the model's activation
    # (relu2_no_mul for nemotron_h, collect_moe.py@d5bad971c:96-101); SGLang 0.5.14+ passes sglang_moe_is_gated
    # (collect_moe.py@e23be5a79:283,817); vLLM 0.19 fused_experts and SGLang 0.5.10 use the default gated silu.
    gated = ~relu2 | v19 | s10
    direct_clamp = np.zeros(n, bool)
    fwk = np.zeros(n, bool); grp = np.zeros(n, bool)
    if fw == "sglang":
        fwk, grp = sgl_framework(df)
        direct_clamp = (~fwk) & (ep > 1)
        # w4a16_mxfp4 on the TRITON runner: MXFP4 weights upcast to bf16 at load (SGL@v0.5.14
        # quantization/mxfp4.py:861-880; v0.5.21 :1095-1112,1427-1430) -> plain bf16 fused_moe with bias + clamped swiglu
        dt[dt == "w4a16_mxfp4"] = "bfloat16"
    hum = dt == "w8a16_mxfp8"                                   # Round 3b: Humming W8A16 (see WB note), bf16 configs
    dt_cfg = np.where(hum, "bfloat16", dt)
    M = np.where(direct_clamp, d["tok0"], T)                    # tokens the kernel sees
    pairs = np.where(direct_clamp, d["pairs_c"], d["pairs"])
    nact = np.where(direct_clamp, d["n_act_c"], d["n_act"])
    numel = M * k
    # config per row (unique keys)
    key = pd.DataFrame({"tag": ver, "M": M.astype(np.int64), "E": El.astype(np.int64), "N": I.astype(np.int64), "dt": dt_cfg})
    u = key.drop_duplicates()
    rows = []
    for r in u.itertuples(index=False):
        cfg, src = triton_cfg(fw, r.tag, int(r.M), int(r.E), int(r.N), r.dt)
        rows.append((cfg["BLOCK_SIZE_M"], cfg["BLOCK_SIZE_N"], cfg["BLOCK_SIZE_K"], cfg["num_warps"], cfg["num_stages"], src))
    u = pd.concat([u.reset_index(drop=True), pd.DataFrame(rows, columns=["BM", "BN", "BK", "W", "S", "src"])], axis=1)
    m = key.merge(u, on=list(key.columns), how="left")
    BM, BN, BK, W, S = (m[c].to_numpy(float) for c in ("BM", "BN", "BK", "W", "S"))
    BK = np.where(dt == "fp8_block", np.minimum(BK, 128), BK)
    src = m["src"].to_numpy()
    # Round 3b: vLLM >= 0.29 refines the fp8 block scales when the TP shard of the intermediate dim is not a multiple
    # of 128: block = gcd(128, 128, I/tp, H) if >= 32 (VLLM@v0.30.0:vllm/model_executor/layers/fused_moe/oracle/
    # fp8.py:272-302, quantization/fp8.py:505-539; same at v0.29.0 :272, v0.31.0 :285, 3b3ffc977c2a :317-346). The
    # refined key admits only Triton; the config file name then carries block_shape=[g,g], which no H200 JSON has at
    # v0.30.0/v0.31.0/3b3ffc977c2a, so get_default_config runs with block_shape [g, g]: BLOCK_SIZE_N = g (64 for
    # M <= 8 when g % 64 == 0), BLOCK_SIZE_K = g, BLOCK_SIZE_M 16 (M <= 64) else 64, 4 warps, 3 stages (4 for M <= 4)
    # (VLLM@v0.30.0:fused_moe.py:1320-1353, :1095-1106). Weight and activation scales are per g x g / 1 x g.
    gref = np.full(n, 128.0)
    if fw == "vllm":
        Ii, Hi = I.astype(np.int64), H.astype(np.int64)
        gg = np.gcd(np.gcd(128, Ii), Hi).astype(float)
        refined = (dt == "fp8_block") & (ver >= "v0.29.0") & (Ii % 128 != 0) & (gg >= 32)
        if refined.any():
            Mi = M.astype(float)
            gref = np.where(refined, gg, 128.0)
            BM = np.where(refined, np.where(Mi <= 64, 16.0, 64.0), BM)
            BN = np.where(refined, np.where((Mi <= 8) & (gg % 64 == 0), 64.0, gg), BN)
            BK = np.where(refined, gg, BK)
            W = np.where(refined, 4.0, W)
            S = np.where(refined, np.where(Mi <= 4, 4.0, 3.0), S)
            src = np.where(refined, "default block_shape=[g,g] refined (VLLM@v0.30.0 oracle/fp8.py:272-302)", src)
    # Round 2: SGLang framework rows use the _down.json config for w2 when one exists (build_down_cache), with the
    # up config's BLOCK_SIZE_M (one shared alignment); USE_TMA in it is noted in the cite (TMA loads, same MMA)
    BN2, BK2, W2, S2 = BN.copy(), BK.copy(), W.copy(), S.copy()
    src2 = src.copy()
    if fw == "sglang" and fwk.any():
        for i in np.nonzero(fwk)[0]:
            r = down_cfg(ver[i], int(M[i]), int(El[i]), int(I[i]), dt[i])
            if r:
                c2, f2 = r
                BN2[i], BK2[i], W2[i], S2[i] = c2["BLOCK_SIZE_N"], c2["BLOCK_SIZE_K"], c2["num_warps"], c2["num_stages"]
                src2[i] = f2 + (" USE_TMA" if c2.get("USE_TMA") else "")
        BK2 = np.where(dt == "fp8_block", np.minimum(BK2, 128), BK2)
    # m-tiles over local experts for the chosen BM
    tiles = np.zeros(n)
    for bm in BMS:
        sel = BM == bm
        tiles[sel] = np.where(direct_clamp, d[f"t{bm}_c"], d[f"t{bm}"])[sel]
    other = ~np.isin(BM, BMS)
    if other.any():                                             # BM not in table: bound by pairs/BM + n_act
        tiles[other] = np.minimum(pairs[other], cdiv(pairs[other], BM[other]) + nact[other])
    naive = np.zeros(n, bool)
    if fw == "vllm":
        # naive block assignment: no expert_map and T*k*4 <= E (C_TRI_V :1443-1451; C_TRI_V19 :1796-1806)
        naive = (ep == 1) & (T * k * 4 <= E)
    tiles = np.where(naive, numel, tiles)
    # vLLM >=0.24 TritonExperts under EP: align over global E with ignore_invalid_experts=False, so the remote
    # pairs' tiles carry expert -1 and their CTAs write zeros (fused_moe_kernel write_zeros_to_output) inside the
    # same launch; expert_ids = expert_map[expert_ids] is one gather (VLLM@v0.24.0 moe_align_block_size.py:97-101,
    # fused_moe.py:1425-1471; v0.30.0 experts/triton_moe.py:333-341)
    remote = (fw == "vllm") & ~v19 & (ep > 1)
    remote_pairs = np.where(remote, np.maximum(T * k - pairs, 0.0), 0.0)
    ab = np.array([AB[x] for x in dt])
    wb = np.array([WB[x] for x in dt])
    wb = np.where(gref < 128, 1.0 + 4.0 / (gref * gref), wb)    # Round 3b: refined g x g weight scales
    tc = np.array([TC[x] for x in dt])
    q = (dt == "fp8") | (dt == "fp8_block")
    flow = np.where(v19, C_FLOW_V19, C_FLOW_V) if fw == "vllm" else np.where(s10, C_FLOW_S10, C_FLOW_S)
    # 1. routing
    if fw == "vllm":
        # 0.19 rows: the legacy collector computes topk BEFORE the timed fused_experts call (C_COL_V19)
        kind, ng = vllm_router_kind(df)
        _router(A, d, ~v19, fw, graph, kind=kind, ng=ng)
    else:
        nr = ~direct_clamp
        kind = np.where(fwk & grp, "grouped", "softmax").astype(object)
        _router(A, d, nr, fw, graph, kind=kind,
                cite="SGL@<tag>:python/sglang/srt/layers/moe/topk.py select_experts -> topk_softmax")
        # direct path copies topk_weights/ids/router_logits into the captured buffers
        # (src-aic@af05a670a:collector/sglang/collect_moe.py:493-501; @e23be5a79 :357-360)
        ew(A, nr & ~fwk, "copy_router_logits", T * E, T * E * 4, T * E * 4, cc=0, graph=graph, cite=C_COL_S)
        ew(A, nr & ~fwk, "copy_topk", T * k * 2, T * k * 8, T * k * 8, cc=0, graph=graph, cite=C_COL_S)
        ew(A, direct_clamp, "topk_ids_clamp", numel, numel * 4, numel * 4, cc=1, graph=graph, cite=C_COL_S)
        # framework EP: the standard dispatcher maps global ids to local experts (local_expert_mapping gather; audit)
        ew(A, fwk & (ep > 1), "local_expert_mapping", T * k, T * k * 4 + E * 4, T * k * 4, cc=0, graph=graph,
           cite="SGL@<tag>:python/sglang/srt/layers/moe/token_dispatcher/standard.py (local_expert_mapping[topk_ids])",
           guessed=1)
    # 2. input quant
    # 0.19 fp8 rows pass static a1/a2 scales (collect_moe_v2.py@ed15900c6:407-412): quant only, no absmax
    ew(A, (dt == "fp8") & ~v19, "dyn_fp8_absmax", M * H, M * H * 2, 4, cc=2, graph=graph, cite=C_FLOW_V, guessed=1)
    ew(A, dt == "fp8", "scaled_fp8_quant", M * H, M * H * 2, M * H, cc=3, graph=graph, cite=C_FLOW_V)
    _quant_group(A, dt == "fp8_block", M, H, graph, cite=C_FLOW_V)
    # 3. align (vLLM: global E; SGLang: local experts)
    Eg = np.where(fw == "vllm", E, El)
    mpad = np.zeros(n)
    for ac in (np.unique(np.where(v19, C_ALIGN_V19, C_ALIGN_V + "; " + C_PAD_V))):
        mm = np.where(v19, C_ALIGN_V19, C_ALIGN_V + "; " + C_PAD_V) == ac
        mp = _align(A, d, ~naive & mm, numel, Eg, BM, graph, cite=ac)
        mpad = np.where(mm, mp, mpad)
    ew(A, remote, "expert_map_gather", cdiv(mpad, BM), cdiv(mpad, BM) * 8 + E * 4, cdiv(mpad, BM) * 4, cc=0,
       graph=graph, cite=C_FLOW_V + "; moe_align_block_size.py:100-101 (expert_ids = expert_map[expert_ids])")
    EM = np.where(naive, numel * BM, np.where(M < BM, np.minimum(mpad, numel * BM), mpad))
    grid_m = cdiv(EM, BM)
    blk = dt == "fp8_block"
    a_rows = np.minimum(M, pairs)
    for g, (K_, nm) in enumerate(((H, "fused_moe_w13"), (I, "fused_moe_w2"))):
        N_ = np.where(gated, 2 * I, I) if g == 0 else H
        bn, bk, w, st, sr = (BN, BK, W, S, src) if g == 0 else (BN2, BK2, W2, S2, src2)
        thr = w * 32
        regs = np.minimum(255, 64 + 1.5 * BM * bn / thr)
        # Round 5: block-fp8 rows take registers, smem and the k-loop's issue slots from the compiled cubin
        # (_jit_moe_facts; formula / promote expression where the config was not compiled)
        jr, js, jsl, jv2 = (np.where(blk, x, np.nan) for x in jit_lookup(fw, ver, BM, bn, bk, w, st, "w13" if g == 0 else "w2"))
        regs = np.where(np.isnan(jr), regs, jr)
        # Round 1: tensor-core instruction per config (lowering/triton_mma.py; rule identical at Triton 3.5-3.7)
        # Round 3: vLLM >= 0.25 swaps A and B for fp8 on sm90 when BLOCK_SIZE_M < 64 and BLOCK_SIZE_N >= 64
        # (tl.dot(b, a): the MMA's M side is BLOCK_SIZE_N, its N side BLOCK_SIZE_M) (C_SWAP_V); same bytes and FLOPs
        swap = (fw == "vllm") & (ver >= "v0.25.0") & q & (BM < 64) & (bn >= 64)
        mm_m = np.where(swap, bn, BM).astype(int)
        mm_n = np.where(swap, BM, bn).astype(int)
        v2 = (triton_mma.mma_version(mm_m, mm_n, bk.astype(int), w.astype(int), bits=8) == 2).astype(float)
        v2 = np.where(q, v2, (triton_mma.mma_version(BM.astype(int), bn.astype(int), bk.astype(int),
                                                     w.astype(int), bits=16) == 2).astype(float))
        v2 = np.where(np.isnan(jv2), v2, jv2)                       # Round 5: the compiled MMA kind
        smem = st * (BM * bk * ab + bk * bn * wb)
        smem = np.where(np.isnan(js), smem, js)
        oc = occ_of(thr, smem, regs)
        # block-fp8 Triton pattern (lowering/descriptors/triton_quant.md Part A): u_chain = u_gdep = k-blocks,
        # 3 promote ops / acc elem / k-block, ilp = occupancy
        nk = cdiv(K_, bk)
        grid_total = grid_m * cdiv(N_, bn)
        if fw == "vllm":
            cite = np.where(v19, C_TRI_V19, C_TRI_V)
        else:
            cite = np.where(s10, C_TRI_S10, C_TRI_S)
        A_rows = a_rows if g == 0 else pairs
        zero_w = remote_pairs * N_ * 2.0                             # expert -1 CTAs write zeros (same launch)
        # Round 7 (C_TRI_WAITS): on-chip serial steps per k-block from the compiled loop: 3 for wgmma (BAR.SYNC after the
        # cp.async wait, the wgmma drain, BAR.SYNC of the smem scale re-layout), 2 for mma.sync (no drain); was 1
        # Round 3b (C_TRI_KLOOP): one lockstep stream per CTA (ilp 1); promote ops from the kernel's expression
        prom = np.where((fw == "sglang") & (bn <= 128), 2.0, 4.0)
        # Round 5: every non-MMA instruction of the compiled k-loop takes an issue slot (one warp instruction = 64 ops
        # at the FP32 rate, which is the sm_90 issue rate per SMSP): ops per accumulator element per k-block
        prom = np.where(np.isnan(jsl), prom, 64.0 * w * jsl / (BM * bn))
        for s_ in np.unique(sr):
            msk = sr == s_
            for t in np.unique(tc[msk]):
                for c_ in np.unique(cite[msk & (tc == t)]):
                    mm = msk & (tc == t) & (cite == c_)
                    gemm(A, mm, nm, m_tiles=tiles, BM=BM, BN=bn, K=K_, N=N_, n_act=nact, a_rows=A_rows, pairs=pairs,
                         wb=wb, ab=ab, ob=2.0, tc=t, grid_total=grid_total, occ=oc, dep=2, graph=graph,
                         cite=f"{c_}; cfg={s_}; lowering/triton_mma.py" + ("; " + C_SWAP_V if fw == "vllm" else "")
                         + "; " + C_TRI_KLOOP + "; " + C_TRI_WAITS, guessed=0, mma_v2=v2,
                         ilp=1.0, u_chain=np.where(blk, np.where(v2 > 0, 2.0, 3.0) * nk, 0.0),
                         u_gdep=np.where(blk, nk, 0.0), cc_per_acc_k=np.where(blk, prom, 0.0), BK=bk, extra_hbm=zero_w)
        if g == 0:
            for c_ in np.unique(flow):
                _act(A, flow == c_, np.where(direct_clamp, numel, T * k), I, gated, 2.0, graph, cite=c_, relu2_torch=True)
            _quant_group(A, dt == "fp8_block", numel, I, graph,
                         cite=C_FLOW_V + " (unfused silu_and_mul + quant: assumes is_deep_gemm_e8m0_used() True, "
                              "VLLM@v0.24.0 triton_moe.py:419-433, utils/deep_gemm.py:103-124, envs.py:1440)")
            ew(A, (dt == "fp8") & ~v19, "dyn_fp8_absmax2", numel * I, numel * I * 2, 4, cc=2, graph=graph, cite=C_FLOW_V, guessed=1)
            ew(A, dt == "fp8", "scaled_fp8_quant2", numel * I, numel * I * 2, numel * I, cc=3, graph=graph, cite=C_FLOW_V)
            if fw == "vllm":
                # legacy fused_experts_impl only (0.19): cache3.zero_() if expert_map (C_FLOW_V19 :1849);
                # TritonExperts (>=0.24) has no zero_ (audit)
                ew(A, (ep > 1) & v19, "zero_cache3", T * k * H, 0, T * k * H * 2, cc=0, graph=graph, cite=C_FLOW_V19)
    # 4. reduce over topk
    if fw == "vllm":
        ew(A, None, "moe_sum", M * H, numel * H * 2, M * H * 2, cc=k, graph=graph, cite=C_FLOW_V)
    else:
        small_t = s10 & (M <= 32) & (k > 2)        # collector patch: torch.sum + mul_ (af05a670a:37-47)
        red = (k > 2) & ~small_t
        ew(A, red, "moe_sum_reduce", M * H, numel * H * 2, M * H * 2, cc=k, graph=graph, cite=C_FLOW_S)
        ew(A, small_t, "torch_sum", M * H, numel * H * 2, M * H * 2, cc=k, graph=graph, cite=C_FLOW_S10)
        ew(A, small_t, "mul_scale", M * H, M * H * 2, M * H * 2, cc=1, graph=graph, cite=C_FLOW_S10)
        ew(A, k == 2, "add_topk2", M * H, numel * H * 2, M * H * 2, cc=1, graph=graph, cite=C_FLOW_S)
    L = A.out()
    if hum.any():                                               # Humming kernel not lowered from its source
        L.loc[hum[L["row"].to_numpy()], "guessed"] = 1.0
    return L


# ---------- Marlin MoE (vLLM / SGLang weight-only int4 / mxfp4)
C_MARLIN_EXEC = ("VLLM@v0.25.0:csrc/libtorch_stable/moe/marlin_moe_wna16/ops.cu:132-146 (small/large-batch thread configs), "
                 ":183-224 (get_kernel_cache_size), :226-258 (is_valid_config, max_shared_mem - 512), :274-341 "
                 "(determine_exec_config: allow_count = min(255*1024 / (regs*threads*4), smem / (cache + 1536)), cap 4 "
                 "(thread_m_blocks == 1) else 2, reduced to N/thread_n*M*top_k*4/sms when that is smaller; the config "
                 "with the largest count wins), :448 (stages 4 on sm90), :531 (grid = sms * blocks_per_sm); same at "
                 "v0.30.0 :54-68,227-229. Registers: no sm_90 SASS ships (PTX JIT, lowering/cubin_facts.yaml), so regs "
                 "= 201, the median of the shipped sm90 dense marlin::Marlin (cubin_facts vllm_marlin_dense v0.30.0): guessed")
C_MARLIN_MXFP8 = ("Round 3x, MiniMax-M3 'Using MARLIN MxFp8 MoE backend' (e2e/CONFIG_AUDIT.md 3b). Image vLLM "
                  "0.1.dev17492+g454b47db8 is not on upstream: source = the pin VLLM@3b3ffc977c (guessed for the image). "
                  "experts/marlin_moe.py:663-684 (weight_block_size [1,32] -> prepare_mxfp8_moe_layer_for_marlin), "
                  ":206-341 fused_marlin_moe (quant_type float8_e4m3fn -> num_bits 8, group 32, e8m0 scales "
                  "marlin_utils_fp8.py:346-353); csrc/moe/marlin_moe_wna16/ops.cu:54-68,93-131,186-236,298 (same thread "
                  "configs; sh_b = stages*tk*tn/pack_factor*4 with pack_factor 32/8 = 4; allow_count rule; 4 stages); "
                  "csrc/quantization/marlin/dequant.h:357-374 fp8->bf16 dequant: 2x(lop3+shift)+shl per 4 weights, + 2 "
                  "HMUL2 group-scale per 4 -> 7 instr / 4 = 3.5 ops per weight element per tile; mma.sync m16n8k16 bf16; "
                  "PTX JIT, no sm_90 SASS -> regs 201 guessed. Not lowered: the optional QAT mxfp8 activation emulation "
                  "(marlin_moe.py:547,619-632; off unless qat_activation_key is set)")
MARLIN_REGS = 201.0
MARLIN_SMEM = 232448        # sm90 cudaDevAttrMaxSharedMemoryPerBlockOptin (hopper_facts.yaml)


def _marlin_exec(tmb, m8, Mk, N_, K_, grp, sms=SMS, bits=4.0):
    """vLLM MoE Marlin determine_exec_config (C_MARLIN_EXEC), vectorised over rows: returns thread_k, thread_n,
    threads, blocks_per_sm. 4-bit weights, no act-order, no zero point, bf16 activations, 4 stages."""
    n = len(tmb)
    small_cfg = ((128, 128, 256), (64, 128, 128), (128, 64, 128))
    large_cfg = ((64, 256, 256), (64, 128, 128), (128, 64, 128))
    best = np.zeros(n); otk = np.full(n, 128.0); otn = np.full(n, 128.0); oth = np.full(n, 256.0)
    tb_m = tmb * 16
    for ci in range(3):
        tk_ = np.where(tmb > 1, large_cfg[ci][0], small_cfg[ci][0]).astype(float)
        tn_ = np.where(tmb > 1, large_cfg[ci][1], small_cfg[ci][1]).astype(float)
        th_ = np.where(tmb > 1, large_cfg[ci][2], small_cfg[ci][2]).astype(float)
        sh_a = 4 * tb_m * tk_ * 2
        sh_b = 4 * (tk_ * tn_ * np.asarray(bits, float) / 32) * 4     # pack_factor = 32 / num_bits
        sh_red = tb_m * (tn_ + 8) * 2
        tmp = np.maximum(np.maximum(sh_b, sh_red), np.minimum(sh_b, sh_red) + tn_ * 2)
        sh_s = cdiv(tk_, grp) * tn_ * 2 * 4
        cache = tmp + sh_a + sh_s + tb_m * 16
        valid = (np.mod(K_, tk_) == 0) & (np.mod(N_, tn_) == 0) & (cache <= MARLIN_SMEM - 512)
        allow = np.minimum(np.floor(255 * 1024 / (MARLIN_REGS * th_ * 4)), np.floor(MARLIN_SMEM / (cache + 1536)))
        allow = np.where(tmb == 1, np.clip(allow, 1, 4), np.clip(allow, 1, 2))
        lim = np.floor(N_ / tn_) * Mk * 4
        allow = np.where(lim < sms * allow, np.maximum(np.floor(lim / sms), 1), allow)
        take = valid & (allow > best)
        best = np.where(take, allow, best)
        otk = np.where(take, tk_, otk); otn = np.where(take, tn_, otn); oth = np.where(take, th_, oth)
    return otk, otn, oth, np.maximum(best, 1.0)


# Round 4 (A9, ATTRIBUTION_R4 §8.2): vLLM Marlin with block_size_m 8 runs mma_trans, one m16n8k16 per 16
# weight columns for the 8 token rows (csrc/moe/marlin_moe_wna16/marlin_template.h:270,1144-1146@3b3ffc97;
# marlin_mma.h:78-126), so a tile's tensor work is 8 rows. The Go motif's moe.MarlinBlock8Rows is the same
# switch. Off (round 3's 16 rows) unless BLIS_MARLIN_BLOCK8=1.
MARLIN_BLOCK8 = os.environ.get("BLIS_MARLIN_BLOCK8", "") == "1"


def lower_marlin(df, d, fw):
    n = len(df)
    A = Acc(n)
    dt = df["moe_dtype"].astype(str).to_numpy()
    vs = df["version"].astype(str).to_numpy()
    H, I, E, El, k, T, ep = d["H"], d["I"], d["E"], d["El"], d["k"], d["T"], d["ep"]
    graph = 1
    mx = dt == "w4a16_mxfp4"
    mx8 = dt == "w8a16_mxfp8"      # Round 3x: Marlin MxFp8 (C_MARLIN_MXFP8)
    s10 = (vs == "0.5.10") if fw == "sglang" else np.zeros(n, bool)
    s21 = np.isin(vs, ["0.5.20", "0.5.21"]) if fw == "sglang" else np.zeros(n, bool)
    v30 = (vs >= "0.30") if fw == "vllm" else np.zeros(n, bool)
    # SGLang 0.5.10 (src-aic@af05a670a:collector/sglang/collect_moe.py:299-343): EP>1 -> rank-0 workload, remote ids
    # clamped to expert 0 (weight 0), no router; EP=1 -> select_experts then fused_marlin_moe
    clamp = s10 & (ep > 1)
    M = np.where(clamp, d["tok0"], T)
    pairs = np.where(clamp, d["pairs_c"], d["pairs"])
    nact = np.where(clamp, d["n_act_c"], d["n_act"])
    numel = M * k
    stat = lambda b: np.where(clamp, d[f"t{b}_c"], d[f"t{b}"])
    cm = C_MARLIN if fw == "vllm" else C_MARLIN_S
    if fw == "vllm":
        kind, ng = vllm_router_kind(df)
        _router(A, d, None, fw, graph, kind=kind, ng=ng)
    else:
        fwk, grp = sgl_framework(df)
        kind = np.where(fwk & grp, "grouped", "softmax").astype(object)
        _router(A, d, ~clamp, fw, graph, kind=kind, cite="SGL@<tag>:python/sglang/srt/layers/moe/topk.py (select_experts / TopK)")
        ew(A, clamp, "topk_ids_clamp", numel, numel * 4, numel * 4, cc=1, graph=graph,
           cite=COLLECTOR[("moe", "sglang/0.5.10")])
        ew(A, (~s10) & (ep > 1), "local_expert_mapping", T * k, T * k * 4 + E * 4, T * k * 4, cc=0, graph=graph,
           cite="SGL@<tag>:python/sglang/srt/layers/moe/token_dispatcher/standard.py (local_expert_mapping[topk_ids])",
           guessed=1)
    # block_size_m loop: first of [8,16,32,48,64] with M*topk/E/bsm < 0.9 (E = local experts); vLLM 0.30 sets
    # M = ceil(M*E_local/E_global) first when global_num_experts is given (C_MARLIN30)
    Mb = np.where(v30, np.ceil(M * El / E), M)
    r = Mb * k / El
    bsm = np.full(n, 64.0)
    for b in (48, 32, 16, 8):
        bsm = np.where(r / b < 0.9, b, bsm)
    # SGLang 0.5.21: M==1 & no expert_map -> moe_align_single_token (one single-warp launch) (fused_marlin_moe.py:246-264)
    single = s21 & (M == 1) & (ep == 1)
    _align(A, d, ~single, numel, np.where(fw == "vllm", E, El), bsm, graph, cite=C_ALIGN_V if fw == "vllm" else cm)
    small(A, single, "moe_align_single_token", 1, numel * 8, numel * 12 + El * 4, threads=32, dep=2, graph=graph, cite=cm)
    if fw == "sglang":
        # workspace torch.zeros(min((max(2N,K)//64)*(sorted/bsm), sms*4)) int32 (v0.5.10 :120, v0.5.14 :191, v0.5.21 :273)
        ew(A, None, "workspace_zeros", SMS * 4, 0, SMS * 4 * 4, cc=0, graph=graph, cite=cm)
        # v0.5.21: intermediate_cache13 = torch.zeros(M*topk*max(gemm1_n, K)) (:290-294)
        N1z = np.where(relu2_mask(df), I, 2 * I)
        ew(A, s21, "cache13_zeros", numel * np.maximum(N1z, H), 0, numel * np.maximum(N1z, H) * 2, cc=0, graph=graph, cite=cm)
    tiles = np.zeros(n)
    for b in (8, 16, 32, 48, 64):
        tiles = np.where(bsm == b, stat(b), tiles)
    tmb = cdiv(bsm, 16)
    tk = np.where(tmb > 1, 64.0, 128.0)
    tn = np.where(tmb > 1, 256.0, 128.0)
    wb = np.array([WB[x] for x in dt])
    gated = ~relu2_mask(df) | s10 | (fw == "vllm")
    grp = np.where(mx | mx8, 32.0, np.where(dt == "int4_wo_g32", 32.0, 128.0))
    bits = np.where(mx8, 8.0, 4.0)
    for g, (K_, nm) in enumerate(((H, "marlin_moe_w13"), (I, "marlin_moe_w2"))):
        N_ = np.where(gated, 2 * I, I) if g == 0 else H
        if fw == "vllm":
            # Round 3b: determine_exec_config (C_MARLIN_EXEC): the thread config with the most resident CTAs wins,
            # grid = sms * blocks_per_sm
            tk_g, tn_g, thr_g, bps = _marlin_exec(tmb, bsm == 8, M * k, N_, K_, grp, bits=bits)
        else:
            tk_g, tn_g, thr_g, bps = tk, np.minimum(tn, np.maximum(64.0, N_)), 256.0, np.ones(n)
        work = tiles * cdiv(N_, tn_g)
        kt = cdiv(K_, tk_g)
        kp = np.minimum(kt, np.maximum(1.0, cdiv(SMS * bps, np.maximum(work, 1))))
        gemm(A, None, nm, m_tiles=tiles, BM=tmb * 16, BN=tn_g, K=K_, N=N_, n_act=nact,
             a_rows=np.minimum(M, pairs) if g == 0 else pairs, pairs=pairs, wb=wb, ab=2.0, ob=2.0,
             tc="bf16", occ=bps, persistent=1, dep=2 + 2 * (kp > 1), graph=graph,
             cite=cm + "; " + C_MARLIN + "; " + C_MARLIN_MMA + ("; " + C_MARLIN_EXEC if fw == "vllm" else ""), guessed=1,
             cc_per_welem_tile=np.where(mx, 5.5, 3.5), k_parts=kp, mma_v2=1.0,
             mma_rows=np.where(MARLIN_BLOCK8 & (bsm == 8), tiles * 8.0, tiles * tmb * 16) if fw == "vllm" else None)
        if mx8.any():
            A.frames[-1]["cite"] = np.where(mx8[A.frames[-1]["row"].to_numpy()],
                                            A.frames[-1]["cite"].astype(str) + "; " + C_MARLIN_MXFP8,
                                            A.frames[-1]["cite"].astype(str))
        if g == 0:
            _act(A, None, numel, I, gated, 2.0, graph, cite=cm, relu2_torch=True)
            if fw == "vllm":
                # output.zero_() if expert_map: v0.24/v0.25 (marlin_moe.py:175-176); gone at v0.30 (C_MARLIN30)
                ew(A, (ep > 1) & ~v30, "output_zero", T * k * H, 0, T * k * H * 2, cc=0, graph=graph, cite=C_MARLIN)
            else:
                # intermediate_cache3.zero_() if expert_map (framework EP; v0.5.14 :276, v0.5.21 :365; 0.5.10 none)
                ew(A, (~s10) & (ep > 1), "cache3_zero", numel * H, 0, numel * H * 2, cc=0, graph=graph, cite=cm)
    if fw == "vllm":
        ew(A, None, "moe_sum", T * H, numel * H * 2, T * H * 2, cc=k, graph=graph, cite=C_MARLIN + "; " + C_MARLIN30)
    else:
        # mxfp4: torch.sum (0.5.14 :309-310) / moe_topk_sum (0.5.21 :401-418); else moe_sum_reduce
        ew(A, ~mx, "moe_sum_reduce", M * H, numel * H * 2, M * H * 2, cc=k, graph=graph, cite=cm)
        ew(A, mx, "topk_sum", M * H, numel * H * 2, M * H * 2, cc=k, graph=graph, cite=cm)
    return A.out()


# ---------- vLLM 0.19 "vllm_marlin_int4_moe": the legacy collector does NOT run Marlin.
C_WNA16 = ("src-aic@ed15900c6:collector/vllm/collect_moe_v2.py:223-262,571-593 (int4 packed weights, fused_experts; the 'marlin' "
           "label is a misnomer); VLLM@v0.19.0:vllm/model_executor/layers/fused_moe/fused_moe.py:866-900 invoke_fused_moe_triton_kernel "
           "(int4_w4a16 + block_shape -> should_moe_wna16_use_cuda: pairs/E_local<=6 -> moe_wna16 CUDA, else "
           "fused_moe_kernel_gptq_awq), get_default_config (int4: BLOCK_SIZE_M min(16,M) | 16/32/64 at M<=20/40/else), "
           "get_moe_wna16_block_config (Triton BN,BK = 32,64 if bs=1 else 64,32; CUDA 128.. with num_experts=B.size(1)), "
           "no H200 int4 JSON at the tag; csrc/moe/moe_wna16.cu:236-284 (grid M-blocks x N/BN x K/BK, BN threads, "
           "output.zero_(), atomicAdd over K-blocks, CUDA-core half2 FMA)")


def _wna16_cuda_block(num_valid, real_topk, size_k, size_n, bm, group=128):
    """get_moe_wna16_block_config, CUDA branch, verbatim (incl. num_experts = B.size(1) = size_n)."""
    bn, bk = 128, max(128, group)
    n_n = size_k // bk
    n_k = size_n // bk
    n_m = (num_valid + bm - 1) / bm + size_n
    if num_valid // real_topk <= bm:
        n_m = min(n_m, num_valid)
    nb = n_m * n_n * n_k
    if size_k % 256 == 0 and nb >= 256 and bk < 256:
        bk = 256
        nb = nb // (256 // bk)
    if n_m <= 16 and size_k % (bk * 2) == 0 and bk <= 512 and nb >= 512:
        bk *= 2
        nb = nb // 2
    if nb > 1024:
        bn = 256
        nb = nb // 2
    if size_n <= 1024 and nb >= 1024:
        bn = 1024
    while size_k % bk or bk % group:       # _ensure_block_size_k_divisible
        bk //= 2
    return bn, max(bk, group)


def lower_wna16_v19(df, d):
    n = len(df)
    A = Acc(n)
    H, I, E, El, k, T, ep = d["H"], d["I"], d["E"], d["El"], d["k"], d["T"], d["ep"]
    graph = 1
    wb = WB["int4_wo"]
    use_cuda = (T * k / np.maximum(El, 1)) <= 6
    BM = np.where(use_cuda, np.minimum(16.0, T), np.where(T <= 20, 16.0, np.where(T <= 40, 32.0, 64.0)))
    numel = T * k
    # no router launch: topk outside the timed region (C_COL_V19); naive assignment never applies to wna16
    mpad = _align(A, d, None, numel, E, BM, graph, cite=C_ALIGN_V19 + "; " + C_WNA16)
    pairs, nact = d["pairs"], d["n_act"]
    tab = {}
    for b in BMS:
        tab[b] = d[f"t{b}"]
    tiles = np.zeros(n)
    for b in BMS:
        tiles = np.where(BM == b, tab[b], tiles)
    odd = ~np.isin(BM, BMS)                                    # BM = T < 16 (CUDA path, tiny T)
    tiles = np.where(odd, np.minimum(pairs, cdiv(pairs, BM) + nact), tiles)
    for g, (N_, K_, nm, rows_in, rtk) in enumerate(((2 * I, H, "w13", T, k), (H, I, "w2", T * k, np.ones(n)))):
        # CUDA moe_wna16 kernel
        bnk = np.array([_wna16_cuda_block(int(nv), int(rt), int(kk), int(nn), int(bm))
                        for nv, rt, kk, nn, bm in zip(T * k, rtk, K_, N_, BM)], float).reshape(n, 2)
        cBN, cBK = bnk[:, 0], bnk[:, 1]
        em = np.where(rows_in <= BM, np.minimum(mpad, rows_in * BM * rtk), mpad)
        grid = cdiv(em, BM) * cdiv(N_, cBN) * cdiv(K_, cBK)
        work = np.maximum(tiles * cdiv(N_, cBN) * cdiv(K_, cBK), 1.0)
        # ops: per (valid token, k, n) sub+mul+fma on half2 = 1.5 instr + fp32 accumulate 0.5 instr,
        # 2 ops/instr issue slot -> 4; dequant ~2 ops per weight element per CTA (guessed counts)
        cc = pairs * N_ * K_ * 4.0 + tiles * N_ * K_ * 2.0
        # Round 3b: `float res[64]` indexed by the runtime token m lives in local memory (VLLM@v0.25.0:csrc/
        # libtorch_stable/moe/moe_wna16.cu:90,195-208; the shipped sm90 binary has 29-32 regs and a 272-304 B frame,
        # lowering/cubin_facts.yaml vllm_moe_wna16_cuda): one ld.local + st.local of 4 B per (valid token, n, packed
        # 8-wide k step). Up to 1024 threads x 256 B per CTA exceeds L1, so the traffic is charged to L2, and the two
        # instructions to the issue slots (2 ops each).
        loc = pairs * N_ * cdiv(K_, 8)
        cc = cc + loc * 4.0
        ew(A, use_cuda, f"zero_out_{g + 1}", T * k * N_, 0, T * k * N_ * 2, cc=0, graph=graph, cite=C_WNA16)
        thr = np.minimum(cBN, 1024)
        oc = occ_of(thr, BM * cBK * 2, 32)                          # Round 3b: 32 regs (cubin_facts.yaml), was 128
        hbm = nact * N_ * K_ * wb + np.minimum(rows_in, pairs) * K_ * 2 + pairs * N_ * 2
        l2 = (tiles * cdiv(N_, cBN) * cdiv(K_, cBK) * (BM * cBK * 2 + cBN * cBK * wb) + pairs * N_ * cdiv(K_, cBK) * 4
              + loc * 8.0)
        A.add(use_cuda, name=f"moe_wna16_gemm_{nm}", grid=grid, occ=oc, units=np.maximum(grid, work),
              u_cc=cc / np.maximum(grid, work), hbm_bytes=hbm, l2_bytes=np.maximum(l2, hbm), dep=2, graph=graph,
              cite=C_WNA16, guessed=1)
        # Triton fused_moe_kernel_gptq_awq
        bs1 = (T * k) // rtk == 1
        tBN = np.where(bs1, 32.0, 64.0)
        tBK = np.where(bs1, 64.0, 32.0)
        W, S = 4.0, 3.0                                         # no num_warps/num_stages in the config: Triton defaults
        thr_t = W * 32
        regs = np.minimum(255, 64 + 1.5 * BM * tBN / thr_t)
        oc_t = occ_of(thr_t, S * (BM * tBK * 2 + tBK * tBN * 1), regs)
        emt = np.where(rows_in < BM, np.minimum(mpad, rows_in * rtk * BM), mpad)
        v2 = (triton_mma.mma_version(BM.astype(int), tBN.astype(int), tBK.astype(int), np.full(n, 4), bits=16) == 2).astype(float)
        # dequant per B element per CTA per k-block: shift, and, cvt f32, sub zp, mul scale, cvt bf16
        # = 6 instr -> 12 ops (C_WNA16 gptq_awq k-loop)
        gemm(A, ~use_cuda, f"fused_moe_gptq_awq_{nm}", m_tiles=tiles, BM=BM, BN=tBN, K=K_, N=N_, n_act=nact,
             a_rows=np.minimum(rows_in, pairs), pairs=pairs, wb=wb, ab=2.0, ob=2.0, tc="bf16",
             grid_total=cdiv(emt, BM) * cdiv(N_, tBN), occ=oc_t, dep=2, graph=graph,
             cite=C_WNA16 + "; lowering/triton_mma.py", guessed=0, mma_v2=v2, cc_per_welem_tile=12.0)
        if g == 0:
            _act(A, None, numel, I, True, 2.0, graph, cite=C_WNA16)
            ew(A, ep > 1, "zero_cache3", T * k * H, 0, T * k * H * 2, cc=0, graph=graph, cite=C_FLOW_V19)
    ew(A, None, "moe_sum", T * H, numel * H * 2, T * H * 2, cc=k, graph=graph, cite=C_WNA16)
    return A.out()


# ---------- OAI triton_kernels matmul_ogs (gpt-oss mxfp4 on Hopper)
C_OAI_FLAGS = ("TK=triton@v3.5.1:python/triton_kernels/triton_kernels/matmul_ogs_details/opt_flags.py "
               "make_default_opt_flags_nvidia (block_m = clamp(next_pow2(max(1, M // n_expts_tot)), 16, 128), group_m 8), "
               "opt_flags_details/opt_flags_nvidia.py (compute_block_n: HopperMXScaleLayout with num_warps 8 -> 256 if "
               "n > 128; compute_block_k: 4-bit weight without native mxfp -> 128; num_warps = layout.num_warps = 8; "
               "compute_num_stages min(4, smem // stage)); matmul_ogs.py:356,364-371 (M = gathered rows; no TMA for 4-bit "
               "weights on sm90 -> not persistent); routing.py:81-85 (n_blocks grid); VLLM@v0.25.0:vllm/model_executor/"
               "layers/quantization/utils/mxfp4_utils.py:36-89 (_swizzle_mxfp4 num_warps=8; sm90 constraint split_k=1), "
               "cmake/external_projects/triton_kernels.cmake:3 (v3.5.1; v0.30/pin pick the tag conditionally); "
               "lowering/triton_mma.py (BM < 64 -> mma.sync); regs/dot_scaled upcast not lowered")


def lower_oai(df, d, fw):
    """vLLM OAITritonMxfp4ExpertsMonolithic / TRT TritonFusedMoE: triton_kernels routing + 2x matmul_ogs. Round 2:
    no vLLM topk_softmax (the monolithic path routes inside triton_kernels), TRT TritonEPRouter launches (+EP prune),
    TRT rc29 runs w13 without the fused activation (beta 0 -> swiglu_torch, 5 eager elementwise ops captured).
    matmul_ogs opt_flags not traced: guessed."""
    n = len(df)
    A = Acc(n)
    H, I, E, El, k, T, ep = d["H"], d["I"], d["E"], d["El"], d["k"], d["T"], d["ep"]
    graph = 1
    vs = df["version"].astype(str).to_numpy()
    cite = C_OAI if fw != "trtllm" else C_OAI_T
    # triton_kernels topk (one Triton kernel), bitmatrix metadata (col sum + sort), ragged metadata, gate gather
    small(A, None, "tk_topk", cdiv(T, 32), T * E * (3 + k), T * E * 2 + T * k * 8, threads=128, graph=graph,
          cite=cite, guessed=1)
    for nm in ("bitmatrix_colsum", "bitmatrix_sort", "ragged_metadata"):
        small(A, None, nm, cdiv(T * k, 1024), T * k * 8, T * k * 16 + El * 8, threads=1024, dep=2, graph=graph,
              cite=cite, guessed=1)
    ew(A, None, "gate_scal_gather", T * k, T * k * 8, T * k * 4, cc=0, graph=graph, cite=cite, guessed=1)
    if fw == "trtllm":
        epm = ep > 1
        for nm in ("routing_shift_bitmatrix_range", "routing_clear_bitmatrix", "compaction", "bitmatrix_colsum_ep",
                   "bitmatrix_sort_ep"):
            small(A, epm, nm, cdiv(T * k, 256), T * k * 8, T * k * 8, threads=256, dep=1, graph=graph, cite=cite, guessed=1)
    if fw == "trtllm":
        # Round 3k (C_OAI_T_GLUE): eager torch ops of TritonMXFP4FusedMoEMethod.apply / TritonEPRouter, captured in
        # the graph and not lowered before. Every tag: _maybe_pad_activation = F.pad to k_alignment 128 ->
        # constant_pad_nd: fill_ + copy_ when H % 128 != 0, else clone (1 kernel). rc29 only: the router's
        # scatter_valid_mask (row_sorted_indx != -1) and gather_indx (torch.div trunc) elementwise kernels, and
        # _maybe_remove_padding materialises the slice (.contiguous() copy) when H was padded.
        Hp = cdiv(H, 128) * 128
        padded = Hp > H
        rc29g = np.array([v.endswith("rc29") for v in vs])
        ew(A, padded, "pad_fill", T * Hp, 0, T * Hp * 2, cc=0, graph=graph, cite=C_OAI_T_GLUE)
        ew(A, padded, "pad_copy", T * H, T * H * 2, T * H * 2, cc=0, graph=graph, cite=C_OAI_T_GLUE)
        ew(A, ~padded, "pad_clone", T * H, T * H * 2, T * H * 2, cc=0, graph=graph, cite=C_OAI_T_GLUE)
        ew(A, rc29g, "router_scatter_valid_ne", T * k, T * k * 4, T * k, cc=1, vec=4, graph=graph, cite=C_OAI_T_GLUE)
        ew(A, rc29g, "router_gather_div", T * k, T * k * 4, T * k * 8, cc=4, vec=4, graph=graph, cite=C_OAI_T_GLUE)
        ew(A, rc29g & padded, "unpad_contiguous", T * H, T * H * 2, T * H * 2, cc=0, graph=graph, cite=C_OAI_T_GLUE)
    avg = d["pairs"] / np.maximum(d["n_act"], 1)
    BM = np.clip(2 ** np.ceil(np.log2(np.maximum(avg, 1))), 16, 128)
    # Round 3b, vLLM >= 0.24 (triton_kernels v3.5.1, C_OAI_FLAGS): block_m from the expected tokens per expert
    # max(1, M // n_expts_tot) with M = T*k gathered rows, not from the active experts
    v24 = (fw != "trtllm") & np.array([v >= "0.24" for v in vs])
    tpe = np.maximum(1.0, np.floor(T * k / np.maximum(E, 1)))
    BM = np.where(v24, np.clip(2 ** np.ceil(np.log2(tpe)), 16, 128), BM)
    tiles = np.zeros(n)
    for b in (16, 32, 64, 128):
        tiles = np.where(BM == b, d[f"t{b}"], tiles)
    rc29 = np.array([v.endswith("rc29") for v in vs]) if fw == "trtllm" else np.zeros(n, bool)
    Mg = T * k
    nblk = np.where(Mg <= E, Mg, cdiv(np.maximum(Mg - E + 1, 0), BM) + E - 1)     # RoutingData.n_blocks
    for g, (N_, K_, nm) in enumerate(((2 * I, H, "matmul_ogs_w13"), (H, I, "matmul_ogs_w2_scatter"))):
        BN = np.where(v24, np.where(N_ > 128, 256.0, np.clip(2 ** np.ceil(np.log2(np.maximum(N_, 1))), 16, 128)), 128.0)
        st = np.minimum(4, np.floor(MARLIN_SMEM / (BM * 128 * 2 + 128 * BN * 0.5)))
        oc = np.where(v24, occ_of(256, st * (BM * 128 * 2 + 128 * BN * 0.5), 128), 1.0)
        v2 = np.where(v24, (triton_mma.mma_version(BM.astype(int), BN.astype(int), np.full(n, 128), np.full(n, 8),
                                                   bits=16) == 2).astype(float), 0.0)
        gemm(A, None, nm, m_tiles=tiles, BM=BM, BN=BN, K=K_, N=N_,
             n_act=d["n_act"], a_rows=np.minimum(T, d["pairs"]) if g == 0 else d["pairs"], pairs=d["pairs"],
             wb=WB["w4a16_mxfp4"], ab=2.0, ob=2.0, tc="bf16", occ=oc, dep=2, graph=graph,
             cite=cite + np.where(v24, "; " + C_OAI_FLAGS, ""), guessed=1,
             grid_total=np.where(v24, nblk * cdiv(N_, BN), tiles * cdiv(N_, BN)), mma_v2=v2,
             cc_per_welem_tile=2.0)
        if g == 0:
            # TRT rc29: _swiglu_scalars beta 0 != 1 -> matmul without FusedActivation, then swiglu_torch
            # (TRT@v1.3.0rc29:tensorrt_llm/_torch/moe/fused_moe/fused_moe_triton.py:59-86,489-505): mul(alpha),
            # sigmoid, mul, add(beta), mul on the strided halves
            c29 = "TRT@v1.3.0rc29:tensorrt_llm/_torch/moe/fused_moe/fused_moe_triton.py:59-86,489-505 (swiglu_torch, eager ops captured in the graph)"
            for nm2, sf in (("swiglu_mul_alpha", 0), ("swiglu_sigmoid", 1), ("swiglu_mul_glu", 0), ("swiglu_add_beta", 0),
                            ("swiglu_mul_out", 0)):
                ew(A, rc29, nm2, d["pairs"] * I, d["pairs"] * I * 2 * (2 if nm2 in ("swiglu_mul_glu", "swiglu_mul_out") else 1),
                   d["pairs"] * I * 2, cc=1, sfu=sf, graph=graph, cite=c29, guessed=1)
    ew(A, None, "reduce_topk", T * H, T * k * H * 2, T * H * 2, cc=k, graph=graph, cite=cite, guessed=1)
    return A.out()


# ---------- CUTLASS grouped-GEMM MoE (TRT-LLM CutlassFusedMoE, FlashInfer cutlass_fused_moe)
C_FI_DEF = ("FI=flashinfer@v0.6.12/v0.6.13/v0.6.18(.post1) (vLLM 0.24/0.25/0.30 Dockerfile FLASHINFER_VERSION; "
            "SGLang 0.5.14/0.5.21 pyproject): autotuner.py search_cache -> no cache hit (bundled configs B200/GB200 "
            "only) -> fallback tactic -1; fused_moe/core.py passes [-1,-1]; csrc/fused_moe/cutlass_backend/"
            "flashinfer_cutlass_fused_moe_binding.cu setRunnerProfiles: mAllProfiles.front() for GEMM1 and "
            "mAllProfiles[gemm1_count] for GEMM2; moe_gemm_template_dispatch.h getConfigs = TMA-WS configs first, "
            "finalize-fused and swap_ab copies APPENDED; cutlass_heuristic.cpp get_candidate_tiles_sm90 (grouped, "
            "not weight-only) first = CtaShape128x16x128B, get_candidate_configs_sm90 first cluster 1x1x1 -> "
            "tile 128 tokens x 16 out-features x 128 B of K, no swap_ab, no finalize fusion (separate finalize); "
            "launchers/moe_gemm_tma_ws_launcher.inl:436-442 KernelPtrArrayTmaWarpSpecializedCooperative(FP8FastAccum), "
            "StageCountAutoCarveout, :551 raster AlongN; unchanged in the non-weight-only list through v0.7.0.post1")


C_DG_SLOTS = ("Round 11, compiled (lowering/cubin_facts.yaml jit moe_fi_deepgemm_fp8_block, run 50404956492): the k-loop per "
              "stage and math warp is 4 QGMMA + 119.8 (block_m 128, w13; 112.8 w2) / 108.6 (block_m 64) other instructions "
              "(64 FFMA + 2 FMUL promotion, 3 LDS of the A scales, ~37 uniform descriptor/address ops, SYNCS/WARPGROUP "
              "barrier ops, IMAD/VIADD). Each takes one issue slot of its SM sub-partition, which runs 1 (block_m 64) or 2 "
              "(block_m 128) math warps; in lockstep (C_DG_LOCK) they issue with the tensor pipe idle. CUDA-core ops per "
              "accumulator element per k-block = 64 x math warps x slots / (block_m x block_n), as the Triton k-loop "
              "(Round 5); was 2 (FFMA only)")


def _dg_fi_slots():
    """(block_m, gemm) -> non-MMA SASS instructions per math warp per k-block of the FI deep_gemm k-loop (C_DG_SLOTS);
    (block_m, None) = mean over gemms. A loop without 4 QGMMA and 64 FFMA per drain is not the main loop (skipped)."""
    import yaml
    acc = {}
    for e in yaml.safe_load(open(JIT_FACTS))["jit"]["kernels"].get("moe_fi_deepgemm_fp8_block", []):
        ml, c = e.get("mma_loop") or {}, e["config"]
        nd = (ml.get("waits") or {}).get("wgmma_drain", 0)
        if not nd or ml.get("mma") != 4 * nd or (ml.get("ops") or {}).get("FFMA") != 64 * nd or ml["waits"].get("mbarrier_wait") != nd:
            continue
        v = (ml["instructions"] - ml["mma"]) / nd
        for k in ((c["block_m"], c["gemm"]), (c["block_m"], None)):
            acc.setdefault(k, []).append(v)
    return {k: float(np.mean(v)) for k, v in acc.items()}


def _dgjit_best(m, n, groups, sms=SMS):
    """get_best_gemm_config (TRT jit_utils.cuh:144-245 / FI jit_utils.cuh:64-200), is_grouped_contiguous=False:
    block_m = 64 if m<=64 else 128; block_n in 16..128 step 8 by fewest waves, then best last-wave util, then
    larger block_m / smaller block_n."""
    bm = 64 if m <= 64 else 128
    best = None
    for bn in range(16, 129, 8):
        blocks = -(-m // bm) * -(-n // bn) * groups
        waves = -(-blocks // sms)
        util = blocks % sms or sms
        if best is None or waves < best[0] or (waves == best[0] and (util > best[1] or (util == best[1] and bn < best[3]))):
            best = (waves, util, bm, bn)
    return best[2], best[3]


def _dgjit_gemm(A, mask, d, name, *, T_rows, N_, K_, El, Eg, pairs, nact, tiles_tab, alt, graph, cite, fi=False):
    """TRT / FlashInfer DeepSeek block-scale grouped GEMM (C_BS_T / C_BS_FI): expected_m = cdiv(rows*k, E_global);
    expected_m >= 32 -> GroupedWithOffset (token tile block_m over each expert's rows, block_n over N); else swapAB
    (block_m 128 over N, block_n over tokens). Persistent on 132 SMs, 1 CTA/SM (stages fill 232 KB); promotion: FFMA
    per accumulator element per k-block (2 ops), wait<0> per k-block (u_chain = k-blocks). Round 7: the math WGs run
    in lockstep (C_DG_LOCK) -> ilp 1 at block_m 128 too (was block_m/64, the round-1 drift convention)."""
    n = A.n
    mask = np.ones(n, bool) if mask is None else mask
    k = d["k"]
    exp_m = np.ceil(np.asarray(T_rows, float) * k / np.maximum(Eg, 1))
    if fi:
        # Round 6: FlashInfer passes no expected_m to moeGemm: the runner keeps the one getWorkspaceSize set from the
        # call's num_rows (tokens), so the dispatch threshold (>= 32) and tile_m (64 if <= 64 else 128) see the token
        # count, not tokens per expert (C_EXPM_FI)
        exp_m = np.broadcast_to(np.asarray(T_rows, float), exp_m.shape).copy()
    N_ = np.broadcast_to(np.asarray(N_, float), (n,)); K_ = np.broadcast_to(np.asarray(K_, float), (n,))
    swap = exp_m < 32
    key = pd.DataFrame({"m": exp_m.astype(np.int64), "n": N_.astype(np.int64), "g": np.asarray(El).astype(np.int64),
                        "s": swap})
    u = key.drop_duplicates().reset_index(drop=True)
    res = [(_dgjit_best(int(r.n), int(r.m), int(r.g)) if r.s else _dgjit_best(int(r.m), int(r.n), int(r.g)))
           for r in u.itertuples(index=False)]
    u["bm"] = [x[0] for x in res]; u["bn"] = [x[1] for x in res]
    mm_ = key.merge(u, on=list(key.columns), how="left")
    bm, bn = mm_["bm"].to_numpy(float), mm_["bn"].to_numpy(float)
    tok_tile = np.where(swap, bn, bm)          # token-side tile
    out_tile = np.where(swap, bm, bn)          # output-feature tile
    tiles = np.zeros(n)
    for b in BMS:
        sel = tok_tile == b
        tiles[sel] = tiles_tab[f"t{b}"][sel]
    other = ~np.isin(tok_tile, BMS)
    tiles[other] = np.minimum(pairs[other], cdiv(pairs[other], tok_tile[other]) + nact[other])
    nk = cdiv(K_, 128)
    weight_m = np.where(swap, bm, tok_tile)   # the operand on the 64-row WGMMA side sets the math WGs
    # Round 11 (C_DG_SLOTS): k-loop issue slots from the compiled loop (block_m = the 64-row side; same code per WG)
    F = _dg_fi_slots()
    gm = "w13" if name.endswith("1") else "w2"
    sl = np.array([F.get((int(b), gm), F.get((int(b), None), np.nan)) for b in weight_m])
    wg = np.maximum(weight_m // 64, 1)
    cak = np.where(np.isnan(sl) | swap, 2.0, 64.0 * 4.0 * wg * sl / (tok_tile * out_tile))   # swapAB not compiled
    if not R11_SLOTS:
        cak = np.full(n, 2.0)
    gemm(A, mask, name, m_tiles=tiles, BM=tok_tile, BN=out_tile, K=K_, N=N_, n_act=nact, a_rows=pairs, pairs=pairs,
         wb=WB["fp8_block"], ab=1.0, ob=2.0, tc="fp8", occ=1.0, persistent=1, dep=2, graph=graph, cite=cite + "; " + C_DG_TILE + "; " + C_DG_LOCK + "; " + C_DG_DRAIN + "; " + C_DG_SLOTS + "; " + C_PERSIST, guessed=0,
         alt=alt, ilp=1.0, cc_per_acc_k=cak, BK=128.0, l2_a_rows=pairs, pack=R11_PACK,
         smem_tile=_smem_tile(weight_m, np.where(swap, tok_tile, out_tile), K_, np.maximum(weight_m // 64, 1),
                              tok_tile * out_tile * 2.0, sfa=np.where(swap, 0.0, tok_tile * 4.0)),
         **_dg_kchain(np.maximum(weight_m // 64, 1), nk, gdep=1.0, lockstep=True))


def lower_cutlass(df, d, fw, router="trtllm", gated=None, M=None, pairs=None, nact=None, maxc=None, tiles_tab=None,
                  router_T=None, router_E=None, fi_default=False, router_kind=None, router_ng=None, Eg=None):
    n = len(df)
    dt = df["moe_dtype"].astype(str).to_numpy()
    blk = dt == "fp8_block"
    # Round 2: fp8_block never takes a CUTLASS tactic: BlockScaleFC1/FC2 -> DeepGEMM-JIT grouped GEMM (one alt)
    if blk.any() and (~blk).any():
        parts = []
        for msk in (blk, ~blk):
            ii = np.nonzero(msk)[0]
            sub = lambda v: (v[ii] if isinstance(v, np.ndarray) and v.ndim == 1 and len(v) == n else v)
            tt = None if tiles_tab is None else {kk: sub(vv) for kk, vv in tiles_tab.items()}
            Lp = lower_cutlass(df.iloc[ii].reset_index(drop=True), {kk: sub(vv) for kk, vv in d.items()}, fw, router,
                               sub(gated), sub(M), sub(pairs), sub(nact), sub(maxc), tt, sub(router_T), sub(router_E),
                               fi_default, sub(router_kind), sub(router_ng), sub(Eg))
            Lp["row"] = ii[Lp["row"].to_numpy()]
            parts.append(Lp)
        return pd.concat(parts, ignore_index=True)
    A = Acc(n)
    H, I, El, k = d["H"], d["I"], d["El"], d["k"]
    T = d["T"] if M is None else M
    pairs = d["pairs"] if pairs is None else pairs
    nact = d["n_act"] if nact is None else nact
    maxc = d["maxc"] if maxc is None else maxc
    gated = np.ones(n, bool) if gated is None else np.asarray(gated, bool)
    Eg = d["E"] if Eg is None else Eg
    graph = 1
    wb = np.array([WB[x] for x in dt])
    ab = np.array([AB[x] for x in dt])
    tcs = np.array([TC[x] for x in dt])
    pt = dt == "fp8"
    N1 = np.where(gated, 2 * I, I)
    # tile alternatives: (out-feature tile, token tile); swap_ab puts tokens on the narrow side
    tt = np.clip(2 ** np.ceil(np.log2(np.maximum(maxc, 1))), 16, 256)
    alts = [("swapab_fit", 128.0, tt), ("swapab_half", 128.0, np.maximum(16.0, tt / 2)), ("noswap_128x128", 128.0, 128.0)]
    if fi_default:          # no autotune: the one default tactic (C_FI_DEF)
        alts = [("fi_default_128x16", 16.0, 128.0)]
    if blk.all():
        alts = [("dg_jit", 0.0, 0.0)]
    bs_cite = C_BS_FI if router in ("vllm", "sglang") else C_BS_T
    tab = d if tiles_tab is None else tiles_tab
    for a, (tag, bo, btok) in enumerate(alts):
        btok = np.broadcast_to(np.asarray(btok, float), (n,))
        if router is not None:
            _router(A, d, None, router, graph, T=router_T, E=router_E, alt=a, kind=router_kind, ng=router_ng,
                    cite=C_TOPK_V if router == "vllm" else None)
        ew(A, pt, "static_fp8_quant", T * H, T * H * 2, T * H, cc=2, graph=graph, cite=C_CUT_T, alt=a)
        # fused prologue needs T<=256, log2(El+1)+1<=9 AND topk in {1,2,4,6,8} (C_CUT_T :511-576)
        fused = (T <= 256) & (El + 1 < 512) & np.isin(k, [1, 2, 4, 6, 8])
        small(A, fused, "fusedBuildExpertMapsSortFirstToken", 1, T * k * 8, T * k * 12 + El * 8, threads=256, dep=3,
              graph=graph, cite=C_CUT_T, alt=a)
        for nm in ("blockExpertPrefixSum", "globalExpertPrefixSum", "mergeExpertPrefixSum"):
            small(A, ~fused, nm, np.minimum(cdiv(T * k, 256), SMS * 8), T * k * 4, T * k * 8 + El * 8, threads=256,
                  dep=2, graph=graph, cite=C_CUT_T, alt=a)
        ew(A, None, "expandInputRows", pairs * H, T * H * ab, pairs * H * ab, cc=1, graph=graph, cite=C_CUT_T,
           alt=a, maxgrid=SMS * 8, l2=pairs * H * ab * 2)
        small(A, ~blk, "computeStridesTmaWS", cdiv(El, 128), El * 64, El * 256, threads=128, dep=2, graph=graph,
              cite=C_CUT_T, alt=a)
        for g in (0, 1):
            N_ = N1 if g == 0 else H
            K_ = H if g == 0 else I
            if g == 1:
                _act(A, None, pairs, I, gated, ab, graph, cite=C_CUT_T, alt=a, name="doActivation")
            if tag == "dg_jit":
                # moeGemm internal_quantize_a: bf16 input -> 1x128 fp8 + scales before each grouped GEMM (C_BS_T)
                _scale_1x128_grouped(A, None, pairs, K_, El, graph, cite=C_SC1X128, alt=a)
                _dgjit_gemm(A, None, d, f"dg_jit_grouped_gemm{g + 1}", T_rows=T, N_=N_, K_=K_, El=El, Eg=Eg,
                            pairs=pairs, nact=nact, tiles_tab=tab, alt=a, graph=graph,
                            cite=bs_cite + ("; " + C_EXPM_FI if router in ("vllm", "sglang") else ""),
                            fi=router in ("vllm", "sglang"))
                continue
            if fi_default:
                # 128 token rows x 16 output features; cooperative (2 consumer WGs on one tile, lockstep:
                # ilp 1), persistent, 1 CTA/SM (stage count fills smem: StageCountAutoCarveout). A rows of a
                # partial tile are not fetched (per-expert TMA descriptors from computeStridesTmaWS, M_e rows)
                m_tiles = _tiles_for(d, np.full(n, 128.0), tiles_tab)
                for t in np.unique(tcs):
                    mm = tcs == t
                    ch = _ptr_array_chain(m_tiles * cdiv(N_, 16.0), nact, El, extra=(dt == "fp8").astype(float))
                    gemm(A, mm, f"grouped_gemm{g + 1}_{tag}", m_tiles=m_tiles, BM=128.0, BN=16.0, K=K_, N=N_,
                         n_act=nact, a_rows=pairs, pairs=pairs, wb=wb, ab=ab, ob=2.0, tc=t, occ=1.0, persistent=1,
                         dep=2, graph=graph, cite=C_FI_DEF + "; " + C_SMEM_TMAWS + "; " + C_PTR_ARRAY, guessed=0,
                         alt=a, l2_a_rows=pairs, smem_tile=_smem_tile(128.0, 16.0, K_ * ab, 2.0, 128.0 * 16.0 * 2.0),
                         **ch)
                continue
            if a < 2:
                tiles_m = _tiles_for(d, btok, tiles_tab)      # token tiles per expert
                m_tiles, BMx, BNx = tiles_m, btok, bo
            else:
                m_tiles, BMx, BNx = _tiles_for(d, np.full(n, 128.0), tiles_tab), 128.0, 128.0
            BMa = np.broadcast_to(np.asarray(BMx, float), (n,))
            stg_smem = 4 * (BMa * 128 + BNx * 128)                 # 128B K-tile, ~4 stages (guessed)
            oc = occ_of(256, np.minimum(stg_smem, 200 * 1024), 128)
            oc = np.minimum(oc, 1.0)
            for t in np.unique(tcs):
                mm = tcs == t
                gemm(A, mm, f"grouped_gemm{g + 1}_{tag}", m_tiles=m_tiles, BM=BMa, BN=BNx, K=K_, N=N_, n_act=nact,
                     a_rows=pairs, pairs=pairs, wb=wb, ab=ab, ob=2.0, tc=t, occ=oc, persistent=1, dep=2,
                     graph=graph, cite=C_TILE_T + "; " + C_SMEM_TMAWS, guessed=1, alt=a,
                     smem_tile=_smem_tile(BNx, BMa, K_ * ab, 2.0, BMa * BNx * 2.0))   # swap_ab: weights on the WG-split A side
        small(A, None, "finalizeMoeRouting", T, pairs * H * 3 + T * H * 2, pairs * H * 2 + T * H * 2 + pairs * 8,
              threads=256, graph=graph, cite=C_FI_DEF if fi_default else C_CUT_T, alt=a,
              guessed=0 if (fi_default or tag == "dg_jit") else 1)
    return A.out()


def _tiles_for(d, bm, tiles_tab=None):
    """Sum over local experts of ceil(c/bm) for per-row bm (bm in BMS)."""
    tab = d if tiles_tab is None else tiles_tab
    out = np.zeros(len(bm))
    for b in BMS:
        sel = np.asarray(bm) == b
        if sel.any():
            out[sel] = tab[f"t{b}"][sel]
    return out


# ------------------------------------------------------------------------------------ table fns
FAMILY = {
    "vllm_fused_moe": "triton_v", "vllm_unquantizedfusedmoe_triton_tritonexperts": "triton_v",
    "vllm_fp8moe_triton_tritonexperts": "triton_v", "sglang_fused_moe_triton": "triton_s",
    "vllm_marlin_int4_moe": "wna16_v19", "vllm_compressedtensorswna16marlinmoe_marlin_marlinexperts": "marlin_v",
    "vllm_compressedtensorswna16moe_marlin_marlinexperts": "marlin_v",
    "vllm_compressedtensorsw4a4mxfp4moe_marlin_marlinexperts_situ_as_silu": "marlin_v",
    "sglang_marlin_moe": "marlin_s", "sglang_marlin_moe_situ_as_silu": "marlin_s",
    "vllm_gptossmxfp4moe_triton_oaitritonmxfp4expertsmonolithic": "oai_v", "vllm_mxfp4_moe": "oai_v",
    "moe_torch_flow": "oai_t",
    "moe_torch_flow_cutlass": "cutlass_t", "moe_torch_flow_nongated": "cutlass_t_ng",
    "vllm_fp8moe_flashinfer_cutlass_flashinferexperts": "cutlass_fi_v",
    "vllm_modeloptfp8moe_flashinfer_cutlass_flashinferexperts": "cutlass_fi_v",
    "sglang_flashinfer_cutlass_moe": "cutlass_fi_s",
    "vllm_mxfp8moe_humming": "triton_v",          # Round 3b, BLIS pin only (WB["w8a16_mxfp8"] note), guessed
    "vllm_mxfp8moe_marlin": "marlin_v",           # Round 3x: MiniMax-M3 image (C_MARLIN_MXFP8)
}


C_MXFP4_NOEP = ("Round 3x: harness entry. src-aic@ed15900c6:collector/vllm/collect_moe_v2.py:279-295 builds FusedMoE(..., "
                "tp_size=moe_tp_size, dp_size=1, ep_size=moe_ep_size) under a default VllmConfig; vLLM@v0.19.0 "
                "fused_moe/layer.py:308-314 passes only tp/dp/pcp to FusedMoEParallelConfig.make, and config.py:1084-1087 "
                "use_ep needs parallel_config.enable_expert_parallel (default False) -> ep_size is ignored, all E experts are "
                "local (measured t identical across ep 1..128, halves with tp). Lowered with ep = 1; power-law rows keep the "
                "ep-shaped generator only through its expert counts over all E (rank-0 draw not reproduced)")


def lower_moe_table(df):
    df = df.reset_index(drop=True)
    noep = ((df["kernel_source"] == "vllm_mxfp4_moe") & (df["collection"] == "vllm/0.19.0")).to_numpy()
    if noep.any():
        df = df.copy()
        df.loc[noep, "moe_ep_size"] = 1
    d = attach_stats(df, prep(df))
    # tuned-config snapshot for the Triton rows
    tri = df["kernel_source"].map(FAMILY).isin(["triton_v", "triton_s"])
    if tri.any():
        need, need_dn = set(), set()
        sub = df[tri]
        for r in sub[["kernel_source", "version", "num_experts", "moe_ep_size", "inter_size", "moe_tp_size", "moe_dtype"]].drop_duplicates().itertuples(index=False):
            fw = "sglang" if r.kernel_source.startswith("sglang") else "vllm"
            dt = "bfloat16" if ((fw == "sglang" and r.moe_dtype == "w4a16_mxfp4") or r.moe_dtype == "w8a16_mxfp8") else r.moe_dtype
            key = (fw, FW_TAG[r.version], int(r.num_experts // r.moe_ep_size), int(r.inter_size // r.moe_tp_size), dt)
            need.add(key)
            if fw == "sglang" and r.version != "0.5.10":
                need_dn.add(key[1:])
        if any(f"{a}|{b}|{c}|{e}|{f}" not in _cfg_cache() for a, b, c, e, f in need):
            build_config_cache(need)
        if any(f"sglang|{b}|{c}|{e}|{f}|down" not in _cfg_cache() for b, c, e, f in need_dn):
            build_down_cache(need_dn)
    out = []
    fam = df["kernel_source"].map(FAMILY).to_numpy()
    if pd.isna(fam).any():
        raise SystemExit(f"unmapped kernel_source {sorted(set(df.kernel_source[pd.isna(fam)]))}")
    for f in np.unique(fam):
        idx = np.nonzero(fam == f)[0]
        sdf = df.iloc[idx].reset_index(drop=True)
        sd = {k: v[idx] for k, v in d.items()}
        ns = len(sdf)
        if f == "triton_v":
            L = lower_triton(sdf, sd, "vllm", None)
        elif f == "triton_s":
            # Round 2: w4a16_mxfp4 is bf16 Triton after the load-time upcast (lower_triton), not OAI matmul_ogs
            L = lower_triton(sdf, sd, "sglang", None)
        elif f == "wna16_v19":
            L = lower_wna16_v19(sdf, sd)
        elif f in ("marlin_v", "marlin_s"):
            L = lower_marlin(sdf, sd, "vllm" if f == "marlin_v" else "sglang")
        elif f in ("oai_v", "oai_t"):
            L = lower_oai(sdf, sd, "vllm" if f == "oai_v" else "trtllm")
        elif f in ("cutlass_t", "cutlass_t_ng"):
            # Round 2: rc29 moe_torch_flow_nongated rows ran gated SwiGLU: the collector passes activation_type only
            # if create_moe accepts it (AISim@3c6b058f:python/aisimulate/collector/trtllm/collect_moe.py:589-590) and
            # create_moe@v1.3.0rc29 takes `activation`, not `activation_type` (TRT@v1.3.0rc29:tensorrt_llm/_torch/moe/
            # fused_moe/create_moe.py:268-285), so DEFAULT_MOE_ACTIVATION = SwigluActivation() ran (activation.py:260)
            rc29 = sdf["version"].astype(str).str.endswith("rc29").to_numpy()
            gated = np.full(ns, f == "cutlass_t") | rc29
            L = lower_cutlass(sdf, sd, "trtllm", router="trtllm", gated=gated, router_kind=trt_router_kind(sdf))
        elif f == "cutlass_fi_v":
            # bf16 / fp8 per-tensor: default tactic (C_FI_DEF); fp8_block: DeepSeek block-scale runner -> DeepGEMM-JIT
            # grouped GEMM (C_BS_FI) inside lower_cutlass. Nemotron relu2 rows non-gated (vLLM collector activation)
            kind, ng = vllm_router_kind(sdf)
            L = lower_cutlass(sdf, sd, "vllm", router="vllm", fi_default=True, gated=~relu2_mask(sdf),
                              router_kind=kind, router_ng=ng)
        elif f == "cutlass_fi_s":
            # SGL@v0.5.14 quantization/unquant.py:505-521 / v0.5.21 moe_runner/flashinfer_cutlass.py:169-183,308-329:
            # cutlass_fused_moe, no autotune, ActivationType Relu2 when is_gated false; framework biased grouped TopK
            fwk, grp = sgl_framework(sdf)
            kind = np.where(grp, "grouped", "softmax").astype(object)
            L = lower_cutlass(sdf, sd, "sglang", router="sglang", fi_default=True, gated=~relu2_mask(sdf),
                              router_kind=kind)
        L["row"] = idx[L["row"].to_numpy()]
        out.append(L)
    L = _recite(pd.concat(out, ignore_index=True), df, "moe")
    if noep.any():
        m = noep[L["row"].to_numpy()]
        L.loc[m, "cite"] = L.loc[m, "cite"].astype(str) + "; " + C_MXFP4_NOEP
    return L


ENGINE_OF = {"vllm": "VLLM", "sglang": "SGL", "trtllm": "TRT"}


def _recite(L, df, table):
    """Round 2 citation repoint: every launch carries the producing collector@commit and its row's engine tag;
    '<tag>' placeholders are filled; TRT rc29 moved files are re-pathed; UNVERIFIABLE entries -> guessed=1."""
    coll = df["collection"].astype(str).to_numpy()[L["row"].to_numpy()]
    ks = df["kernel_source"].astype(str).to_numpy()[L["row"].to_numpy()] if "kernel_source" in df else np.full(len(L), table)
    cite = L["cite"].astype(str).to_numpy().copy()
    g = L["guessed"].to_numpy().copy()
    for c in np.unique(coll):
        fw, v = c.split("/")
        tag = FW_TAG.get(v, "v" + v)
        m = coll == c
        base = pd.Series(cite[m])
        base = base.str.replace("@<tag>", "@" + tag, regex=False)
        if v.endswith("rc29"):
            base = (base.str.replace("cpp/tensorrt_llm/kernels/cutlass_kernels/moe_gemm/moe_kernels.cu",
                                     "cpp/tensorrt_llm/kernels/cutlass_kernels/moe_gemm/moe_kernels.cu (rc29: moved to "
                                     "cpp/tensorrt_llm/kernels/moe/cutlass/moe_kernels.cu, prologue :513-578, runMoe :4600-4761)",
                                     regex=False)
                    .str.replace("tensorrt_llm/_torch/modules/fused_moe/", "tensorrt_llm/_torch/moe/fused_moe/", regex=False))
        col = COLLECTOR.get((table, c), "producing collector: see audit_moe_sparse_comm.json")
        cite[m] = (base + f"; ROW={ENGINE_OF.get(fw, fw)}@{tag}; COL={col}").to_numpy()
    for (tb, k_, c_), why in UNVERIFIABLE.items():
        if tb != table:
            continue
        m = (ks == k_) & (coll == c_)
        g[m] = 1
        cite[m] = np.char.add(cite[m].astype(str), f"; UNVERIFIABLE: {why}")
    L["cite"] = cite
    L["guessed"] = g
    return L


def _guess(L):
    L["guessed"] = 1.0
    return L


# ---------- wideep_moe (TRT-LLM WideEP compute, fp8_block CUTLASS/DeepGEMM-JIT blockscale)
def lower_wideep_trt(df):
    df = df.reset_index(drop=True)
    d = prep(df)
    n = len(df)
    eplb = df["distribution"].str.endswith("_eplb").to_numpy()
    base = df["distribution"].str.replace("_eplb", "", regex=False)
    # Round 2: the collector replicates ONE power-law draw 5x (audit: src-aic@297f15061) -> draws=1
    d = attach_stats(df.assign(distribution=base), d, draws=1)
    slots = df["num_slots"].to_numpy(float)
    El = np.floor(slots / d["ep"])
    d["El"] = El
    M = df["rank0_num_tokens"].to_numpy(float)
    # EPLB: hot experts replicated and placed to balance ranks -> local slot loads ~ even (guessed)
    pe = d["T"] * d["k"] / d["ep"]
    pairs = np.where(eplb, np.maximum(pe, M), np.maximum(d["pairs"], np.minimum(M, d["pairs"] + 0)))
    nact = np.where(eplb, np.minimum(El, pairs), d["n_act"])
    per = pairs / np.maximum(nact, 1)
    tab = {}
    for b in BMS:
        tab[f"t{b}"] = np.where(eplb, nact * cdiv(per, b), d[f"t{b}"])
    maxc = np.where(eplb, np.ceil(per), d["maxc"])
    dp = np.where(d["T"] < d["ep"], d["T"], np.floor(d["T"] / d["ep"]))
    # Round 2: Renormalize over E = num_slots (256/288/384) > 128 -> torch path at rc10 (C_ROUTE_T :465); fp8_block
    # -> torch.ops.trtllm.fused_moe with use_deepseek_fp8_block_scale -> DeepGEMM-JIT grouped GEMM (C_BS_T), no
    # Python input quant (ops/moe_op_cutlass.py@v1.3.0rc10:488-489); expected_m over the global slots
    L = lower_cutlass(df, d, "trtllm", router="trtllm", M=M, pairs=pairs, nact=nact, maxc=maxc, tiles_tab=tab,
                      router_T=dp, router_E=slots, router_kind=trt_router_kind(df, E=slots), Eg=slots)
    L["cite"] = L["cite"].astype(str) + "; " + C_COL_WT
    return _recite(L, df.assign(kernel_source=df.get("kernel_source", "wideep_compute_cutlass")), "wideep_moe")


# ---------- SGLang DeepEP expert compute (DeepGEMM grouped fp8)
def _deepep_counts(df, phase):
    """Per-row local counts. context uniform: N*topk//E per local expert; decode uniform:
    COL:collect_deepep_moe.py:767-777; power-law: the same generator (rank-0 local)."""
    rows = []
    cache = {}
    for r in df[["num_tokens", "num_experts", "topk", "moe_ep_size", "distribution"]].itertuples(index=False):
        key = tuple(r)
        if key not in cache:
            N, E, k, ep, dist = int(r[0]), int(r[1]), int(r[2]), int(r[3]), r[4]
            El = E // ep
            if dist == "uniform":
                if phase == "context":
                    c = np.full(El, N * k // E)
                else:
                    num_token = N // ep
                    base = int(num_token * k) * ep // E
                    c = np.full(El, base) if base else (np.arange(El) < num_token * k).astype(int)
                draws = [c]
            else:
                alpha = float(dist.split("_")[-1])
                rng = np.random.default_rng(zlib.crc32(repr(key).encode()))
                draws = [_power_law_counts(rng, N, E, k, ep, alpha)[:El] for _ in range(5)]
            # Round 2: uniform rows feed UNPADDED num_recv (src-aic@9bfd8e68c:collector/sglang/collect_wideep_deepep_moe.py
            # :202-207; @feebdae3d :241) and all_tokens = sum(num_recv) (SGL deep_gemm.py:506); power-law rows come
            # from helper power_law_deepep_* which pads each expert to 128 (helper.py@9bfd8e68c:854)
            pad = dist != "uniform"
            st = [_stats(c, 0, k) | {"pad128": float((np.ceil(c / 128) * 128).sum()) if pad else float(c.sum())}
                  for c in draws]
            cache[key] = {kk: float(np.mean([s[kk] for s in st])) for kk in st[0]}
        rows.append(cache[key])
    return pd.DataFrame(rows)


def _dg_sgl_best(m, n, groups, block_ms, sms=SMS):
    """DeepGEMM sgl-project@ffe2b6b9 get_best_config (C_DG_HEUR) for the SM90 fp8 1D2D kernel, bf16 out:
    block_n 16..256 step 16, block_n>128 legal only for 144/160/192; fewest waves, then last-wave util, then the
    tie rules of common.hpp:190-203."""
    bns = [b for b in range(16, 257, 16) if b <= 128 or b in (144, 160, 192)]
    best = None
    for bm in block_ms:
        for bn in bns:
            if not (bm <= 128 or bn <= 128):
                continue
            blocks = -(-m // bm) * -(-n // bn) * groups
            waves = -(-blocks // sms)
            util = blocks % sms or sms
            if best is None or waves < best[0]:
                ok = True
            elif waves == best[0]:
                ok = util > best[1]
                if util == best[1]:
                    ok |= (bm == best[2] and bn < best[3]) or (bn == best[3] and bm < best[2]) or \
                          (bm != best[2] and bn > best[3] and bn <= n and bm <= m)
            else:
                ok = False
            if ok:
                best = (waves, util, bm, bn)
    return best[2], best[3]


def lower_deepep(df, phase):
    df = df.reset_index(drop=True)
    n = len(df)
    d = prep(df)
    st = _deepep_counts(df, phase)
    for c in st.columns:
        d[c] = st[c].to_numpy(float)
    A = Acc(n)
    H = np.ceil(d["H"] / 128) * 128
    I, El, N = d["I"], d["El"], d["T"]
    graph = 0 if phase == "context" else 1
    cite = C_DG + "; " + C_COL_DE
    if phase == "context":
        Mtot = d["pad128"]
        # Round 1, eager region (CUDA events around run_moe_core after a sync, C_COL_DE): framework ops on
        # the host critical path, from SGL@v0.5.10 == v0.5.6.post2 (identical) moe_runner/deep_gemm.py
        # pre_permute_deepep_normal_to_deep_gemm :497-587 (4 torch.empty/empty_like + pinned torch.tensor +
        # .cuda copy + empty_like = 7; 2 dispose_tensor = 4), _run_contiguous_gemm :134-215 (3 torch.empty,
        # 2 tma_align_input_scale allocs, per_token_group_quant x_q/x_s = 2, 2 dispose_tensor = 4 -> 11),
        # post_permute :589-614 (1 torch.empty). DEEPGEMM_SCALE_UE8M0 = False on sm90
        # (deep_gemm_wrapper/configurer.py:24-25) -> tma_align_input_scale runs twice (launches below).
        HOST_OPS_CTX = 7 + 4 + 11 + 1
        ew(A, None, "ep_scatter_1", El * 128, N * d["k"] * 4, El * 8 + Mtot * 4, cc=4, graph=graph, cite=cite, guessed=1)
        small(A, None, "h2d_num_recv", 1, 0, El * 4, threads=32, graph=graph, cite=cite, host_ops=HOST_OPS_CTX)
        ew(A, None, "ep_scatter_2", N * H, N * H * (1 + 4.0 / 128), Mtot * H * (1 + 4.0 / 128), cc=1, graph=graph,
           cite=cite, guessed=1, maxgrid=8192)
        BM = 128.0
        tiles = cdiv(Mtot, 128)
        for g, (N_, K_) in enumerate(((2 * I, H), (H, I))):
            if g == 1:
                _act(A, None, Mtot, I, True, 2.0, graph, cite=cite)
                _quant_group(A, None, Mtot, I, graph, cite=cite)
            sc = Mtot * K_ / 128 * 4                               # fp32 scales -> TMA-aligned column-major copy
            small(A, None, f"tma_align_input_scale_{g + 1}", np.minimum(Mtot, 8192), sc, 2 * sc, threads=128,
                  graph=graph, cite="SGL@v0.5.10:python/sglang/srt/layers/moe/ep_moe/kernels.py:946-965 (grid min(m,8192))")
            # Round 2: block_n from the contiguous-layout heuristic (block_m = 128, groups 1) (C_DG_HEUR)
            BN = np.array([_dg_sgl_best(int(m_), int(n_), 1, (128,))[1] for m_, n_ in
                           zip(np.maximum(Mtot, 1), np.broadcast_to(N_, (n,)))], float)
            nk = cdiv(K_, 128)
            gemm(A, None, f"m_grouped_fp8_contiguous_{g + 1}", m_tiles=tiles, BM=BM, BN=BN, K=K_, N=N_,
                 n_act=d["n_act"], a_rows=Mtot, pairs=Mtot, wb=WB["fp8_block"], ab=1.0, ob=2.0, tc="fp8", occ=1.0,
                 persistent=1, pack=R11_PACK, dep=2, graph=graph, cite=cite + "; " + C_DG_HEUR + "; " + C_DG_TILE + "; " + C_DG_VALID + "; " + C_PERSIST,
                 guessed=0, ilp=2.0, cc_per_acc_k=2.0, BK=128.0, **_dg_kchain(2.0, nk, gdep=2.0),
                 smem_tile=_smem_tile(BM, BN, K_, 2.0, BM * BN * 2.0, sfa=BM * 4.0))
        ew(A, None, "ep_gather", N * H, d["pairs"] * H * 2, N * H * 2, cc=d["k"], graph=graph, cite=cite, guessed=1)
    else:
        exp_m = np.ceil(d["pairs"] / np.maximum(El, 1))
        mn = 128 * d["ep"]                                          # masked buffer rows per expert (num_max_dispatch)
        for g, (N_, K_) in enumerate(((2 * I, H), (H, I))):
            # Round 2: get_mn_major_tma_aligned_tensor on the fp32 scales before each masked GEMM = DeepGEMM
            # transpose_fp32, grid (cdiv(mn,64), El), 512 threads (SGL deep_gemm.py:254,320; C_DG_HEUR smxx_layout)
            sfk = cdiv(K_, 128)
            small(A, None, f"transpose_fp32_{g + 1}", cdiv(mn, 64) * El, 0, 2 * El * mn * sfk * 4, threads=512,
                  graph=graph, cite=C_DG + "; " + C_DG_HEUR)
            if g == 1:
                # Triton silu_and_mul_masked_post_quant_fwd: grid (I/128, 64 if El<4 else 32, El), num_warps=1
                # (SGL ep_moe/kernels.py:390-410; _MASKED_GEMM_FAST_ACT off)
                small(A, None, "silu_and_mul_masked_post_quant", cdiv(I, 128) * np.where(El < 4, 64, 32) * El,
                      d["pairs"] * I * 6, d["pairs"] * 2 * I * 2 + d["pairs"] * I * (1 + 4.0 / 128), sfu=d["pairs"] * I * 2,
                      threads=32, graph=graph, cite=C_DG)
            # Round 2: BM/BN from the masked heuristic over expected_m (block_m {64,128}) (C_DG_HEUR)
            key = pd.DataFrame({"m": np.maximum(exp_m, 1).astype(int), "n": np.broadcast_to(N_, (n,)).astype(int),
                                "g": El.astype(int)})
            u = key.drop_duplicates().reset_index(drop=True)
            bb = [_dg_sgl_best(int(r.m), int(r.n), int(r.g), (64, 128)) for r in u.itertuples(index=False)]
            u["BM"] = [b[0] for b in bb]; u["BN"] = [b[1] for b in bb]
            mm = key.merge(u, on=["m", "n", "g"], how="left")
            BM, BN = mm["BM"].to_numpy(float), mm["BN"].to_numpy(float)
            tiles = np.where(BM == 64, d["t64"], d["t128"])
            nk = cdiv(K_, 128)
            gemm(A, None, f"m_grouped_fp8_masked_{g + 1}", m_tiles=tiles, BM=BM, BN=BN, K=K_, N=N_,
                 n_act=d["n_act"], a_rows=d["pairs"], pairs=d["pairs"], wb=WB["fp8_block"], ab=1.0, ob=2.0, tc="fp8",
                 occ=1.0, persistent=1, pack=R11_PACK, dep=2, graph=graph, cite=cite + "; " + C_DG_HEUR + "; " + C_DG_TILE + "; " + C_DG_VALID + "; " + C_PERSIST,
                 guessed=0, ilp=np.maximum(BM // 64, 1), cc_per_acc_k=2.0, BK=128.0, mma_rows=d["t64"] * 64.0,
                 **_dg_kchain(np.maximum(BM // 64, 1), nk, gdep=2.0),
                 smem_tile=_smem_tile(BM, BN, K_, np.maximum(BM // 64, 1), BM * BN * 2.0, sfa=BM * 4.0))
    return _recite(A.out(), df.assign(kernel_source="deepepmoe"), f"wideep_{phase}_moe")


TABLES = {
    ("moe", "moe"): lower_moe_table,
    ("moe", "wideep_moe"): lower_wideep_trt,
    ("moe", "wideep_context_moe"): lambda df: lower_deepep(df, "context"),
    ("moe", "wideep_generation_moe"): lambda df: lower_deepep(df, "generation"),
}


# ------------------------------------------------------------------------------------ self-check
def _selfcheck():
    import torch
    sys.path.insert(0, os.path.dirname(HERE))
    import common
    for (dr, tb), fn in TABLES.items():
        df = common.load("h200_sxm", dr, tb).reset_index(drop=True)
        L = fn(df)
        num = [c for c in launch.NUM if c in L.columns]
        bad = ~np.isfinite(L[num].to_numpy(float)).all(1)
        cov = np.bincount(L["row"].to_numpy(), minlength=len(df)) > 0
        print(f"== {tb}: rows={len(df)} launches={len(L)} covered={cov.mean():.4f} nonfinite={int(bad.sum())}")
        pred = launch.row_time(torch.as_tensor(launch.PRIOR_MU), launch.tensors(L), launch.Chip(), len(df), "waves").numpy()
        r = df["t"].to_numpy() / pred
        g = pd.DataFrame({"ks": df["kernel_source"], "r": r})
        q = g.groupby("ks")["r"].quantile([0.1, 0.5, 0.9]).unstack()
        q["n"] = g.groupby("ks").size()
        print(q.to_string(float_format=lambda x: f"{x:.3g}"))


if __name__ == "__main__":
    _selfcheck()
