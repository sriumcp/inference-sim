"""Breadth-pass lowering, group "mla": MLA attention kernels, MLA modules, absorbed MLA BMMs, GLM-5.3 sparse MLA.

Tables (h200_sxm):
  mla/context_mla, mla/generation_mla            bare attention call (SGLang fa3, TRT-LLM default)
  mla/mla_context_module, mla/mla_generation_module   whole DeepseekV2 MLA attention module (vLLM, TRT-LLM)
  mla/wideep_context_mla, mla/wideep_generation_mla   SGLang self_attn module, fp8_block (legacy collector)
  mla_bmm/mla_bmm                                absorbed W_UK / W_UV batched GEMMs
  glm53_attention/glm53_attention_module         GLM-5.3 NoPE sparse-MLA module with IndexPool indexer

Citations and what is guessed: LOWER_mla.md.  Each fn(df) returns launch.frame rows; one alt per row
(no unresolved runtime choice is modelled as alts in this breadth pass: choices are guessed=1 instead).
"""
from __future__ import annotations

import functools
import json
import os
import sys

import numpy as np
import pandas as pd

HERE = os.path.dirname(os.path.abspath(__file__))
sys.path.insert(0, HERE)
import launch  # noqa: E402

SMS = 132
L2_BYTES = 50 * 1024 * 1024

# DeepSeek-V3 MLA geometry (collector constants: sglang/collect_mla.py:44-47, trtllm Scenario, vLLM HF config)
HID, QLORA, KVLORA, ROPE, NOPE, VHD = 7168, 1536, 512, 64, 128, 128
LAT = KVLORA + ROPE                 # 576: latent row (c_kv | k_pe)

# ------------------------------------------------------------------ citations
# Per-collection citations (Round 2, audit/audit_dense.json). Cites below may hold <TOKEN> placeholders that
# resolve() replaces with the text for the row's collection, so every row cites the build that produced it.
# FA3 builds (tile_size.h / heuristics.h / flash_api.cpp / flash_prepare_scheduler.cu line numbers read at each pin):
#   pin source: sglang 0.5.6.post2/0.5.10/0.5.14 sgl-kernel/CMakeLists.txt (0.5.14: :84 at the sglang-kernel 0.4.4 bump
#   3e97c9239f); 0.5.21 python/sglang/kernels/aot/CMakeLists.txt:85; vLLM cmake/external_projects/vllm_flash_attn.cmake.
_FA3 = {   # build, tile_size_fwd_sm90 lines, num_splits_heuristic, should_pack_gqa, get_num_splits, prepare call, combine call
    "sglang/0.5.6.post2": ("sgl-project/sgl-attn@f20a523294", "10-54", 25, 9, 422, 638, 1178, "141-163"),
    "sglang/0.5.10": ("sgl-project/sgl-attn@bcf72ccc68", "10-70", 33, 17, 422, 638, 1178, "141-163"),
    "sglang/0.5.14": ("sgl-project/sgl-attn@65c54cc5a6", "10-70", 33, 17, 426, 642, 1220, "141-163"),
    "sglang/0.5.21": ("sgl-project/sgl-attn@f89bc23066", "10-70", 33, 17, 426, 649, 1227, "141-163"),
    "vllm/0.24.0": ("vllm-project/flash-attention@803020a8fa", "10-93", 32, 16, 468, 696, 1274, "144-166"),
    "vllm/0.25.0": ("vllm-project/flash-attention@2c839c3374", "10-93", 32, 16, 468, 696, 1274, "144-166"),
    "vllm/0.30.0": ("vllm-project/flash-attention@506341a143", "10-93", 32, 16, 498, 722, 1299, "144-166"),
}


def _fa3(c):
    b, tile, heur, pack, split, prep, comb, sched = _FA3[c]
    split_txt = (f"{b}:hopper/flash_api.cpp:{split}-460 (get_num_splits: varlen total_mblocks = "
                 f"ceil(total_q*h/h_k/kBlockM)*h_k)" if c == "sglang/0.5.21" else
                 f"{b}:hopper/flash_api.cpp:{split} (get_num_splits: varlen upper bound with batch=1)")
    return {
        "<FA3_TILE>": f"{b}:hopper/tile_size.h:{tile} (hdim64/dv512 -> 64x64; hdim192 -> 128x128)",
        "<FA3_SPLIT>": (f"{split_txt} + heuristics.h:{heur} (num_splits_heuristic) + "
                        f"flash_prepare_scheduler.cu:{sched} (dynamic varlen split; b > 992 -> 1)"),
        "<FA3_PACK>": f"{b}:hopper/heuristics.h:{pack} (varlen => PackGQA)",
        "<FA3_COMB>": f"{b}:hopper/flash_api.cpp:{comb} (run_mha_fwd_combine)",
        "<FA3_PREP>": f"{b}:hopper/flash_api.cpp:{prep} (prepare_varlen_num_blocks)",
    }


# FlashMLA pins: vllm@<tag>:cmake/external_projects/flashmla.cmake (0.24/0.25 a6ec2ba, 0.30 0eee43b12f; sources moved)
_FMLA = {
    "a6ec2ba": ("vllm-project/FlashMLA@a6ec2ba:csrc/sm90/decode/dense/config.h:5-9 (BLOCK_M 64, PAGE 64, 576/512); "
                "csrc/api/dense_decode.h:79 (num_sm_parts), :105-123 (sched meta in-call, block 64, overhead 5), "
                ":197-220 (combine)",
                "vllm-project/FlashMLA@a6ec2ba:csrc/extension/sm90/dense_fp8/flash_fwd_mla_kernel.h:707 (traits<576,64,64,8>)"),
    "0eee43b12f": ("vllm-project/FlashMLA@0eee43b12f:csrc/kernels/sm90/decode/dense/config.h:7-11 (BLOCK_M 64, PAGE 64, "
                   "576/512); csrc/api/dense_decode.cpp:79 (num_sm_parts), :110-122 (sched meta in-call, block 64, "
                   "overhead 5), :196-222 (combine)",
                   "vllm-project/FlashMLA@0eee43b12f:csrc/extension/sm90/dense_fp8/flash_fwd_mla_kernel.h:707 "
                   "(traits<576,64,64,8>)"),
}
_VLLM_COL = {"vllm/0.24.0": "ai-dynamo/aiconfigurator@d5bad971c:collector/vllm/collect_mla_module.py",
             "vllm/0.25.0": "ai-dynamo/aisimulate@cbaf51b64f:python/aisimulate/collector/vllm/collect_mla_module.py",
             "vllm/0.30.0": "ai-dynamo/aisimulate@ee219cc60e:python/aisimulate/collector/vllm/collect_mla_module.py"}


def _vllm(c):
    t = "v" + c.split("/")[1]
    v30 = c == "vllm/0.30.0"
    fm = _FMLA["0eee43b12f" if v30 else "a6ec2ba"]
    return {
        "<VLLM_THR>": (f"vllm@{t}:vllm/v1/attention/backends/mla/flashmla.py:{113 if v30 else 121} (reorder threshold 128), "
                       f"flashattn_mla.py:{110 if v30 else 118} (threshold 512), :{'249,353' if v30 else '257,360'} "
                       "(varlen + precomputed scheduler_metadata)"),
        "<VLLM_MOD>": (f"vllm@{t}:vllm/model_executor/layers/mla.py:{'163-255' if v30 else '120-182'} (fused_qkv_a, norms, "
                       f"q_b, rope, mla_attn, o_proj); layers/attention/mla_attention.py:"
                       f"{'1072-1081' if v30 else '789'} (W_UK_T bmm), :{1408 if v30 else 1034} (W_UV bmm), "
                       f":{2856 if v30 else 2044} (k concat); collector {_VLLM_COL[c]}"),
        "<FMLA>": fm[0], "<FMLA_FP8>": fm[1],
    }


# TRT-LLM: rc20 (c25c23f717) rows at v1.3.0rc20 (collector aiconfigurator@dec5f4cd2), rc29 (c76f4a8564) rows at
# v1.3.0rc29 (collector aisimulate@3c6b058f2f, pr/228). mlaKernels.cu was re-read at rc29: for DeepSeek-V3 (rope_append,
# no kv_norm_weight / quant_scale_qkv, dense context => absorption_mode false) the rc29 launches equal rc20's; the new
# code (+1042 lines) is the DeepSeek-V4 fused kv-norm/rope/quant kernels and fused-FP8-Q variants, not reached here.
_TRT = {
    "trtllm/1.3.0rc20": dict(
        tag="TensorRT-LLM@v1.3.0rc20", col="ai-dynamo/aiconfigurator@dec5f4cd2:collector/trtllm/collect_mla.py",
        colm="ai-dynamo/aiconfigurator@dec5f4cd2:collector/trtllm/collect_mla_module.py",
        ctx_rope="969-990 (grid (ceil(max_len/32), B, H+8), 256 threads)", ctx_q8="1062-1076 (non-absorption: 384 "
        "threads, 64 tokens/CTA, grid (ceil(T/64), 1, H))", gen_rope="1084-1115 (grid (ceil(T/32), H+1+8 [+8H fp8]), 256 "
        "threads)", op="common/attentionOp.cpp:1639 (buildDecoderInfo), :1827-1831 (rope context, fp8 quant), :1301-1312 "
        "(FlashMLA)", ctx_col=":484-492", gen_col=":589-627",
        mod=("tensorrt_llm/_torch/modules/attention.py:1701-1765 (kv_a_proj_with_mqa, norms, q_b_proj || latent concat), "
             ":2008-2056 (forward_context_default: kv_b_proj + k_nope copy_), :2509-2690 (absorption generation: bmm_out / "
             "fp8_block_scaling_bmm_out), :1151-1176 (sm90 fp8 bmm = quant_1x128_permute102 + fp8_block_scaling_bmm_out + "
             "copy_)")),
    "trtllm/1.3.0rc29": dict(
        tag="TensorRT-LLM@v1.3.0rc29", col="ai-dynamo/aisimulate@3c6b058f2f:python/aisimulate/collector/trtllm/collect_mla.py",
        colm="ai-dynamo/aisimulate@3c6b058f2f:python/aisimulate/collector/trtllm/collect_mla_module.py",
        ctx_rope="1734-1828 (grid (ceil(max_len/32), B, H+8), 256 threads; fused-FP8-Q variant needs absorption_mode)",
        ctx_q8="1895-1913 (non-absorption: 384 threads, 64 tokens/CTA, grid (ceil(T/64), 1, H))",
        gen_rope="1923-1981 (grid (ceil(T/32), H+1+8 [+8H fp8]); q_rope_applied/quant_scale_qkv unset by the caller)",
        op="common/attentionOp.cpp:1738 (buildDecoderInfo), :1925-1940 (rope context, fp8 quant; absorption_mode = "
           "useSparseMLA() false), :1389-1400 (FlashMLA); thop/dsv3RopeOp.cpp:100-150 (mla_rope_generation)",
        ctx_col=":498-520,:614-622", gen_col=":583-650",
        mod=("tensorrt_llm/_torch/attention/mla.py:929-1010 (forward_impl: kv_a_proj_with_mqa, norms, q_b_proj), "
             ":1112-1181 (forward_context_default: kv_b_proj + k_nope copy_; _use_kvbproj_strided_out is SM100f-only "
             ":1071-1093), :1556-1760 (absorption generation; maybe_execute_in_parallel serial: the collector never "
             "enables multi-stream), :192-205 (sm90 fp8 bmm = fp8_batched_quantize_1x128_permute102 + "
             "fp8_block_scaling_bmm_out + copy_)")),
}


def _trt(c):
    d = _TRT[c]
    k = f"{d['tag']}:cpp/tensorrt_llm/kernels/mlaKernels.cu:"
    return {
        "<TRT_CTX>": f"{d['tag']}:{d['op']}; collector {d['col']}{d['ctx_col']}; fmha_v2 sm90 tile guessed",
        "<TRT_CTX_ROPE>": k + d["ctx_rope"], "<TRT_CTX_Q8>": k + d["ctx_q8"], "<TRT_GEN_ROPE>": k + d["gen_rope"],
        "<TRT_GEN>": f"{d['tag']}; collector {d['col']}{d['gen_col']} (mla_rope_generation + forward)",
        "<TRT_MOD>": f"{d['tag']}:{d['mod']}; collector {d['colm']}",
        "<FA3_TILE>": "fmha_v2 sm90 d192/dv128 tile not traced: FA3 128x128 tile structure as a stand-in (guessed)",
        "<FA3_SPLIT>": "no KV split", "<FA3_PACK>": "", "<FA3_COMB>": "", "<FA3_PREP>": "",
        "<TRT_FMLA>": (f"{d['tag']}:cpp/tensorrt_llm/kernels/flashMLA/flash_fwd_mla_kernel.h:855-873 (grid (m_blocks,h,"
                       "num_sm_parts), traits<576,64,64,8>, combine grid b*h*sq); metadata precomputed in Python"),
    }


_SGL = {
    "sglang/0.5.14": ("sglang@v0.5.14:python/sglang/srt/layers/attention/flashattention_backend.py:1164-1300 (extend "
                      "absorbed) :1520-1580 (decode absorbed: get_key_buffer().to(bf16) :1525, flash_attn_with_kvcache("
                      "q=q_rope, qv=q_nope)); collector ai-dynamo/aiconfigurator@e23be5a79:collector/sglang/collect_mla.py "
                      "(context re-collection ai-dynamo/aisimulate@35b5292364)"),
    "sglang/0.5.21": ("sglang@v0.5.21:python/sglang/srt/layers/attention/flashattention_backend.py:1770-1900 (extend "
                      "absorbed) :2193-2250 (decode absorbed: get_key_buffer().to(bf16) :2195, flash_attn_with_kvcache("
                      "q=q_rope, qv=q_nope)); MLA skips the scheduler_metadata precompute (:393-401 use_mla -> None), so "
                      "prepare_varlen runs in-call; collector ai-dynamo/aisimulate@5c0f54a55b:python/aisimulate/collector/"
                      "sglang/collect_mla.py:278-292"),
}
_SGL_POOL = {
    "sglang/0.5.14": "sglang@v0.5.14:python/sglang/srt/mem_cache/memory_pool.py:2273-2278",
    "sglang/0.5.21": "sglang@v0.5.21:python/sglang/srt/mem_cache/memory_pool.py:4605-4615",
}


def _sgl(c):
    return {"<SGL_FA>": _SGL[c], "<SGL_POOL>": _SGL_POOL[c]}


_RESOLVERS = [(lambda c: c in _FA3, _fa3), (lambda c: c in _VLLM_COL, _vllm), (lambda c: c in _TRT, _trt),
              (lambda c: c in _SGL, _sgl)]


def resolve(out, df):
    """Replace <TOKEN> placeholders in each launch's cite by the text for that row's collection."""
    col = df["collection"].astype(str).to_numpy()[out["row"].to_numpy()]
    cites = out["cite"].to_numpy(object).copy()
    for c in np.unique(col):
        sub = {}
        for ok, fn in _RESOLVERS:
            if ok(c):
                sub.update(fn(c))
        m = col == c
        for i in np.flatnonzero(m):
            t = cites[i]
            if "<" in t:
                for k, v in sub.items():
                    t = t.replace(k, v)
                cites[i] = t
    out["cite"] = cites
    return out


C_FA3_TILE, C_FA3_SPLIT, C_FA3_PACK = "<FA3_TILE>", "<FA3_SPLIT>", "<FA3_PACK>"
C_FA3_COMB, C_FA3_PREP = "<FA3_COMB>", "<FA3_PREP>"
# Round 3: FA3 warpgroup overlap (identical at every vllm-fa / sgl-attn pin read: 803020a, 2c839c3, 506341a,
# sgl-attn f20a523294, bcf72ccc68, 65c54cc5a6, f89bc23066; line numbers at vllm-fa@803020a8fa).
#   NWG = kBlockM/64 consumer warpgroups (mainloop_fwd_sm90_tma_gmma_ws.hpp:92 AtomLayoutQK, :127); with NWG >= 2 each
#   WG's softmax runs while another WG's GEMMs hold the tensor pipe (:367-371 scheduler barrier, :1196-1240 fwd_step)
#   -> ilp = NWG.
#   LargeHeadDimV (d 64 / dv 512, MLA with HasQv; tile 64x64, IntraWGOverlap false, tile_size.h:18-19):
#   AtomLayoutPV = (1, dv/256) (:99-103) -> 2 WGs; WG1 runs mma(): S = Q_rope K^T + Q_nope V^T (the 576-deep QK+QV
#   gemms, :1352-1366), softmax, its dv/2 half of P V (MmaPV_use_RS_WG1, :89, :1381-1387); WG2 runs mma_pv(): only
#   the other dv/2 half (:1452-1530), handed P through smem (write_P_to_smem PEmpty sync / PFull arrive, :1120-1132;
#   flash_fwd_kernel_sm90.h:437-450). Serial path = WG1: (576 + 256)/(576 + 512) of the tensor work + all softmax ->
#   ilp = (576+512)/(576+256); one PEmpty/PFull handoff per KV block (u_chain 1).
C_FA3_ILP = ("vllm-fa@803020a8fa:hopper/mainloop_fwd_sm90_tma_gmma_ws.hpp:89,92-103,127,367-371,1120-1132,1196-1240,"
             "1343-1395,1452-1530; flash_fwd_kernel_sm90.h:437-450 (FA3 consumer-WG overlap; same at all pins)")
ILP_LHDV = (LAT + KVLORA) / (LAT + KVLORA / 2)
C_FA3_PREP_992 = "batch > 992 -> multi-CTA prepare, splits 1 (flash_prepare_scheduler.cu gridDim.x > 1 branch)"
C_FMLA, C_FMLA_FP8, C_TRT_FMLA = "<FMLA>", "<FMLA_FP8>", "<TRT_FMLA>"
C_TRT_CTX, C_TRT_GEN, C_TRT_MOD = "<TRT_CTX>", "<TRT_GEN>", "<TRT_MOD>"
C_SGL_FA, C_VLLM_THR, C_VLLM_MOD = "<SGL_FA>", "<VLLM_THR>", "<VLLM_MOD>"
C_CUBLAS = "lowering/cublas_bf16.md (cuBLAS heuristic closed: tile guessed 64/128x128)"
C_DG = "lowering/deepgemm_fp8_block.md, vllm_fp8_linear.md, sglang_trtllm_fp8.md (1D2D block-fp8, tile guessed)"
C_BMM_V = "collector vllm/collect_mla_bmm.py:85-90,122-131 (torch.bmm bf16)"
C_BMM_S = "<BMM_S>"
_BMM_S = {
    "sglang/0.5.14": ("collector ai-dynamo/aiconfigurator@e23be5a79:collector/sglang/collect_mla_bmm.py:56-79,140-160 "
                      "(per_tensor_quant_mla_fp8 = 2 triton launches, grid (num_seq, num_head), sglang@v0.5.14 "
                      "fp8_kernel.py:1593-1636 + sgl_kernel bmm_fp8 cuBLASLt)"),
    "sglang/0.5.21": ("collector ai-dynamo/aisimulate@5c0f54a55b:python/aisimulate/collector/sglang/collect_mla_bmm.py:"
                      "19-32,83-85 (sgl_kernel has no bmm_fp8 at 0.5.21 -> sglang.srt.layers.quantization.fp8_utils.bmm_fp8); "
                      "quant sglang@v0.5.21:python/sglang/kernels/ops/quantization/fp8_kernel.py:956-1000 (2 triton launches, "
                      "grid (num_seq, num_head)); bmm sglang@v0.5.21:python/sglang/srt/layers/quantization/fp8_utils.py:"
                      "246-273 -> flashinfer@v0.6.18 flashinfer/gemm/gemm_base.py bmm_fp8 (default backend 'cublas': "
                      "cuBLASLt)"),
}
C_BMM_T = "collector trtllm/collect_mla_bmm.py:167-171,223-228,291-296,341-349"
# Wideep provenance (audit 2026-12-18): the 0.5.10 rows were produced by the module collector's wideep mode,
# ai-dynamo/aiconfigurator@35bb11267:collector/sglang/collect_mla_module.py (collect_wideep_attn.py was deleted in
# 57378df40 before those rows existed); the 0.5.6.post2 rows by the d2237d723-era collect_wideep_attn.py (SM90 timing
# identical to ced205af09). Engine cites are per tag.
_WIDE = {
    "sglang/0.5.10": dict(
        ctx="ai-dynamo/aiconfigurator@35bb11267:collector/sglang/collect_mla_module.py:711-830 (prefill: EAGER, cuda "
            "events around one self_attn forward; cached qkv latent, so fused_qkv_a is NOT timed: "
            "sglang@v0.5.10:python/sglang/srt/layers/communicator.py:169-180)",
        gen="ai-dynamo/aiconfigurator@35bb11267:collector/sglang/collect_mla_module.py:892-1050 (decode: "
            "benchmark_with_power, CUDA graph; same cached qkv latent)",
        kv="kv cache bf16: collector :68-73,:513 + DeepSeek-V3 quantization_config without kv_cache_quant_algo "
           "(sglang@v0.5.10:python/sglang/srt/model_executor/model_runner.py:1902-1921); bf16 run logged as "
           "fp8_block/fp8 (collector :310-349, :633-642)",
        bmm="w_kc/w_vc block-dequantised to bf16 at load: sglang@v0.5.10:python/sglang/srt/models/deepseek_common/"
            "deepseek_weight_loader.py:500-517 -> torch.bmm bf16 (forward_mla.py:298, :544-560)",
        mha="sglang@v0.5.10:python/sglang/srt/models/deepseek_common/attention_backend_handler.py:56-95 (fa3/flashinfer, "
            "no prefix -> MHA_ONE_SHOT; _support_mha_one_shot sums seq_lens_cpu in Python: one CPU add per request); "
            "forward_mha.py:99-265 (kernel list), :485-520 (concat_mla_k)"),
    "sglang/0.5.6.post2": dict(
        ctx="ai-dynamo/aiconfigurator@d2237d723:collector/sglang/collect_wideep_attn.py:256-290 (prefill: EAGER, cuda "
            "events around one self_attn forward, 10 iters, first 2 dropped; dummy_qkv_latent_func caches the latent, "
            "sglang@v0.5.6.post2:python/sglang/srt/layers/communicator.py:121-131, so fused_qkv_a is NOT timed)",
        gen="ai-dynamo/aiconfigurator@d2237d723:collector/sglang/collect_wideep_attn.py:432-472 (decode: "
            "benchmark_with_power, CUDA graph; same cached qkv latent)",
        kv="kv cache bf16: ServerArgs 'auto' + quantization_config without kv_cache_quant_algo "
           "(sglang@v0.5.6.post2:python/sglang/srt/model_executor/model_runner.py:1627-1640); the 'fp8' kv label is "
           "hard-coded at collect_wideep_attn.py:338,519",
        bmm="w_kc/w_vc block-dequantised to bf16 at load: sglang@v0.5.6.post2:python/sglang/srt/models/deepseek_v2.py:"
            "3455-3470 -> torch.bmm bf16 (:1958, :2163)",
        mha="sglang@v0.5.6.post2:python/sglang/srt/models/deepseek_v2.py:340-372 (_support_mha_one_shot sums "
            "seq_lens_cpu in Python; fa3/flashinfer -> MHA_ONE_SHOT), :1664-1810 (forward_normal_prepare/core: kernel "
            "list, concat_mla_k)"),
}
_WIDE_FA = {"sglang/0.5.10": "sglang@v0.5.10:python/sglang/srt/layers/attention/flashattention_backend.py (absorbed decode, "
                             "q=q_rope, qv=q_nope)",
            "sglang/0.5.6.post2": "sglang@v0.5.6.post2:python/sglang/srt/layers/attention/flashattention_backend.py "
                                  "(absorbed decode, q=q_rope, qv=q_nope)"}


def _wide(c):
    d = _WIDE[c]
    return {"<WIDE_CTX>": d["ctx"], "<WIDE_GEN>": d["gen"], "<WIDE_KV>": d["kv"], "<WIDE_BMM>": d["bmm"],
            "<WIDE_MHA>": d["mha"], "<SGL_FA>": _WIDE_FA[c]}


C_WIDE_CTX, C_WIDE_GEN, C_WIDE_KV, C_WIDE_BMM, C_WIDE_MHA = ("<WIDE_CTX>", "<WIDE_GEN>", "<WIDE_KV>", "<WIDE_BMM>",
                                                            "<WIDE_MHA>")
_RESOLVERS.append((lambda c: c in _WIDE, _wide))
_RESOLVERS.append((lambda c: c in _BMM_S, lambda c: {"<BMM_S>": _BMM_S[c]}))
# Rows of these tables are scored separately (collector recovered from upstream, legacy collections, no aisim ref).
SEPARATE_SCORING = {("mla", "wideep_context_mla"), ("mla", "wideep_generation_mla")}
C_GLM = "<GLM>"
_GLM = {
    "vllm/0.31.0": ("collector README.glm53flash_attention.md (measured boundary, GPU-busy timing, x semantics; collector "
                    "source_commit b7a0c078bb not public, nearest ai-dynamo/aisimulate@b8d6eacb5 has identical runner "
                    "files); vllm@v0.31.0:vllm/models/glm5next/nvidia/sparse_indexer.py:244-264,327-353 (pool topk = "
                    "topk/kpool, short-seq skip)"),
    "sglang/0.5.20": ("collector README.glm53flash_attention.md (collector source_commit b7a0c078bb not public, nearest "
                      "ai-dynamo/aisimulate@b8d6eacb5); sglang@v0.5.20:python/sglang/srt/layers/attention/dsa/"
                      "dsa_indexer_kpool.py:1455-1470 (logits skipped only in extend when max kv len <= index_topk; "
                      "decode always scores), :613-632 (short-seq full top-k), :634-670 + kpool_fp8_index.py:537-600 "
                      "(group_topk = topk/kpool = 512 -> fused fast_kpool_topk_transform: pool pick and token expansion "
                      "in one kernel)"),
}
_RESOLVERS.append((lambda c: c in _GLM, lambda c: {"<GLM>": _GLM[c]}))


def cdiv(a, b):
    return -(-np.asarray(a, dtype=np.float64) // b)


# ------------------------------------------------------------------ builder
class Acc:
    def __init__(self):
        self.parts = []

    def add(self, rows, **kw):
        rows = np.asarray(rows)
        if rows.size == 0:
            return
        self.parts.append(launch.frame(rows, **kw))

    def out(self):
        return pd.concat(self.parts, ignore_index=True)


def _sel(m, *arrs):
    return [np.asarray(a)[m] if np.ndim(a) else a for a in arrs]


def elementwise(acc, rows, name, n_elems, bytes_rw, cite, graph=1, guessed=0, ops=1.0, sfu=0.0, vec=8, threads=256):
    per = vec * threads
    grid = np.maximum(cdiv(n_elems, per), 1)
    acc.add(rows, name=name, grid=grid, occ=2048 // threads, u_cc=per * ops, u_sfu=per * sfu,
            hbm_bytes=bytes_rw, graph=graph, guessed=guessed, cite=cite)


def rowwise(acc, rows, name, nrows, D, bytes_rw, cite, graph=1, guessed=0, ops_per=4.0):
    thr = np.clip(D, 32, 1024)
    acc.add(rows, name=name, grid=np.maximum(nrows, 1), occ=np.clip(np.floor(2048 / thr), 1, 32),
            u_cc=D * ops_per, u_sfu=1.0, hbm_bytes=bytes_rw, dep=1.0, graph=graph, guessed=guessed, cite=cite)


C_TORCH_DYNCAST = ("pytorch@v2.11.0 (sglang 0.5.14 pin; v2.13.0 for 0.5.21, same path): aten/src/ATen/native/cuda/Copy.cu:203-241 "
                   "(fp8->bf16 has out dtype bf16: not float8_copy_kernel_cuda, falls to gpu_kernel), "
                   "CUDALoops.cuh gpu_kernel_impl (needs_dynamic_casting -> launch_unrolled_kernel, LoadWithCast/StoreWithCast: "
                   "scalar per-element fetch_and_cast, no vector loads), thread_constants.h:18-20 (128 threads), "
                   "elementwise_thread_work_size()=4 (512 elements per CTA)")


# Per-element CUDA-core cost of the fp8 e4m3 -> bf16 dynamic cast, in FP32-op units (FMA = 2; the fp32 pipe is
# 128 lanes/SM/clk = 256 units/clk). Round 3 recount from the code that runs, per element, scalar (vec width 1:
# LoadWithCast/StoreWithCast fetch one element each, pytorch@v2.11.0 aten/src/ATen/native/cuda/MemoryAccess.cuh:
# 126-147; unrolled_elementwise_kernel, 128 threads x elementwise_thread_work_size()=4, CUDALoops.cuh:106,273-287,
# 507-521, chosen for a dynamic cast at :1050-1063):
#   integer pipe (64/SM/clk on cc 9.0 = 4 units each; src-docs/bpg.txt:1833-1870):
#     unroll policy bound check + index (2), element_size * offset IMAD (1), fetch_and_cast runtime switch over
#     the source ScalarType (c10/core/DynamicCast.h:69-80; jump-table compare + branch, ~3, guessed),
#     fp8e4m3fn_to_fp32_value (torch/headeronly/util/Float8_e4m3fn.h:68-140): shl, and, and, renorm sub+max (2),
#     inf_nan add+sar+and (3), zero_mask add+sar (2), result shl/shr/sub/shl/add/lop3/or (7) = 17,
#     cast_and_store switch over the destination ScalarType (DynamicCast.h:92-103, ~3, guessed) -> 26 int ops;
#   conversion/clz unit (16/SM/clk = 16 units each): __clz (Float8_e4m3fn.h:110) + __float2bfloat16
#     (c10/util/BFloat16.h:127-129 on __CUDA_ARCH__ >= 800) -> 2 ops = 32 units, a different pipe from the
#     integer ALU, so the two overlap and the integer pipe binds: 26 x 4 = 104 units per element.
#   issue: ~32 instructions/element incl. LDG/STG/branches at 128 thread-instr/SM/clk = 0.25 clk < 0.41 clk
#     (integer pipe), so issue does not bind.
# Was 4*(16+8) + 16 + 16 = 128 (int ops guessed 8 for switches/index, and the clz/cvt pipe added rather than
# overlapped). u_cc is a pipe-occupancy count, so it is priced correctly only at eps_cc ~ 1 (the clock ratio).
DYNCAST_FP8_OPS = 4.0 * 26


def torch_dyncast(acc, rows, name, n_elems, in_b, out_b, cite=C_TORCH_DYNCAST, graph=1, ops=DYNCAST_FP8_OPS):
    """ATen copy_ with a dtype change that has no nocast specialisation (e.g. fp8 -> bf16): the unrolled
    dynamic-cast kernel, 128 threads x 4 scalar elements, 16 CTAs/SM by threads; issue-bound (scalar loads,
    software fp8 decode), so u_cc carries the per-element instruction cost (DYNCAST_FP8_OPS)."""
    per = 512.0
    acc.add(rows, name=name, grid=np.maximum(cdiv(n_elems, per), 1), occ=16, u_cc=per * ops,
            hbm_bytes=n_elems * (in_b + out_b), graph=graph, guessed=0, cite=cite)


def tiny(acc, rows, name, cite, graph=1, guessed=0, dep=2.0, cc=1e3):
    acc.add(rows, name=name, grid=1, occ=1, u_cc=cc, dep=dep, graph=graph, guessed=guessed, cite=cite)


def gemm(acc, rows, name, M, N, K, kind, graph=1, batch=1.0, guessed=1, cite=None, quant=True):
    """kind: 'bf16' (cuBLAS), 'fp8block' (DeepGEMM-like 1D2D, persistent), 'fp8bmm' (cuBLASLt per-tensor fp8).
    batch: batched GEMM count (absorbed BMMs)."""
    M = np.asarray(M, float) * np.ones(len(rows)); N = np.asarray(N, float) * np.ones(len(rows))
    K = np.asarray(K, float) * np.ones(len(rows)); batch = np.asarray(batch, float) * np.ones(len(rows))
    fp8 = kind != "bf16"
    eb = 1.0 if fp8 else 2.0
    BM = np.where(M <= 64, 64.0, 128.0)
    # Narrow-N choice to fill the SMs (DeepGEMM block_n search / cuBLAS small-M tiles): largest BN in
    # {128,64,32,16} giving >= 0.8*SMs CTAs, else 16.  Guessed (heuristics not reproduced).
    BN = np.full(len(rows), 16.0)
    for bn in (32.0, 64.0, 128.0):
        BN = np.where(cdiv(M, BM) * cdiv(N, bn) * batch >= 0.8 * SMS, bn, BN)
    tiles = cdiv(M, BM) * cdiv(N, BN) * batch
    flops = 2 * BM * BN * K
    hbm = batch * ((M * K + N * K) * eb + M * N * 2)
    l2 = batch * (M * K * eb * cdiv(N, BN) + N * K * eb * cdiv(M, BM) + M * N * 2)
    pers = 1 if kind == "fp8block" else 0
    grid = np.minimum(tiles, SMS) if pers else tiles
    acc.add(rows, name=name, grid=grid, occ=1, persistent=pers, units=tiles,
            u_tc_bf16=0 if fp8 else flops, u_tc_fp8=flops if fp8 else 0,
            u_cc=(2 * BM * BN * K / 128 if kind == "fp8block" else 0.0),
            hbm_bytes=hbm, l2_bytes=l2, graph=graph, guessed=guessed,
            cite=cite or (C_CUBLAS if kind == "bf16" else C_DG))
    if fp8 and quant and kind == "fp8block":
        # per-token-group (1x128) activation quant: read bf16, write fp8 + fp32 scale per 128
        elementwise(acc, rows, name + ".act_quant", batch * M * K, batch * M * K * (2 + 1 + 4 / 128), C_DG,
                    graph=graph, guessed=1, ops=4.0)


C_TRT_Q1X128 = ("Round 3b. TensorRT-LLM@v1.3.0rc20 = rc29 (kernel file unchanged): thop/fp8Quantize.cpp:89-140 "
                "fp8_batched_quantize_1x128_permute102 -> fp8CS1x128Reshape -> cpp/tensorrt_llm/kernels/cutlass_kernels/"
                "fp8_blockscale_gemm/fp8_blockscale_gemm_kernel.cuh:618-627 scale_1x128_reshape_kernel<<<SMs*8, 256>>> "
                "(one launch; the scale slice/view/contiguous is a no-op). Kernel :404-486: one warp per 1x128 group, "
                "grid-stride over all T*H*K/128 groups; per iteration 2 bf16x2 loads per lane (128 B per warp each), "
                "find_max_elem_in_warp = 5 __shfl_down + 1 __shfl broadcast (:165-174), 448/amax, 1 scattered fp32 scale "
                "store (stride padded-T: one 32 B sector per 4 B), 4 fp8 byte stores per lane; no __restrict__ and no "
                "unroll across iterations, so the next loads wait behind this iteration's stores: one unpipelined round "
                "trip + 6 dependent shuffles per iteration (the C_SC1X128 reading of the same file, lower_moe.py). "
                "Registers not in cubin_facts (TRT wheel): 8 CTAs/SM by threads, guessed.")


def trt_quant_1x128_permute102(acc, rows, name, T, H, K, cite, graph=1):
    """scale_1x128_reshape_kernel (C_TRT_Q1X128): units = warps (SMs*8 CTAs x 8 warps), 64 resident per SM."""
    T = np.asarray(T, float); H = np.asarray(H, float); K = np.asarray(K, float) * np.ones(len(rows))
    groups = np.maximum(T * H * cdiv(K, 128), 1.0)
    nw = SMS * 8.0 * 8.0
    it = cdiv(groups, nw)
    n = T * H * K
    hbm = n * 2 + n + groups * 32.0
    acc.add(rows, name=name, grid=np.full(len(rows), SMS * 8.0), occ=64.0, units=np.full(len(rows), nw),
            u_cc=it * 128 * 5.0, u_gdep=it, u_chain=6.0 * it, hbm_bytes=hbm, l2_bytes=hbm, dep=1.0, graph=graph,
            guessed=1, cite=cite + "; " + C_TRT_Q1X128)


C_TRT_DGB = ("Round 3b. TensorRT-LLM@v1.3.0rc20 = rc29 (cpp/include/tensorrt_llm/deep_gemm unchanged): "
             "thop/fp8BlockScalingGemm.cpp:353-435 fp8_block_scaling_bmm_out -> strideBatchGemm (fp8_blockscale_gemm.cu:"
             "197-205, no internal quantize) -> fp8_blockscale_gemm_kernel.cuh:1057-1080 strided_batch_gemm_dispatch: "
             "JIT DeepGEMM GemmType::StridedBatched with deep_gemm/jit_utils.cuh:144-200 get_best_gemm_config: BLOCK_M = "
             "64 if M <= 64 else 128, BLOCK_N in 16..128 step 8 minimising waves of ceil(M/BM)*ceil(N/BN)*batch over the "
             "SMs, then the fullest last wave, then the larger BM / smaller BN; no multicast (num_groups > 1). Kernel "
             "fp8_gemm_impl.cuh:286-311 per persistent tile: B scales __ldg -> st_shared by the math warps, NamedBarrier "
             "(1 unpipelined round trip + 1 step); StridedBatched epilogue :450-460: STSM -> NamedBarrier -> "
             "write_result_to_gmem (:40-72, math warps copy smem -> global with 16 B stores, no TMA store) -> 2 steps. "
             "The tile choice replaces the generic guessed heuristic of gemm().")


def _dg_jit_blocks(M, N, batch):
    """deep_gemm::jit::get_best_gemm_config (C_TRT_DGB) for one shape: (BM, BN)."""
    bm = 64 if M <= 64 else 128
    best = None
    for bn in range(16, 129, 8):
        t = -(-M // bm) * -(-N // bn) * batch
        w = -(-t // SMS); u = t % SMS or SMS
        key = (w, -u, bn)   # fewer waves, fuller last wave, then the smaller BN (BM fixed)
        if best is None or key < best[0]:
            best = (key, bn)
    return bm, best[1]


def trt_fp8_bmm(acc, rows, name, M, N, K, batch, cite, graph=1):
    """TRT-LLM sm90 fp8_block_scaling_bmm_out: JIT DeepGEMM strided-batched 1x128/128x128 block-scaled GEMM."""
    n = len(rows)
    M = np.asarray(M, float) * np.ones(n); N = np.asarray(N, float) * np.ones(n)
    K = np.asarray(K, float) * np.ones(n); batch = np.asarray(batch, float) * np.ones(n)
    BM = np.empty(n); BN = np.empty(n)
    for j in range(n):
        BM[j], BN[j] = _dg_jit_blocks(int(M[j]), int(N[j]), int(batch[j]))
    tiles = cdiv(M, BM) * cdiv(N, BN) * batch
    flops = 2 * BM * BN * K
    hbm = batch * (M * K + N * K + M * N * 2) + batch * cdiv(M, 4) * 4 * cdiv(K, 128) * 4
    l2 = batch * (M * K * cdiv(N, BN) + N * K * cdiv(M, BM) + M * N * 2)
    acc.add(rows, name=name, grid=np.minimum(tiles, SMS), occ=1, persistent=1, units=tiles,
            u_tc_fp8=flops, u_cc=2 * BM * BN * K / 128, u_gdep=1.0, u_chain=3.0,
            hbm_bytes=hbm, l2_bytes=l2, graph=graph, guessed=0, cite=cite + "; " + C_TRT_DGB)


# ------------------------------------------------------------------ attention structures
@functools.lru_cache(maxsize=None)
def _tile_nblocks(Lq, Lk, G, BM, BN, packed, causal):
    """Return (m_tiles per (batch,kv-head [or q-head if not packed]), total n-blocks over those tiles, max n-blocks)."""
    rows = Lq * G if packed else Lq
    mt = int(-(-rows // BM))
    if not causal or Lq == 1:
        nb = int(-(-Lk // BN))
        return mt, mt * nb, nb
    i = np.arange(mt)
    last_row = np.minimum((i + 1) * BM - 1, rows - 1)
    lastq = last_row // G if packed else last_row
    keys = np.minimum(Lk, Lk - Lq + lastq + 1)
    nb = -(-keys // BN)
    return mt, int(nb.sum()), int(nb.max())


def fa_splits_static(total_mblocks, n_blocks, max_splits=128):
    """FA3 num_splits_heuristic (heuristics.h:24-58), size_one_kv_head <= L2 assumed for MLA latent sizes."""
    if total_mblocks >= 0.8 * SMS:
        return 1
    if n_blocks <= 4:
        return 1
    ms = int(min(max_splits, SMS, n_blocks))
    s = np.arange(1, ms + 1)
    waves = total_mblocks * s / SMS
    eff = waves / np.ceil(waves)
    return int(s[np.argmax(eff >= 0.85 * eff.max())])


def fa_splits_dynamic(B, Hk, mt, nb, max_splits=128, total_q_mblocks=None):
    """Varlen split: static upper bound from get_num_splits, then flash_prepare_scheduler.cu:146-158.
    total_q_mblocks=None: the static bound pretends batch=1 (total_mblocks = h_k * num_m_blocks), the rule in
    every FA3 build before sgl-attn@f89bc23066 (C_FA3_SPLIT). Otherwise it is the varlen count of real
    total_q tiles, ceil(total_q * h/h_k / kBlockM) * h_k (C_FA3_SPLIT_F89, SGLang 0.5.21's build).
    Batches over 992 take the multi-CTA prepare path, which sets every split to 1 (C_FA3_PREP_992)."""
    st = fa_splits_static(Hk * mt if total_q_mblocks is None else total_q_mblocks, nb, max_splits)
    if st <= 1 or B > 992:
        return 1
    total_blocks = B * mt * nb
    bps = int(np.ceil(total_blocks * 1.1 * Hk / SMS))
    return int(max(min(-(-nb // max(bps, 1)), st), 1))


def attn_tiles(acc, rows, name, *, B, Hk, G, Lq, Lk, dqk, dv, BM, BN, packed, causal, kv_row_bytes, q_bytes,
               tc, splits, cite, graph=1, guessed=0, persistent=0, combine=True, combine_cite=C_FA3_COMB,
               lat_tiles=False, occ=1, ilp=1.0, chain_per_block=0.0, dynamic=0):
    """Generic tiled flash-attention launch (+ split-KV combine). Arrays per row.
    Round 3: ilp = independent MMA issue streams per CTA (C_FA3_ILP: FA3 consumer warpgroups), chain_per_block =
    cross-warpgroup barrier handoffs on the critical path per KV block (u_chain)."""
    n = len(rows)
    mt = np.empty(n); nbt = np.empty(n); nbm = np.empty(n)
    for j in range(n):
        mt[j], nbt[j], nbm[j] = _tile_nblocks(int(Lq[j]), int(Lk[j]), int(G[j]), int(BM), int(BN), bool(packed), bool(causal))
    heads_mult = Hk if packed else Hk * G
    tiles = B * heads_mult * mt
    s = np.asarray(splits, float)
    units = tiles * s
    nb_mean = (B * heads_mult * nbt) / units
    nb_max = np.ceil(nbm / s)
    skew = np.maximum(nb_max / np.maximum(nb_mean, 1e-9), 1.0)
    # Round 3b: FA3's persistent schedulers hand tiles out from an atomic counter (vllm-fa@803020a8fa
    # hopper/tile_scheduler.hpp:340,661 atomicAdd(tile_count_semaphore)), longest-first for causal (LPT = Is_causal ||
    # Is_local, flash_fwd_launch_template.h:62-66; tile_scheduler.hpp:561-590). Greedy list scheduling bounds the
    # busiest SM at max(longest tile, total/SMs) in blocks, so the busiest-unit skew applies once, not on every wave:
    # skew = max(nb_max, units * nb_mean / (SMs * occ)) / (waves * nb_mean), floored at 1 (SCHEMA skew >= 1).
    dyn = np.broadcast_to(np.asarray(dynamic, float), skew.shape) > 0
    wv = np.ceil(units / (SMS * occ))
    sk_dyn = np.maximum(np.maximum(nb_max, units * nb_mean / (SMS * occ)) / np.maximum(wv * nb_mean, 1e-9), 1.0)
    skew = np.where(dyn, sk_dyn, skew)
    flops = 2.0 * BM * BN * (dqk + dv) * nb_mean
    Hq = Hk * G
    q_b = B * Hq * Lq * dqk * q_bytes
    kv_b = B * Hk * Lk * kv_row_bytes
    o_b = B * Hq * Lq * dv * 2
    part = np.where(s > 1, B * Hq * Lq * (dv + 1) * 4 * s, 0.0)
    l2 = q_b + B * heads_mult * nbt * BN * kv_row_bytes * (1 if packed else 1) + o_b + part
    grid = np.minimum(units, SMS * occ) if persistent else units
    acc.add(rows, name=name, grid=grid, occ=occ, persistent=persistent, units=units,
            u_tc_bf16=flops if tc == "bf16" else 0.0, u_tc_fp8=flops if tc == "fp8" else 0.0,
            u_cc=4.0 * BM * BN * nb_mean, u_sfu=1.0 * BM * BN * nb_mean, skew=skew,
            hbm_bytes=q_b + np.minimum(kv_b, l2) + o_b + part, l2_bytes=np.maximum(l2, q_b + kv_b + o_b + part),
            graph=graph, guessed=guessed, cite=cite, ilp=ilp, u_chain=chain_per_block * nb_mean)
    if combine:
        m = s > 1
        if m.any():
            r, B_, Hq_, Lq_, s_ = _sel(m, rows, B, Hq, Lq, s)
            ntok = B_ * Hq_ * Lq_
            acc.add(r, name=name + ".combine", grid=np.maximum(cdiv(ntok, 32), 1), occ=8,
                    u_cc=32 * dv * s_ * 3.0, u_sfu=32 * s_, dep=1.0,
                    hbm_bytes=ntok * (dv + 1) * 4 * s_ + ntok * dv * 2, graph=graph, guessed=1, cite=combine_cite)


def fa3_mla_absorbed(acc, rows, *, B, H, Lq, Lk, causal, splits_cap=128, prepare=True, graph=1, kv_bytes=2,
                     name="fa3_mla", guessed=0, cite=C_SGL_FA, total_q_split=None, split_cite=None, fa3=True):
    """FA3 with q=q_rope(64), qv=q_nope(512), shared latent KV: d=64, dv=512 -> tile 64x64, PackGQA (Hk=1)."""
    n = len(rows)
    BM, BN = 64, 64
    sp = np.empty(n)
    for j in range(n):
        mt, _, _ = _tile_nblocks(int(Lq[j]), int(Lk[j]), int(H[j]), BM, BN, True, causal)
        tq = None
        if total_q_split is not None and total_q_split[j]:
            # varlen: total_q = B*Lq rows (uniform requests), PackGQA factor h/h_k = H, h_k = 1
            tq = int(-(-(int(B[j]) * int(Lq[j]) * int(H[j])) // BM))
        sp[j] = fa_splits_dynamic(int(B[j]), 1, mt, int(-(-int(Lk[j]) // BN)), splits_cap, total_q_mblocks=tq)
    if prepare:
        tiny(acc, rows, name + ".prepare_varlen", C_FA3_PREP, graph=graph, dep=2.0)
    attn_tiles(acc, rows, name, B=B, Hk=np.ones(n), G=H, Lq=Lq, Lk=Lk, dqk=LAT, dv=KVLORA, BM=BM, BN=BN,
               packed=True, causal=causal, kv_row_bytes=LAT * kv_bytes, q_bytes=2, tc="bf16", splits=sp,
               cite=f"{cite}; {C_FA3_TILE}; {split_cite or C_FA3_SPLIT}; {C_FA3_PACK}; {C_FA3_PREP_992}; {C_FA3_ILP}",
               graph=graph, guessed=guessed, persistent=1, ilp=np.where(fa3, ILP_LHDV, 1.0), dynamic=fa3,
               chain_per_block=np.where(fa3, 1.0, 0.0))   # fa3=False: FlashInfer decode priced as stand-in


def fa3_mha_prefill(acc, rows, *, B, H, L, graph=1, name="fa3_prefill_192_128", guessed=0, cite="", tc="bf16",
                    BM=128, BN=128, q_bytes=2, kv_bytes=2, prepare=True, split=True, ilp=None, dynamic=1):
    """FA3 varlen causal prefill, d=192 dv=128, MHA (Hk = H)."""
    n = len(rows)
    sp = np.ones(n)
    if split:
        for j in range(n):
            mt, _, _ = _tile_nblocks(int(L[j]), int(L[j]), 1, BM, BN, False, True)
            sp[j] = fa_splits_dynamic(int(B[j]), int(H[j]), mt, int(-(-int(L[j]) // BN)))
    if prepare:
        tiny(acc, rows, name + ".prepare_varlen", C_FA3_PREP, graph=graph, dep=2.0)
    attn_tiles(acc, rows, name, B=B, Hk=H, G=np.ones(n), Lq=L, Lk=L, dqk=NOPE + ROPE, dv=VHD, BM=BM, BN=BN,
               packed=False, causal=True, kv_row_bytes=(NOPE + ROPE + VHD) * kv_bytes, q_bytes=q_bytes, tc=tc,
               splits=sp, cite=f"{cite}; {C_FA3_TILE}; {C_FA3_SPLIT}; {C_FA3_ILP}", graph=graph, guessed=guessed,
               persistent=1, ilp=BM / 64 if ilp is None else ilp, dynamic=dynamic)
    # Round 3: FA3 NWG = kBlockM/64 consumer WGs (d192: IntraWGOverlap, no scheduler barrier) -> ilp 2; callers whose
    # kernel is only priced with the FA3 tile as a stand-in (TRT fmha_v2, FlashInfer) pass ilp=1 (structure not read)


# Round 3: FlashMLA dense decode per-score CUDA-core work and serial handoffs, read at vllm-project/FlashMLA@a6ec2ba7.
#   bf16 (csrc/sm90/decode/dense/splitkv_mla.cuh:331-560,742-944): WG0 and WG1 each take one 64-token block of a pair,
#   S = Q K^T over 576 (no duplication), exchange row maxima (sScale0Ready / sScale1Ready), WG0 rescales its P
#   (wg0_scale_rP0) and its O half (wg0_rescale_rO0), each WG accumulates its dv/2 half of O from both blocks (local P
#   from registers, remote P via smem: sP0Ready, rO1sP0sV0RIssued). Every gemm is waited (warpgroup_wait<0>) before
#   the softmax that needs it, so softmax and MMAs do not overlap (ilp 1). CUDA-core ops per score: online softmax ~6
#   (max, fma scale, cvt, sum, mask), P rescale 1 (half the blocks x 2), O rescale 6 (each WG's 64x256 half per own
#   block + WG0's extra rescale per pair) = 13; 4 named-barrier handoffs per block pair (u_chain 2 per block).
#   fp8 (csrc/extension/sm90/dense_fp8/flash_fwd_mla_kernel.h:320-520): __syncthreads per block, QK^T wgmma waited
#   (wg_wait 0), softmax, SReady, PV waited; WG1 does the cp.async K load (one block ahead, cp_async_wait<0>) and the
#   fp8 V transpose in smem (fp8_transpose_v.h, TransVReady + a second __syncthreads). Ops per score: softmax 6,
#   permute_Cregs_fp8 + cvt 2, O rescale 64x512 / 64x64 = 8 -> 16 (the V transpose, ~4/score, runs on WG1 while WG0's
#   QK^T holds the tensor pipe, so it is left off the serial path); 2 CTA barriers per block.
FMLA_CC_BF16, FMLA_CC_FP8, FMLA_CHAIN = 13.0, 16.0, 2.0
C_FMLA_R3 = ("vllm-project/FlashMLA@a6ec2ba7:csrc/sm90/decode/dense/splitkv_mla.cuh:331-560,742-944 (bf16), "
             "csrc/extension/sm90/dense_fp8/flash_fwd_mla_kernel.h:320-520 (fp8): serial WG handoffs, per-score ops")


def flashmla(acc, rows, *, B, H, sq, Lk, fp8, sched_in_call, graph=1, name="flashmla", cite=C_FMLA, guessed=0,
             kv_row_bytes=None):
    """FlashMLA sm90 dense decode: tile 64 (s_q*h_q) x 64 tokens, grid (m_blocks, h_k=1, num_sm_parts),
    num_sm_parts = max(SMs / m_blocks, 1); work split by sched meta (block 64, fixed overhead 5); combine."""
    B = np.asarray(B, float); H = np.asarray(H, float); sq = np.asarray(sq, float); Lk = np.asarray(Lk, float)
    if sched_in_call:
        tiny(acc, rows, name + ".get_decoding_sched_meta", cite, graph=graph, dep=2.0 + cdiv(B, 32), cc=32 * B)
    mb = cdiv(sq * H, 64)
    parts = np.maximum(np.floor(SMS / mb), 1)
    nb = cdiv(Lk, 64)
    total = B * (nb + 5)
    payload = cdiv(total, parts) + 5
    real_mean = B * nb / parts
    # busiest part: payload block-equivalents (incl. 5-block per-request overhead) vs the mean share
    skew = np.maximum(np.minimum(payload, total) / np.maximum(total / parts, 1e-9), 1.0)
    # per-request segment prologue/epilogue (Q load, O/partial store) is serial on a part: FlashMLA's own
    # cost model prices it as 5 blocks; here as dependent round trips, one per request segment on the part
    dep_req = cdiv(B, parts) + 1
    units = mb * parts
    flops = 2.0 * 64 * 64 * (LAT + KVLORA) * real_mean
    kvb = kv_row_bytes if kv_row_bytes is not None else (LAT * (1 if fp8 else 2))
    q_b = B * sq * H * LAT * (1 if fp8 else 2)
    kv_b = B * Lk * kvb
    seg = np.clip(np.minimum(B + parts - 1, B * nb), B, None)      # (part, request) segments written
    nsplit = seg
    part = np.where(seg > B, seg * H * sq * (KVLORA + 1) * 4 * 2, 0.0)
    o_b = B * sq * H * KVLORA * 2
    acc.add(rows, name=name, grid=units, occ=1, units=units,
            u_tc_bf16=0.0 if fp8 else flops, u_tc_fp8=flops if fp8 else 0.0,
            u_cc=(FMLA_CC_FP8 if fp8 else FMLA_CC_BF16) * 64 * 64 * real_mean,
            u_sfu=64.0 * 64 * real_mean, skew=skew, u_chain=FMLA_CHAIN * real_mean,
            hbm_bytes=q_b + kv_b + part + o_b, l2_bytes=q_b + kv_b * mb + part + o_b, dep=dep_req,
            graph=graph, guessed=guessed, cite=cite + "; " + C_FMLA_R3)
    # Round 3: combine = grid (b, s_q, ceil(h_q/8)) x 256 threads, one warp per head row; the split loop loads the next
    # split's O partial in the iteration that consumes the current one, so each split is one dependent global round
    # trip after the LSE gather; a row with one split returns at once (:38-40) (vllm-project/FlashMLA@a6ec2ba7:csrc/smxx/decode/combine/combine.cu:55-135,192-203)
    spr = np.maximum(nsplit / B, 1)
    # occupancy from the cubin (lowering/cubin_facts.yaml, vllm-0.30.0 _flashmla_C.abi3.so: flash_fwd_mla_combine_kernel
    # <bf16, 512, 8, MaxSplits, 256> 46-48 registers x 256 threads -> floor(65536 / (48 * 256)) = 5 CTAs/SM; was 8 by
    # threads). The dense split-kv kernel itself is 245 registers x 256 threads -> 1 CTA/SM (occ=1 above, confirmed).
    acc.add(rows, name=name + ".combine", grid=np.maximum(B * sq * cdiv(H, 8), 1), occ=5,
            u_cc=8 * KVLORA * 2.0 * spr, u_sfu=8 * spr, u_gdep=np.where(spr > 1, spr + 1, 0.0), dep=1.0, hbm_bytes=part + o_b, graph=graph,
            guessed=0, cite=cite + "; vllm-project/FlashMLA@a6ec2ba7:csrc/smxx/decode/combine/combine.cu:55-135,192-203")


def trt_fmha_ctx(acc, rows, *, B, H, L, fp8, graph=1, cite=C_TRT_CTX):
    """TRT-LLM context (dense, non-absorption): invokeMLARopeContext (rope on q_pe/k_pe + latent-cache write) [+
    invokeMLAContextFp8Quantize of Q/K/V], then fmha_v2 sm90 d192/dv128. Grids from mlaKernels.cu (<TRT_CTX_ROPE>,
    <TRT_CTX_Q8>), identical at rc20 and rc29 for this path."""
    T = B * L
    kvb = 1 if fp8 else 2
    g = cdiv(L, 32) * B * (H + 8)                       # 256 threads -> 8 CTAs/SM by threads
    work = T * (H * ROPE + LAT)
    acc.add(rows, name="trt_mla_ctx_rope_cache", grid=np.maximum(g, 1), occ=8, u_cc=work * 6.0 / np.maximum(g, 1),
            hbm_bytes=T * (H * ROPE * 2 * 2 + LAT * 2 + LAT * kvb), graph=graph, guessed=0,
            cite=cite + "; <TRT_CTX_ROPE>")
    if fp8:
        g = cdiv(T, 64) * H                              # 384 threads -> 5 CTAs/SM by threads
        n = T * H * (192 + 192 + 128)
        acc.add(rows, name="trt_qkv_fp8_quant", grid=np.maximum(g, 1), occ=5, u_cc=n * 3.0 / np.maximum(g, 1),
                hbm_bytes=n * 3, graph=graph, guessed=0, cite=cite + "; <TRT_CTX_Q8>")
    fa3_mha_prefill(acc, rows, B=B, H=H, L=L, graph=graph, name="trt_fmha_v2_ctx", guessed=1, cite=cite,
                    tc="fp8" if fp8 else "bf16", q_bytes=kvb, kv_bytes=kvb, prepare=False, split=False, ilp=1.0,
                    dynamic=0)   # fmha_v2 scheduler not read: keep the per-wave skew


def trt_rope_gen(acc, rows, T, H, f8, cite):
    """invokeMLARopeGeneration: grid (ceil(T/32), H+1+8 [+8H with fp8 KV: q_nope quantize-copy rows]), 256 threads
    (<TRT_GEN_ROPE>); same launch at rc20 and rc29 for the DeepSeek-V3 call (no quant_scale_qkv, no kv_norm_weight)."""
    T = np.asarray(T, float); H = np.asarray(H, float); f8 = np.asarray(f8, bool)
    g = cdiv(T, 32) * (H + 9 + 8 * H * f8)
    acc.add(rows, name="trt_mla_rope_generation", grid=np.maximum(g, 1), occ=8,
            u_cc=T * H * LAT * 6.0 / np.maximum(g, 1),
            hbm_bytes=T * (H * LAT * 2 + H * LAT * np.where(f8, 1, 2) * f8 + LAT * 2 + LAT * np.where(f8, 1, 2)),
            guessed=0, cite=cite + "; <TRT_GEN_ROPE>")


def _arr(df, c):
    return df[c].to_numpy(float)


# ------------------------------------------------------------------ mla/context_mla, mla/generation_mla
def _bare(df, phase):
    acc = Acc()
    idx = np.arange(len(df))
    H = _arr(df, "num_heads"); B = _arr(df, "batch_size")
    fp8 = (df["kv_cache_dtype"] == "fp8").to_numpy()
    if phase == "ctx":
        Lq = _arr(df, "isl"); Lk = Lq.copy(); T = B * Lq
    else:
        Lq = np.ones(len(df)); Lk = _arr(df, "step") + 1; T = B
    sg = (df["fw"] == "sglang").to_numpy()
    # SGLang fa3 absorbed path (both phases): KV write, [fp8 pool cast], FA3 qv kernel
    if sg.any():
        r = idx[sg]
        T_, B_, H_, Lq_, Lk_, f8 = _sel(sg, T, B, H, Lq, Lk, fp8)
        kvb = np.where(f8, 1, 2)
        v21 = (df["collection"] == "sglang/0.5.21").to_numpy()[sg]
        m = f8
        if m.any():
            # fp8 pool: cache_k_nope.to(fp8), cache_k_rope.to(fp8) before the store (<SGL_POOL>); vectorised
            # nocast copies (pytorch Copy.cu float8_copy_kernel_cuda -> gpu_kernel_nocast)
            for nm, d in (("k_nope_to_fp8", KVLORA), ("k_rope_to_fp8", ROPE)):
                elementwise(acc, r[m], nm, T_[m] * d, T_[m] * d * 3, "<SGL_POOL>")
        if (~v21).any():
            # 0.5.14: legacy set_mla_kv_buffer_triton (grid shape not re-read here: guessed elementwise)
            q = ~v21
            elementwise(acc, r[q], "set_mla_kv_buffer", T_[q] * LAT, T_[q] * LAT * (2 + kvb[q]), C_SGL_FA, guessed=1)
        if v21.any():
            # 0.5.21: _scatter_mla_rows -> set_mla_kv_buffer_dcp_sharded_triton (dcp size 1, collector
            # 5c0f54a55b collect_mla.py:240) -> SM90 JIT TMA store, one warp per token row
            # (sglang@v0.5.21:python/sglang/kernels/ops/kvcache/mla_buffer.py:120-200; set_mla_kv_buffer.py:58-109;
            # kernels/jit/csrc/elementwise/set_mla_kv_buffer.cuh:32-52 (kernel), :129-138 (warps per CTA 1/2/4/8 at
            # n <= SMs, 2*SMs, 4*SMs, else; grid = ceil(n / warps)); kernels/jit/utils/arch.py:178-181 (PDL on SM90))
            q = v21
            n = T_[q]
            nw = np.where(n <= SMS, 1.0, np.where(n <= 2 * SMS, 2.0, np.where(n <= 4 * SMS, 4.0, 8.0)))
            acc.add(r[q], name="set_mla_kv_buffer_jit_tma", grid=np.maximum(cdiv(n, nw), 1),
                    occ=np.minimum(32.0, 64.0 / nw), u_cc=nw * 32 * 4.0,
                    hbm_bytes=n * LAT * (2 + kvb[q]) + n * 8, guessed=0,
                    cite="sglang@v0.5.21:python/sglang/srt/mem_cache/memory_pool.py:4520-4532,4614 (_scatter_mla_rows); "
                         "sglang@v0.5.21:python/sglang/kernels/ops/kvcache/mla_buffer.py:120-200, "
                         "set_mla_kv_buffer.py:58-109, kernels/jit/csrc/elementwise/set_mla_kv_buffer.cuh:32-52,129-138")
        if m.any():
            pool = (B_ * Lk_ + 1)[m]   # kv_cache_size + page_size tokens (collector pool sizing)
            torch_dyncast(acc, r[m], "kv_pool_cast_fp8_bf16", pool * LAT, 1, 2, cite=C_SGL_FA + "; " + C_TORCH_DYNCAST)
        fa3_mla_absorbed(acc, r, B=B_, H=H_, Lq=Lq_, Lk=Lk_, causal=(phase == "ctx"), prepare=True,
                         total_q_split=v21)
    tr = ~sg
    if tr.any():
        r = idx[tr]
        T_, B_, H_, Lq_, Lk_, f8 = _sel(tr, T, B, H, Lq, Lk, fp8)
        if phase == "ctx":
            tiny(acc, r, "trt_build_decoder_info", C_TRT_CTX, guessed=1)
            for flag in (True, False):
                m = f8 == flag
                if m.any():
                    trt_fmha_ctx(acc, r[m], B=B_[m], H=H_[m], L=Lq_[m], fp8=flag)
        else:
            trt_rope_gen(acc, r, T_, H_, f8, C_TRT_GEN)
            for flag in (True, False):
                m = f8 == flag
                if m.any():
                    flashmla(acc, r[m], B=B_[m], H=H_[m], sq=np.ones(m.sum()), Lk=Lk_[m], fp8=flag,
                             sched_in_call=False, name="trt_flashmla", cite=C_TRT_FMLA)
    return resolve(acc.out(), df)


def context_mla(df):
    return _bare(df, "ctx")


def generation_mla(df):
    return _bare(df, "gen")


# ------------------------------------------------------------------ module pieces
def _lin(acc, rows, name, M, N, K, gk, cite, graph=1):
    gemm(acc, rows, name, M, N, K, "fp8block" if gk == "fp8_block" else "bf16", graph=graph, cite=cite)


C_VLLM_NATIVE_RMS = ("vllm 0.24.0 legacy collection = ai-dynamo/aiconfigurator@d5bad971c9:collector/vllm/collect_mla_module.py "
                     "(graph timing, :974-983), before c56db49fe2 added enable_engine_fused_ops (collector vllm/utils.py:516-531: "
                     "without it rms_norm dispatches to its native IR impl); native impl vllm@v0.24.0:vllm/ir/ops/layernorm.py:9-21 "
                     "(to f32, pow, mean, +eps, rsqrt, mul, to bf16, *weight: 8 launches)")


def rms_norm_native(acc, rows, name, T, D, graph=1):
    """vLLM IR rms_norm native implementation: an 8-launch ATen chain (C_VLLM_NATIVE_RMS)."""
    n = T * D
    for nm, rb, wb in (("to_f32", 2, 4), ("pow", 4, 4), ("mul_rsqrt", 4, 4), ("to_bf16", 4, 2), ("mul_weight", 2, 2)):
        elementwise(acc, rows, f"{name}.{nm}", n, n * (rb + wb), C_VLLM_NATIVE_RMS, graph=graph)
    rowwise(acc, rows, f"{name}.mean", T, D, n * 4 + T * 4, C_VLLM_NATIVE_RMS, graph=graph, ops_per=1.0)
    for nm in ("add_eps", "rsqrt"):
        elementwise(acc, rows, f"{name}.{nm}", T, T * 8, C_VLLM_NATIVE_RMS, graph=graph)


def _vllm_norm(acc, rows, name, T, D, native):
    """vllm_c fused rms_norm (one rowwise kernel) or, for the legacy 0.24.0 collection, the native chain."""
    if native.any():
        rms_norm_native(acc, rows[native], name, T[native], D)
    if (~native).any():
        rowwise(acc, rows[~native], name, T[~native], D, T[~native] * D * 4, C_VLLM_MOD)


def _vllm_module(df, phase):
    acc = Acc()
    idx = np.arange(len(df))
    ks = df["kernel_source"].to_numpy()
    H = _arr(df, "num_heads"); B = _arr(df, "batch_size")
    if phase == "ctx":
        Lq = _arr(df, "isl"); Lk = Lq + _arr(df, "step")
    else:
        Lq = np.ones(len(df)); Lk = _arr(df, "step")
    T = B * Lq
    fp8kv = (df["kv_cache_dtype"] == "fp8").to_numpy()
    native = (df["collection"] == "vllm/0.24.0").to_numpy()     # C_VLLM_NATIVE_RMS
    for gk in ("bfloat16", "fp8_block"):
        g = (df["gemm_type"] == gk).to_numpy()
        if not g.any():
            continue
        r = idx[g]
        T_, B_, H_, Lq_, Lk_, f8, k_, nat = _sel(g, T, B, H, Lq, Lk, fp8kv, ks, native)
        _lin(acc, r, "fused_qkv_a_proj", T_, QLORA + LAT, HID, gk, C_VLLM_MOD)
        _vllm_norm(acc, r, "q_a_layernorm", T_, QLORA, nat)
        _lin(acc, r, "q_b_proj", T_, H_ * (NOPE + ROPE), QLORA, gk, C_VLLM_MOD)
        _vllm_norm(acc, r, "kv_a_layernorm", T_, KVLORA, nat)
        elementwise(acc, r, "rotary_embedding", T_ * (H_ + 1) * ROPE, T_ * (H_ + 1) * ROPE * 4, C_VLLM_MOD, ops=6.0)
        elementwise(acc, r, "q_pe_setitem_copy", T_ * H_ * ROPE, T_ * H_ * ROPE * 4, C_VLLM_MOD, guessed=1)
        elementwise(acc, r, "concat_and_cache_mla", T_ * LAT, T_ * LAT * (2 + np.where(f8, 1, 2)), C_VLLM_MOD)
        pre = k_ == "FLASH_ATTN"
        if pre.any():
            rp = r[pre]
            Tp, Bp, Hp, Lp = _sel(pre, T_, B_, H_, Lq_)
            _lin(acc, rp, "kv_b_proj", Tp, Hp * (NOPE + VHD), KVLORA, gk, C_VLLM_MOD)
            elementwise(acc, rp, "concat_k_nope_k_pe", Tp * Hp * (NOPE + ROPE), Tp * Hp * ((NOPE + ROPE) * 2 + NOPE * 2),
                        C_VLLM_MOD)
            fa3_mha_prefill(acc, rp, B=Bp, H=Hp, L=Lp, cite="FA3 varlen prefill: <VLLM_MOD>")
            _lin(acc, rp, "o_proj", Tp, HID, Hp * VHD, gk, C_VLLM_MOD)
        dec = ~pre
        if dec.any():
            rd = r[dec]
            Td, Bd, Hd, Lqd, Lkd, kd = _sel(dec, T_, B_, H_, Lq_, Lk_, k_)
            gemm(acc, rd, "bmm_W_UK_T", Td, KVLORA, NOPE, "bf16", batch=Hd, cite=C_VLLM_MOD)
            fm = kd == "FLASHMLA"
            if fm.any():
                rf = rd[fm]
                Tf, Bf, Hf, Lqf, Lkf = _sel(fm, Td, Bd, Hd, Lqd, Lkd)
                elementwise(acc, rf, "q_concat_fp8_quant", Tf * Hf * LAT, Tf * Hf * LAT * 3 + Tf * Hf * KVLORA * 2,
                            C_VLLM_MOD + "; fp8 q quant guessed", guessed=1)
                flashmla(acc, rf, B=Bf, H=Hf, sq=Lqf, Lk=Lkf, fp8=True, sched_in_call=False,
                         name="flashmla_fp8", cite=C_FMLA_FP8 + "; " + C_FMLA + "; " + C_VLLM_THR, kv_row_bytes=656,
                         guessed=1)
            fa = ~fm
            if fa.any():
                ra = rd[fa]
                Ta, Ba, Ha, Lqa, Lka = _sel(fa, Td, Bd, Hd, Lqd, Lkd)
                fa3_mla_absorbed(acc, ra, B=Ba, H=Ha, Lq=Lqa, Lk=Lka, causal=True, splits_cap=32, prepare=False,
                                 name="fa3_mla_vllm", cite=C_VLLM_THR)
            gemm(acc, rd, "bmm_W_UV", Td, VHD, KVLORA, "bf16", batch=Hd, cite=C_VLLM_MOD)
            _lin(acc, rd, "o_proj", Td, HID, Hd * VHD, gk, C_VLLM_MOD)
    return resolve(acc.out(), df)


def _trt_module(df, phase):
    acc = Acc()
    idx = np.arange(len(df))
    H = _arr(df, "num_heads"); B = _arr(df, "batch_size")
    if phase == "ctx":
        Lq = _arr(df, "isl"); Lk = Lq + _arr(df, "step")
    else:
        Lq = np.ones(len(df)); Lk = _arr(df, "step") + 1
    T = B * Lq
    fp8kv = (df["kv_cache_dtype"] == "fp8").to_numpy()
    for gk in ("bfloat16", "fp8_block"):
        for flag in (True, False):
            g = ((df["gemm_type"] == gk).to_numpy()) & (fp8kv == flag)
            if not g.any():
                continue
            r = idx[g]
            T_, B_, H_, Lq_, Lk_ = _sel(g, T, B, H, Lq, Lk)
            _lin(acc, r, "kv_a_proj_with_mqa", T_, QLORA + LAT, HID, gk, C_TRT_MOD)
            rowwise(acc, r, "q_a_layernorm", T_, QLORA, T_ * QLORA * 4, C_TRT_MOD)
            rowwise(acc, r, "kv_a_layernorm", T_, KVLORA, T_ * KVLORA * 4, C_TRT_MOD)
            _lin(acc, r, "q_b_proj", T_, H_ * (NOPE + ROPE), QLORA, gk, C_TRT_MOD)
            elementwise(acc, r, "latent_cache_concat", T_ * LAT, T_ * LAT * 4, C_TRT_MOD)
            if phase == "ctx":
                _lin(acc, r, "kv_b_proj", T_, H_ * (NOPE + VHD), KVLORA, gk, C_TRT_MOD)
                elementwise(acc, r, "k_nope_copy", T_ * H_ * NOPE, T_ * H_ * NOPE * 4, C_TRT_MOD)
                tiny(acc, r, "trt_build_decoder_info", C_TRT_CTX, guessed=1)
                trt_fmha_ctx(acc, r, B=B_, H=H_, L=Lq_, fp8=flag)
            else:
                if gk == "fp8_block":
                    trt_quant_1x128_permute102(acc, r, "fp8_quant_1x128_permute102", T_, H_, NOPE, C_TRT_MOD)
                    trt_fp8_bmm(acc, r, "fp8_block_scaling_bmm_k", T_, KVLORA, NOPE, H_, C_TRT_MOD)
                    elementwise(acc, r, "bmm_out_copy", T_ * H_ * KVLORA, T_ * H_ * KVLORA * 4, C_TRT_MOD)
                else:
                    gemm(acc, r, "bmm_out_k", T_, KVLORA, NOPE, "bf16", batch=H_, cite=C_TRT_MOD)
                trt_rope_gen(acc, r, T_, H_, np.full(len(r), flag), C_TRT_MOD)
                flashmla(acc, r, B=B_, H=H_, sq=np.ones(len(r)), Lk=Lk_, fp8=flag, sched_in_call=False,
                         name="trt_flashmla", cite=C_TRT_FMLA)
                if gk == "fp8_block":
                    trt_quant_1x128_permute102(acc, r, "fp8_quant_1x128_permute102_v", T_, H_, KVLORA, C_TRT_MOD)
                    trt_fp8_bmm(acc, r, "fp8_block_scaling_bmm_v", T_, VHD, KVLORA, H_, C_TRT_MOD)
                    elementwise(acc, r, "bmm_out_copy_v", T_ * H_ * VHD, T_ * H_ * VHD * 4, C_TRT_MOD)
                else:
                    gemm(acc, r, "bmm_out_v", T_, VHD, KVLORA, "bf16", batch=H_, cite=C_TRT_MOD)
            _lin(acc, r, "o_proj", T_, HID, H_ * VHD, gk, C_TRT_MOD)
    return resolve(acc.out(), df)


def _module(df, phase):
    parts = []
    for fw, fn in (("vllm", _vllm_module), ("trtllm", _trt_module)):
        m = (df["fw"] == fw).to_numpy()
        if m.any():
            sub = df[m].reset_index(drop=True)
            o = fn(sub, phase)
            o["row"] = np.flatnonzero(m)[o["row"].to_numpy()]
            parts.append(o)
    return pd.concat(parts, ignore_index=True)


def mla_context_module(df):
    return _module(df, "ctx")


def mla_generation_module(df):
    return _module(df, "gen")


# ------------------------------------------------------------------ wideep (SGLang DeepseekV2AttentionMLA, fp8_block, fp8 KV)
def _sgl_fp8_bmm(acc, rows, name, T, H, N, K, graph):
    """per_tensor_quant_mla_fp8 (2 triton launches, grid (num_seq, num_head)) + cuBLASLt fp8 bmm."""
    for st in ("stage1_amax", "stage2_quant"):
        acc.add(rows, name=f"{name}.per_tensor_quant_{st}", grid=np.maximum(T * H, 1), occ=16,
                u_cc=K * 3.0, hbm_bytes=T * H * K * (2 if st == "stage1_amax" else 3), dep=1.0 if st == "stage1_amax" else 0.0,
                graph=graph, cite=C_BMM_S)
    gemm(acc, rows, name, T, N, K, "fp8bmm", batch=H, graph=graph, cite=C_BMM_S)


# Framework ops on the host path of the eager prefill that launch nothing (views, splits, slices, new_empty,
# reshape) counted from forward_mha.py:99-277 and the attention backend's q/k/v views (backend part guessed).
WIDE_CTX_VIEW_OPS = 18


def _wideep(df, phase):
    """SGLang DeepseekV2AttentionMLA (DeepSeek-V3 fp8_block linears, bf16 KV), upstream collector C_WIDE."""
    acc = Acc()
    idx = np.arange(len(df))
    H = _arr(df, "num_heads"); B = _arr(df, "batch_size"); L = _arr(df, "isl")
    graph = 0 if phase == "ctx" else 1
    T = B * L if phase == "ctx" else B
    r = idx
    cite = C_WIDE_CTX if phase == "ctx" else C_WIDE_GEN
    # no fused_qkv_a_proj: the latent comes from the cached qkv_latent_func output (C_WIDE_CTX)
    rowwise(acc, r, "q_a_layernorm", T, QLORA, T * QLORA * 4, cite, graph=graph)
    rowwise(acc, r, "kv_a_layernorm", T, KVLORA, T * KVLORA * 4, cite, graph=graph)
    _lin(acc, r, "q_b_proj", T, H * (NOPE + ROPE), QLORA, "fp8_block", cite, graph)
    if phase == "ctx":
        elementwise(acc, r, "rotary_embedding", T * (H + 1) * ROPE, T * (H + 1) * ROPE * 4, cite, graph=graph, ops=6.0)
        elementwise(acc, r, "q_pe_setitem_copy", T * H * ROPE, T * H * ROPE * 4, C_WIDE_MHA, graph=graph)
        elementwise(acc, r, "set_mla_kv_buffer", T * LAT, T * LAT * 4, C_WIDE_MHA + "; " + C_WIDE_KV, graph=graph)
        _lin(acc, r, "kv_b_proj", T, H * (NOPE + VHD), KVLORA, "fp8_block", C_WIDE_MHA, graph)
        elementwise(acc, r, "concat_mla_k", T * H * (NOPE + ROPE), T * H * ((NOPE + ROPE) * 2 + NOPE * 2 + ROPE * 2 / H),
                    C_WIDE_MHA, graph=graph)
        n0 = len(acc.parts)
        # Round 3b: FlashInfer (sglang 0.5.10 pins flashinfer 0.6.7.post2, python/pyproject.toml:30; backend "auto" on
        # sm90, flashinfer_mla_backend.py:246-252) resolves to its FA3-derived sm90 kernel (flashinfer/utils.py:494-503,
        # determine_attention_backend). Read at flashinfer@v0.6.7.post2: tile 128x128 for d192/dv128
        # (hopper/prefill_sm90.cuh:507-524, "hack for deepseek prefill", same for the ragged dispatch :556), 2 MMA
        # warpgroups + producer (kernel_traits.cuh:62 NUM_WARPS = (CTA_Q/64+1)*4) with intra-WG overlap
        # (mainloop_mma.cuh:197-289 warpgroup_wait<1>) -> ilp 2 as FA3; work assigned on the host by PrefillSM90Plan
        # (attention/scheduler.cuh:870-950: requests sorted by kv_len descending, q tiles last-first, each to the
        # least-loaded of num_SM CTAs via a min-heap) = LPT list scheduling -> the same skew bound as FA3's dynamic
        # scheduler. So both backends are priced with the same tile; the flashinfer stand-in is no longer guessed.
        fa3_mha_prefill(acc, r, B=B, H=H, L=L, graph=graph, guessed=1, ilp=2.0, dynamic=1,
                        cite=C_WIDE_MHA + "; FA3 vllm-fa/sgl-attn tile (fa3) or flashinfer@v0.6.7.post2 "
                             "hopper/prefill_sm90.cuh:507-524, kernel_traits.cuh:62, attention/scheduler.cuh:870-950 "
                             "(flashinfer, same 128x128 / 2-WG / LPT structure)")
        # host ops: the view/split ops plus one CPU add per request (sum over seq_lens_cpu), on the main launch
        main = acc.parts[n0 + 1]
        main["host_ops"] = WIDE_CTX_VIEW_OPS + B[main["row"].to_numpy()]
    else:
        gemm(acc, r, "bmm_w_kc_bf16", T, KVLORA, NOPE, "bf16", batch=H, graph=graph, cite=C_WIDE_BMM)
        elementwise(acc, r, "rotary_embedding", T * (H + 1) * ROPE, T * (H + 1) * ROPE * 4, cite, graph=graph, ops=6.0)
        elementwise(acc, r, "set_mla_kv_buffer", T * LAT, T * LAT * 4, C_SGL_FA + "; " + C_WIDE_KV, graph=graph)
        fa3_mla_absorbed(acc, r, B=B, H=H, Lq=np.ones(len(df)), Lk=L + 1, causal=False, prepare=True, graph=graph,
                         fa3=(df["kernel_source"] == "fa3").to_numpy(),
                         kv_bytes=2, name="mla_decode", guessed=1,
                         cite=C_WIDE_GEN + "; " + C_WIDE_KV + "; fa3: " + C_SGL_FA + "; flashinfer MLA decode guessed same")
        gemm(acc, r, "bmm_w_vc_bf16", T, VHD, KVLORA, "bf16", batch=H, graph=graph, cite=C_WIDE_BMM)
    _lin(acc, r, "o_proj", T, HID, H * VHD, "fp8_block", cite, graph)
    out = resolve(acc.out(), df)
    out["guessed"] = 1
    return out


def wideep_context_mla(df):
    return _wideep(df, "ctx")


def wideep_generation_mla(df):
    return _wideep(df, "gen")


# ------------------------------------------------------------------ mla_bmm
def mla_bmm(df):
    acc = Acc()
    idx = np.arange(len(df))
    T = _arr(df, "num_tokens"); H = _arr(df, "num_heads")
    pre = (df["op_name"] == "mla_gen_pre").to_numpy()
    N = np.where(pre, KVLORA, VHD); K = np.where(pre, NOPE, KVLORA)
    ks = df["kernel_source"].to_numpy()
    for src in np.unique(ks):
        m = ks == src
        r = idx[m]
        T_, H_, N_, K_ = _sel(m, T, H, N, K)
        if src in ("vllm_torch_bmm", "sglang_torch_bmm", "trtllm_bmm_out"):
            gemm(acc, r, "bmm_bf16", T_, N_, K_, "bf16", batch=H_,
                 cite=C_CUBLAS + "; " + (C_BMM_V if src.startswith("vllm") else C_BMM_S if src.startswith("sglang") else C_BMM_T))
        elif src in ("sglang_sgl_kernel_bmm_fp8", "sglang_flashinfer_bmm_fp8"):
            _sgl_fp8_bmm(acc, r, "bmm_fp8", T_, H_, N_, K_, 1)
        elif src == "trtllm_fp8_block_scaling_bmm_out":
            trt_quant_1x128_permute102(acc, r, "fp8_quant_1x128_permute102", T_, H_, K_, C_BMM_T)
            trt_fp8_bmm(acc, r, "fp8_block_scaling_bmm", T_, N_, K_, H_, C_BMM_T)
        else:
            raise KeyError(src)
    return resolve(acc.out(), df)


# ------------------------------------------------------------------ glm53 sparse MLA module
def glm53_attention_module(df):
    acc = Acc()
    geo = df["geometry"].map(json.loads)
    H = geo.map(lambda g: g["num_heads"]).to_numpy(float)
    ctx = geo.map(lambda g: g["is_context"]).to_numpy(bool)
    gk = np.where(geo.map(lambda g: g["projection_quant_mode"]).to_numpy() == "fp8_block", "fp8_block", "bfloat16")
    hid = geo.map(lambda g: g["hidden_size"]).to_numpy(float)
    hd = geo.map(lambda g: g["head_dim"]).to_numpy(float)
    vd = geo.map(lambda g: g["value_head_dim"]).to_numpy(float)
    lat = geo.map(lambda g: g["kv_lora_rank"]).to_numpy(float)
    ql = geo.map(lambda g: g["q_lora_rank"]).to_numpy(float)
    ih = geo.map(lambda g: g["index_n_heads"]).to_numpy(float)
    idd = geo.map(lambda g: g["index_head_dim"]).to_numpy(float)
    pool = geo.map(lambda g: g["index_pool"]).to_numpy(float)
    topk = geo.map(lambda g: g["index_topk"]).to_numpy(float)
    B = _arr(df, "batch_size"); P = _arr(df, "prefix"); X = _arr(df, "x")
    T = np.where(ctx, B * X, B)
    Lk = np.where(ctx, P + X, X)
    Lq = np.where(ctx, X, 1.0)
    idx = np.arange(len(df))
    for g_ in ("bfloat16", "fp8_block"):
        m = gk == g_
        if not m.any():
            continue
        r = idx[m]
        T_, H_, hid_, hd_, vd_, lat_, ql_, ih_, idd_, pool_, topk_, B_, Lk_, Lq_, c_ = _sel(
            m, T, H, hid, hd, vd, lat, ql, ih, idd, pool, topk, B, Lk, Lq, ctx)
        _lin(acc, r, "fused_qkv_a_proj", T_, ql_ + lat_, hid_, g_, C_GLM)
        rowwise(acc, r, "q_a_layernorm", T_, ql_, T_ * ql_ * 4, C_GLM)
        rowwise(acc, r, "kv_a_layernorm", T_, lat_, T_ * lat_ * 4, C_GLM)
        _lin(acc, r, "q_b_proj", T_, H_ * hd_, ql_, g_, C_GLM)
        # indexer: wq_b, (wk + gate/weights), k norm, pool compress + write, q rotate/quant, logits, topk
        _lin(acc, r, "indexer_wq_b", T_, ih_ * idd_, ql_, g_, C_GLM)
        _lin(acc, r, "indexer_wk_weights", T_, idd_ + ih_ + 1, hid_, g_, C_GLM)
        rowwise(acc, r, "indexer_k_norm", T_, idd_, T_ * idd_ * 4, C_GLM, guessed=1)
        elementwise(acc, r, "kpool_compress_write", T_ * idd_, T_ * idd_ * 3, C_GLM, guessed=1, ops=8.0)
        elementwise(acc, r, "indexer_q_hadamard_fp8", T_ * ih_ * idd_, T_ * ih_ * idd_ * 3, C_GLM, guessed=1, ops=8.0)
        npool = cdiv(Lk_, pool_)
        sgl = (df["fw"] == "sglang").to_numpy()[m]
        # vLLM: logits skipped whenever Lk <= topk (<GLM> vllm sparse_indexer). SGLang 0.5.20: skipped only in
        # extend (context) when the max kv length <= index_topk; decode always scores (<GLM> dsa_indexer_kpool.py)
        sparse = np.where(sgl & ~c_, True, Lk_ > topk_)
        if sparse.any():
            rs = r[sparse]
            Ts, ihs, idds, nps, Lqs, Lks, cs, tks, pls, sg_ = _sel(sparse, T_, ih_, idd_, npool, Lq_, Lk_, c_, topk_, pool_,
                                                                   sgl)
            # causal fraction of pools visible to a fresh query block
            vis = np.where(cs, np.clip((Lks - Lqs / 2) / Lks, 0.5, 1.0), 1.0)
            gemm(acc, rs, "indexer_fp8_mqa_logits", Ts * ihs, nps * vis, idds, "fp8bmm", cite=C_GLM + "; DeepGEMM mqa logits guessed")
            elementwise(acc, rs, "indexer_head_reduce", Ts * nps * vis, Ts * nps * vis * (4 + 4), C_GLM, guessed=1)
            # SGLang: one fused kpool top-k + transform kernel writes the expanded topk token ids;
            # vLLM: pool top-k then a separate expansion launch
            acc.add(rs, name="indexer_topk", grid=np.maximum(Ts, 1), occ=2, u_cc=nps * vis * 8.0, dep=4.0,
                    hbm_bytes=Ts * nps * vis * 4 + Ts * np.where(sg_, tks, tks / pls) * 4, guessed=1, cite=C_GLM)
            v_ = ~sg_
            if v_.any():
                elementwise(acc, rs[v_], "topk_pool_expand", Ts[v_] * tks[v_], Ts[v_] * tks[v_] * 8, C_GLM)
        short = sgl & c_ & ~sparse
        if short.any():
            # SGLang extend short sequence: zeros(T, topk) fp32, topk_transform over it, full(T, kpool-1, -1), cat
            rq = r[short]
            Tq, tkq, plq = _sel(short, T_, topk_, pool_)
            elementwise(acc, rq, "short_topk_dummy_zeros", Tq * tkq, Tq * tkq * 4, C_GLM)
            acc.add(rq, name="short_topk_transform", grid=np.maximum(Tq, 1), occ=2, u_cc=tkq * 8.0, dep=2.0,
                    hbm_bytes=Tq * tkq * 8, guessed=1, cite=C_GLM)
            elementwise(acc, rq, "short_topk_pad_fill", Tq * (plq - 1), Tq * (plq - 1) * 4, C_GLM)
            elementwise(acc, rq, "short_topk_cat", Tq * (tkq + plq - 1), Tq * (tkq + plq - 1) * 8, C_GLM)
        gemm(acc, r, "bmm_q_absorb", T_, lat_, hd_, "bf16", batch=H_, cite=C_GLM)
        elementwise(acc, r, "kv_cache_write", T_ * lat_, T_ * lat_ * 4, C_GLM)
        # sparse MLA: each query token attends k = min(visible, topk) latent rows, heads padded to 64
        kk = np.minimum(Lk_, topk_)
        hb = cdiv(H_, 64)
        units = T_ * hb
        nb = cdiv(kk, 64)
        flops = 2.0 * 64 * 64 * (lat_ + lat_) * nb
        kv_unique = np.minimum(B_ * Lk_, T_ * kk) * lat_ * 2
        acc.add(r, name="sparse_mla_fwd", grid=units, occ=1, units=units, u_tc_bf16=flops, u_cc=4.0 * 64 * 64 * nb,
                u_sfu=64.0 * 64 * nb, hbm_bytes=kv_unique + T_ * H_ * lat_ * 2 * 2,
                l2_bytes=T_ * hb * kk * lat_ * 2 + T_ * H_ * lat_ * 4, dep=1.0, guessed=1,
                cite=C_GLM + "; FlashInfer sparse MLA SM90 / SGLang dsa: 64-head x 64-token tile guessed")
        gemm(acc, r, "bmm_v_absorb", T_, vd_, lat_, "bf16", batch=H_, cite=C_GLM)
        _lin(acc, r, "o_proj", T_, hid_, H_ * vd_, g_, C_GLM)
    out = resolve(acc.out(), df)
    # audit UNVERIFIABLE (vllm/0.31.0): collector commit b7a0c078bb not public, FlashInfer 0.7.0.post1 sparse-MLA SM90
    # tile and indexer kernels not traced -> every launch of those rows is guessed (scored separately)
    unv = (df["collection"] == "vllm/0.31.0").to_numpy()[out["row"].to_numpy()]
    out.loc[unv, "guessed"] = 1
    return out


TABLES = {
    ("mla", "context_mla"): context_mla,
    ("mla", "generation_mla"): generation_mla,
    ("mla", "mla_context_module"): mla_context_module,
    ("mla", "mla_generation_module"): mla_generation_module,
    ("mla", "wideep_context_mla"): wideep_context_mla,
    ("mla", "wideep_generation_mla"): wideep_generation_mla,
    ("mla_bmm", "mla_bmm"): mla_bmm,
    ("glm53_attention", "glm53_attention_module"): glm53_attention_module,
}
