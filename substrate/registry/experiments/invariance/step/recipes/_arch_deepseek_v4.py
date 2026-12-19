"""DeepSeek-V4 (DeepseekV4ForCausalLM) layer builder for the vLLM step recipe, written by code analysis of
vllm@v0.25.1 and vllm@v0.21.0 (2026-12-18) for H200 (sm90), TP8, DP1, the InferenceX served settings:
  max_num_seqs 512, max_num_batched_tokens 512, prefix caching off, kv_cache_dtype fp8 (-> fp8_ds_mla),
  block_size 256, quantization deepseek_v4_fp8, cudagraph_mode FULL_DECODE_ONLY, compilation mode NONE,
  enable_flashinfer_autotune false, no speculative decoding.
The builder reads the engine version from serve["version"] (through CAPTURE_OVERRIDE, see _STATE) and branches
only where the two tags differ. Cites: V25 = vllm@v0.25.1, V21 = vllm@v0.21.0. Library refs:
  FlashMLA vllm-project/FlashMLA@a6ec2ba7 at both tags (V25/V21:cmake/external_projects/flashmla.cmake:21-22) --
    the ref lower_sparse's FlashMLA SM90 sparse kernels were read at (no library gap for attention);
  DeepGEMM deepseek-ai/DeepGEMM@a6b593d2 (V25:cmake/external_projects/deepgemm.cmake:31-34) / @891d57b4
    (V21:cmake/external_projects/deepgemm.cmake:22-23); tilelang 0.1.9 (requirements/cuda.txt, both).
Model code: V25 vllm/models/deepseek_v4/{nvidia/model.py, attention.py, nvidia/flashmla.py, compressor.py,
nvidia/ops/o_proj.py}; V21 vllm/model_executor/models/deepseek_v4.py, layers/deepseek_v4_attention.py,
layers/deepseek_compressor.py, layers/mhc.py.

The pin (3b3ffc977c2a) is not needed for these cells (the near-pin DeepSeek-V4 cells are DP8, refused); this
builder prices v0.25.1 / v0.21.0 only and refuses any other version.
"""
from __future__ import annotations

import math

import numpy as np
import pandas as pd

import launch  # noqa: E402  (breadth/ is on sys.path via the pin recipe)
import lower_sparse as LS  # noqa: E402

# PIN (the pin recipe module) is injected by the loader before this file executes.
V25 = "vllm@v0.25.1:"
V21 = "vllm@v0.21.0:"
TAGS = {"0.25.1": V25, "0.21.0": V21}
ARCH = "DeepseekV4ForCausalLM"
R0 = np.zeros(1, np.int64)
SMS = 132
_STATE = {}   # serve dict of the model being resolved (CAPTURE_OVERRIDE runs inside resolve, the builder right after)


def _version(cfg):
    v = str(cfg.get("version") or (_STATE.get("serve") or {}).get("version") or "")
    if v not in TAGS:
        raise SystemExit(f"_arch_deepseek_v4: version {v!r} not analysed (analysed: {sorted(TAGS)}); "
                         "pass serve['version']")
    return v


# ============================================================================ capture rule (resolve hook)
def _capture(cp, serve):
    """Capture sizes: max = min(max_num_seqs*(1+k)*2, 512, max_num_batched_tokens); list [1,2,4] + 8..248/8 +
    256..max/16 (+ max_num_batched_tokens if <= max) (V25:vllm/config/vllm.py:1719-1775; V21:vllm/config/vllm.py:
    1536-1580, same rule). FULL_DECODE_ONLY = (FULL for uniform decode, NONE otherwise): uniform decode batches
    replay one FULL graph padded to the next capture size, every other batch runs eagerly (no PIECEWISE).
    Default mode for this arch would be breakable PIECEWISE (V25:vllm/config/vllm.py:1111-1137 auto-enables
    VLLM_USE_BREAKABLE_CUDAGRAPH and compile mode NONE); handled as the pin's PIECEWISE rule."""
    _STATE["serve"] = dict(serve)
    v = str(serve.get("version") or "")
    if v not in TAGS:
        raise SystemExit(f"_arch_deepseek_v4: serve['version'] {v!r} not analysed (analysed: {sorted(TAGS)})")
    if int(serve.get("dp") or 1) > 1:
        raise SystemExit("_arch_deepseek_v4: DP > 1 not modelled")
    if cp["q"] > 1:
        raise SystemExit("_arch_deepseek_v4: speculative decoding (DeepSeek-V4 MTP) not analysed")
    if serve.get("enable_prefix_caching"):
        raise SystemExit("_arch_deepseek_v4: prefix caching on not analysed (cells run it off)")
    mx = serve.get("max_cudagraph_capture_size")
    mx = int(mx) if mx is not None else min(cp["mns"] * cp["q"] * 2, 512)
    mx = min(mx, cp["mnbt"])
    sizes = PIN.capture_tokens(mx)
    if cp["mnbt"] <= mx and cp["mnbt"] not in sizes:
        sizes = sorted(sizes + [cp["mnbt"]])
    mode = str(serve.get("cudagraph_mode") or "FULL_AND_PIECEWISE").upper()
    if mode == "FULL_DECODE_ONLY":
        return 0, [], [n for n in sizes if n <= cp["mns"]]
    if mode in ("NONE",):
        return 0, [], []
    return mx, sizes, [n for n in sizes if n <= cp["mns"]]


CAPTURE_OVERRIDE = {ARCH: _capture}
BREAKABLE = {ARCH}     # V25:vllm/config/vllm.py:1111-1137 (only affects PIECEWISE steps, absent under FULL_DECODE_ONLY)


# ============================================================================ helpers
def _st(L, s):
    if L is None:
        return None
    L = L.copy()
    L["stream"] = int(s)
    return L


def _cat(parts, graph=None):
    return PIN._cat(parts, graph)


_THETA = []


def _bf16(M, N, K, cite, graph):
    """cuBLAS bf16 GEMM with its candidate algorithms collapsed to the fastest one. PIN.gemm('bf16') returns every
    cuBLAS candidate as an `alt`; price_launches takes the min over alts of the WHOLE op, so an op that mixes a
    multi-alt GEMM with other launches would be priced on an alt that holds only the GEMM. The fastest candidate
    of an independent GEMM is the same alone or in the op (per-stream sums and the stream max are monotone), so
    it is chosen here with the default theta (stepmodel.load_theta(); a caller passing another theta to StepModel
    gets that default's choice: protocol limit, see the hook note)."""
    import stepmodel as SM
    L = PIN.gemm(M, N, K, "bf16", cite, graph)
    if L["alt"].nunique() <= 1:
        return L
    if not _THETA:
        _THETA.append(PIN.THETA if PIN.THETA is not None else SM.load_theta()[0])   # PIN.THETA: the StepModel's theta
    best, ba = None, 0
    alts, Gs, Hs = SM.price_alts(L, _THETA[0])     # each alt as price_launches prices it alone
    for a, G, H in zip(alts, Gs, Hs):
        if best is None or G + H < best:
            best, ba = G + H, a
    return L[L["alt"] == ba].assign(alt=0).reset_index(drop=True)


def _ar(T, H, tp, graph, cite):
    """Standalone TP all-reduce of T x H bf16 (no fused AR+norm in this model: the norms live in the mHC kernels).
    Order: NCCL-symm (VLLM_USE_NCCL_SYMM_MEM 0, off) -> FlashInfer AR (VLLM_ALLREDUCE_USE_FLASHINFER 0, off) ->
    custom AR (< 256 KiB at TP8 sm90) -> torch symm-mem (<= 64 MiB) -> pynccl
    (V25:vllm/distributed/device_communicators/cuda_communicator.py:273-339, all_reduce_utils.py:31-57,
    custom_all_reduce.py:241-243, envs.py:1708-1714,1821-1823; V21:cuda_communicator.py:185-230, same tables)."""
    S = T * H * 2.0
    ch = "custom" if S < 256 * 2**10 else "symm" if S <= 64 * 2**20 else "nccl"
    return PIN.allreduce(S, tp, graph, cite, ch)


def _hc_prenorm_gemm(T, K, N, graph, cite):
    """DeepGEMM sm90 tf32_hc_prenorm_gemm: block_m 64, block_k 64, block_n align(N,16), 128 math + 128 TMA threads,
    split-K n_splits = compute_num_split(64, K, ceil(T/64)) = max(1, min(132 // ceil(T/64), K/64/4))
    (DG@a6b593d2:csrc/jit_kernels/impls/sm90_tf32_hc_prenorm_gemm.hpp:71-110; V25:vllm/model_executor/kernels/
    mhc/tilelang_kernels.py:28-40; mhc/tilelang.py:165-201,416-423). Out [splits, T, N] fp32 + row sqrsum."""
    mt = max(1, math.ceil(T / 64))
    ns = max(1, min(SMS // mt, (K // 64) // 4))
    bn = int(math.ceil(N / 16) * 16)
    units = mt * ns
    kps = K / ns
    return launch.frame(R0, name="dg_tf32_hc_prenorm_gemm", grid=units, occ=1, u_tc_tf32=2 * 64 * bn * kps,
                        u_cc=64 * kps * 2, hbm_bytes=T * K * 2 + N * K * 4 + ns * T * (N + 1) * 4,
                        l2_bytes=units * (64 * kps * 2 + bn * kps * 4) + ns * T * (N + 1) * 4, graph=graph,
                        guessed=1, cite=cite + " (tile/stages from the .hpp; mainloop not lowered)"), ns


def _mhc_post_pre(T, H, hc, it, graph, cite_v, norm_fused, first=False):
    """mHC per sub-block. first: mhc_pre (tf32 prenorm GEMM + big_fuse); else mhc_fused_post_pre:
    T <= 16 -> mhc_fused_tilelang (post-mapping + prenorm FMA GEMM, grid T x 24/tile_n x 4 splits, 256 thr;
    tile_n 2 if T < 8 else 3) + big_fuse; T > 16 -> mhc_post_tilelang (grid T, 128 thr) + DeepGEMM tf32 prenorm
    GEMM + big_fuse. big_fuse: grid T, 96 thr, sinkhorn `it` rounds on the hc x hc mix; V25 fuses the next
    attn/ffn RMSNorm into it (mhc_pre_big_fuse_with_norm_tilelang), V21 runs a separate RMSNorm."""
    N = (2 + hc) * hc
    K = hc * H
    parts = []
    if first:
        g, ns = _hc_prenorm_gemm(T, K, N, graph, cite_v)
        parts.append(g)
    elif T <= 16:
        tile = 2 if T < 8 else 3
        ns = 4                                     # hidden 7168 > 4096 -> 4 splits
        grid = T * (N // tile) * ns
        parts.append(launch.frame(R0, name="mhc_fused_tilelang", grid=grid, occ=4,
                                  u_cc=(H / ns) * hc * (hc + 1) * 2 + tile * hc * (H / ns) * 2,
                                  hbm_bytes=T * (2 * hc * H * 2 + H * 2) + N * K * 4 + ns * T * (N + 1) * 4,
                                  l2_bytes=grid * (tile * hc * H / ns * 4 + hc * H / ns * 2 + H / ns * 2),
                                  graph=graph, guessed=1, cite=cite_v + " (mhc_fused_tilelang, T <= 16)"))
    else:
        parts.append(launch.frame(R0, name="mhc_post_tilelang", grid=T, occ=8, u_cc=hc * H * (hc + 1) * 2,
                                  hbm_bytes=T * (2 * hc * H * 2 + H * 2 + hc * (hc + 1) * 4), graph=graph,
                                  guessed=0, cite=cite_v + " (mhc_post_tilelang grid T, 128 thr)"))
        g, ns = _hc_prenorm_gemm(T, K, N, graph, cite_v)
        parts.append(g)
    parts.append(launch.frame(R0, name="mhc_pre_big_fuse" + ("_with_norm" if norm_fused else ""), grid=T, occ=16,
                              u_cc=hc * H * 2 + it * hc * hc * 8 + (H * 4 if norm_fused else 0), u_sfu=it * hc * hc,
                              u_chain=it * 4, hbm_bytes=T * (hc * H * 2 + H * 2 + ns * (N + 1) * 4 + N * 4),
                              graph=graph, guessed=1, cite=cite_v + " (big_fuse grid T, 96 thr; sinkhorn chain guessed)"))
    if not norm_fused:
        parts.append(PIN.ew("rmsnorm", T * H, T * H * 2, T * H * 2, cite_v + " (separate attn/ffn RMSNorm)", cc=5,
                            graph=graph))
    return _cat(parts, graph)


# ============================================================================ eager host work (V21)
# The cells serve with compilation_config.mode=NONE (e2e/cells_dev.yaml 'unexpressed'), so the model is not
# compiled (V21:vllm/config/vllm.py:955-963,985-989; the @support_torch_compile on DeepseekV4Model,
# V21:vllm/model_executor/models/deepseek_v4.py:1255, is inert) and custom ops stay on (custom_ops 'all',
# V21:vllm/config/vllm.py:995-1005). FULL_DECODE_ONLY = (FULL, NONE) (V21:vllm/config/compilation.py:62): a
# batch that is not uniform decode dispatches to CUDAGraphMode.NONE (V21:vllm/v1/cudagraph_dispatcher.py:
# 234-323), so every mixed or prefill step runs the
# Python forward eagerly. Its CPU floor, in the step/compose.py convention (eager_host_counts, _EB): each
# launch pays t_host (the lowerings); each torch/pybind binding call that launches nothing (allocation, view,
# slice, size/stride read passed to a kernel, custom-op dispatch entry, stream/event call, CUDA driver host
# call) and each Python frame in library code pays t_pyop. Assert-only dtype/shape checks are not counted
# (under-count side). No host<->GPU sync exists in this forward at V21: the only .item() calls in the DSV4
# attention/indexer path read CPU tensors (V21:vllm/v1/attention/backends/mla/flashmla_sparse.py:529-569,
# indexer.py:95-111,378-707) and the MoE path (fused_moe/, Marlin) has none, so the eager region stays
# max(H, G) (compose rule) and nothing is serialised. Units per call (binding calls + frames), guessed=1:
#   lin  fp8 block linear (FlashInferFp8DeepGEMMDynamicBlockScaledKernel first on CUDA,
#        V21:vllm/model_executor/kernels/linear/__init__.py:189-195): compose _EB lin 23 + 11
#   tri  Python-launched Triton kernel with >~12 args (triton 3.6 with torch 2.11, V21:requirements/cuda.txt;
#        compose qkn note: 13 frames + 23 binds)
#   tl   tilelang 0.1.9 JITKernel call (tvm-ffi): 2 binds + 3 frames (guessed)
#   dg   DeepGEMM call through vllm/utils/deep_gemm.py wrappers (V21:deep_gemm.py:290-470: wrapper + _lazy_init
#        frames, 1 binding, ~4 cuTensorMapEncode host calls as binding-equivalents, compose convention): 7
#   cop  torch.ops.vllm custom-op dispatch entry + registered function frame: 1 + 2
#   mod  nn.Module __call__ (_wrapped_call_impl, _call_impl) + forward frame: 3
#   ar   symm-mem all-reduce at TP8 (compose _EB ar_symm 15 + 13)
#   norm vLLM RMSNorm CustomOp -> forward_cuda -> ops.rms_norm: mod 3 + dispatch 1 + wrapper 1 + 2 binds = 7
#   moe  FusedMoE runner + DeepseekV4 routing + modular kernel without the experts body: compose moe_triton
#        361 less TritonExperts' own (2 Triton stacks 72, 60 specialisation calls, config search ~10) = 219;
#        + MarlinExperts body (V21:fused_moe/experts/marlin_moe.py:52-385, 720-773: fused_marlin_moe,
#        moe_align_block_size, 3 _resize_cache views, 2 moe_wna16_marlin_gemm wrappers, swiglu_limit_func
#        slices, moe_sum) 20 binds + 15 frames
_U21 = dict(lin=34, tri=36, tl=5, dg=7, cop=3, mod=3, ar=28, norm=7, moe=219 + 35)
_C21 = "eager Python host work counted from V21 code (compose.py convention; guessed)"


def _host(L, n):
    """Add n framework ops (t_pyop each) to the op's first launch row. Called only for eager (graph 0) keys."""
    if L is None or not len(L) or n <= 0:
        return L
    L = L.copy()
    i = L.index[0]
    L.loc[i, "host_ops"] = float(L.loc[i, "host_ops"]) + float(n)
    L.loc[i, "guessed"] = 1
    L.loc[i, "cite"] = str(L.loc[i, "cite"]) + "; +" + str(int(n)) + " " + _C21
    return L


# ============================================================================ the builder
def layers_deepseek_v4(graph, cfg, kind):
    ver = _version(cfg)
    V = TAGS[ver]
    v25 = ver == "0.25.1"
    H, tp, c = cfg["H"], cfg["tp"], cfg["config"]
    if not cfg["kv8"]:
        raise SystemExit("_arch_deepseek_v4: only kv_cache_dtype fp8 (fp8_ds_mla) analysed")
    att = graph.node(kind, op="Attention", holds_engine_kv=True)
    r = int(att.get("compress_ratio") or 1)
    W = int(att.get("window", c.get("sliding_window", 128)))
    HQ, D = int(att["n_q"]), int(att["d_h"])
    rope = int(att.get("qk_rope_head_dim", c.get("qk_rope_head_dim", 64)))
    Hl = HQ // tp                                     # 16 local heads
    Hp = 64 if Hl <= 64 else 128                      # FlashMLA h_q pad (V25:vllm/models/deepseek_v4/nvidia/flashmla.py:58-66)
    ql, ol, G = int(c["q_lora_rank"]), int(c["o_lora_rank"]), int(c["o_groups"])
    Gl = G // tp                                      # 2 local groups
    hpg = Hl // Gl                                    # 8 heads per group
    idx = graph.node(kind, role="block_index_scores")
    c4 = idx is not None
    ih, idd = int(c["index_n_heads"]), int(c["index_head_dim"])
    K_TOP = int(c["index_topk"])
    hc, it = int(c["hc_mult"]), int(c["hc_sinkhorn_iters"])
    first = graph.expand(graph.doc["stack"])[0] == kind
    hashed = graph.node(kind, role="hash_route") is not None
    ex = graph.node(kind, role="experts")
    E, K6, I = int(ex["experts"]), int(ex["top_k"]), int(ex["n"])
    Is = int(graph.node(kind, role="shared_gate_up")["n"]) // 2
    Is_r = int(math.ceil(Is / 128 / tp)) * 128        # block-fp8 TP pad (V25:nvidia/model.py:100-107): 384 at TP8
    bpe = lambda role, key="bytes_per_token": float((graph.node(kind, role=role) or {}).get(key, 0.0))
    BPT = 584.0                                       # fp8_ds_mla token record (graph caches bytes_per_entry 584)

    if v25:
        M = "vllm/models/deepseek_v4/nvidia/model.py"
        A = "vllm/models/deepseek_v4/attention.py"
        FM = "vllm/models/deepseek_v4/nvidia/flashmla.py"
        CMP = "vllm/models/deepseek_v4/compressor.py"
        MHC = V + "vllm/model_executor/kernels/mhc/tilelang.py:90-257,326-554; tilelang_kernels.py:52-503"
        SI = "vllm/model_executor/layers/sparse_attn_indexer.py"
    else:
        M = "vllm/model_executor/models/deepseek_v4.py"
        A = "vllm/model_executor/layers/deepseek_v4_attention.py"
        FM = A
        CMP = "vllm/model_executor/layers/deepseek_compressor.py"
        MHC = V + "vllm/model_executor/layers/mhc.py:181-343,596-763"
        SI = "vllm/model_executor/layers/sparse_attn_indexer.py"
    LAYER = V + (M + ":866-938" if v25 else M + ":1201-1255")
    T_ = lambda v: (v["Tg"], v["graph"])
    ops = {}

    # ---------------- eager Python host work per op (V21 only; units _U21 above). Counted per call from the code
    # each op dispatches through; added only to eager keys (graph 0), never to a FULL decode replay.
    u = _U21
    py = not v25

    def ehost(L, gph, n):
        return _host(L, n) if (py and not gph) else L

    def n_mhc(T):
        # mhc_fused_post_pre / mhc_pre (V21:MHC:181-343,596-763): custom op, 4 input views + 4 shape reads + 6
        # torch.empty + 1 view + 4 output views (19 binds), compute_num_split/cdiv/import frames (3); T <= 16:
        # mhc_fused_tilelang, else mhc_post_tilelang + DeepGEMM tf32_hc_prenorm_gemm; then big_fuse tilelang;
        # V21 separate attn/ffn RMSNorm (V21:M:1235,1253)
        return u["cop"] + 19 + 3 + (u["tl"] if T <= 16 else 2 * u["tl"] + u["dg"]) + u["tl"] + u["norm"]

    def n_in_gemms(T):
        # DeepseekV4Attention.forward (V21:A:287-354): module, o_padded empty + shape, deepseek_v4_attention custom
        # op, get_forward_context, o slice; attention_impl + attn_gemm_parallel_execute + envs lookup +
        # execute_in_parallel frames (V21:A:356-421; vllm/utils/multi_stream_utils.py:61-110): start record, per aux
        # stream (torch.cuda.stream enter/exit 2+2, wait, fn frame, done record) and the join wait; fused_wqa_wkv
        # (lin); compressor kv_score torch.mm + .T; C4: indexer.weights_proj ReplicatedLinear (module + apply +
        # F.linear) and the indexer compressor torch.mm + .T
        n_aux = 1 + 2 * int(c4)
        par = T <= 1024
        return (u["mod"] + 2 + u["cop"] + 1 + 1 + 2 + 1 + 2 + 1 + ((1 + 8 * n_aux) if par else 0) + u["lin"] + 2
                + ((u["mod"] + 3) + 2 if c4 else 0))

    N_QKV = 1 + 2 + 1 + 2 + 3 + u["tri"]   # split, 2 weight.data, wrapper, 2 empty_like, 3 shapes, Triton (V21:A:425-431)
    # one DeepseekCompressor call (V21:CMP:271-366): module, split, get_forward_context, 2 shape reads, is_rocm,
    # _save_partial_states_kernel (Triton) + 5 stride reads, next_power_of_2, _fused_kernel (Triton) + 5 reads
    N_CMP = u["mod"] + 1 + 1 + 2 + 1 + u["tri"] + 5 + 1 + u["tri"] + 5

    def n_attn_impl(Bp, Bd):
        # V21:A:416-521: maybe_execute_in_parallel (frame, record, fn0 frame; aux stream enter/exit, wait, fn1
        # frame, record, join wait = 8), wq_b (lin) + view, _fused_qnorm_rope_kv_insert (frame, 2 views, .to, op),
        # MLA compressor, F.pad; C4 adds the indexer (V21:A:1187-1209): module, wq_b (lin), view, its compressor,
        # fused_indexer_q_rope_quant (wrapper, 3 allocs, Triton), SparseAttnIndexer (module, CustomOp dispatch,
        # sparse_attn_indexer custom op, entry 13 = get_forward_context/fp8_dtype/_resolve_layer_name frames,
        # k slice, topk fill slice, workspace frames; V21:SI:100-177); prefill rows 27 (workspace shapes and
        # get_simultaneous frames, per chunk 2 slices, cp_gather wrapper, q/weights slices, 2 views,
        # fp8_fp4_mqa_logits (dg), shape, topk slice, is_xpu, top_k_per_row_prefill + 2 strides; V21:SI:178-255);
        # decode rows 19 (kv_cache_as_quant_view, reshape, 2 shapes, seq_lens slice, fp8_fp4_paged_mqa_logits (dg),
        # weights/topk slices, is_cuda, workspace frames, persistent_topk; V21:SI:256-330)
        n = 1 + 1 + 1 + u["lin"] + 1 + 5 + 8 + N_CMP + 1
        if c4:
            n += u["mod"] + u["lin"] + 1 + N_CMP + (1 + 3 + u["tri"]) + (u["mod"] + 1 + u["cop"] + 13)
            n += (27 if Bp else 0) + (19 if Bd else 0)
        return n

    def n_mla(Bp, Bd):
        # DeepseekV4MLAAttention.forward (V21:A:748-799): module, get_forward_context, cast; prefill
        # (V21:A:915-1046): 3 slices, _forward_prefill frame, CPU query_start index, 2 topk slices, shape, workspace
        # get_simultaneous frames (12); per chunk of 4 requests: compressed gather (block_table and seq_lens slices,
        # seq_lens // ratio, wrapper, Triton _dequantize_and_gather_k_kernel, 4 reads; V21:vllm/v1/attention/ops/
        # deepseek_v4_ops/cache_utils.py:306-350), SWA gather (4 slices, wrapper, Triton, 4 reads), 4 CPU index
        # ops, combine_topk_swa_indices (wrapper, torch.full, empty, 3 slices, Triton; cache_utils.py:445-500),
        # is_rocm, flash_mla_sparse_fwd (4 slices/views, interface 2 frames, binding); decode (V21:A:804-913):
        # frame, 3 slices, C4 compute_global_topk_indices_and_lens (wrapper, 2 empties, Triton, 3 slices/views;
        # cache_utils.py:352-400), is_rocm, 3 unsqueezes, flash_mla_with_kvcache (2 frames, binding, out view)
        n = u["mod"] + 2
        if Bp:
            nch = math.ceil(Bp / 4)
            per = ((2 + 2 + 1 + u["tri"] + 4) if r > 1 else 0) + (4 + 1 + u["tri"] + 4) + 4 + \
                (1 + 1 + 1 + 3 + u["tri"]) + 1 + 7
            n += 12 + per * nch
        if Bd:
            n += 1 + 3 + ((1 + 2 + u["tri"] + 3) if c4 else 0) + 1 + 3 + 4
        return n

    # o_proj (V21:A:309-354): o slice, is_rocm, fused_inv_rope_fp8_quant (wrapper, 3 allocs, Triton), z empty,
    # deepseek_v4_fp8_einsum custom op + fp8_einsum (dg), flatten, wo_b (lin)
    N_OPROJ = 1 + 1 + (1 + 3 + u["tri"]) + 1 + u["cop"] + u["dg"] + 1 + u["lin"]

    def n_moe(T):
        # DeepseekV4MoE (V21:M:887-906): module, _forward_fused_moe, GateLinear (module + torch.mm path), FusedMoE
        # runner/routing/modular kernel + MarlinExperts body (moe), shared DeepseekV4MLP (V21:M:73-122: module,
        # 2 lin, SiluAndMulWithClamp module + CustomOp + forward_cuda shape/empty/op), shared-experts aux stream
        # switch when T <= 256 (8), routed scale + shared add + view (V21:fused_moe/runner/moe_runner.py:348-365,
        # 660-683)
        return (u["mod"] + 1 + u["mod"] + 2 + u["moe"] + (u["mod"] + 2 * u["lin"] + u["mod"] + 1 + 3)
                + (8 if T <= 256 else 0) + 3)

    # ---------------- mHC before attention (attn RMSNorm fused in V25, separate in V21)
    ops["mhc_attn"] = (T_, lambda k: ehost(_mhc_post_pre(k[0], H, hc, it, k[1], MHC + "; " + LAYER, v25, first=first),
                                           k[1], u["mod"] + n_mhc(k[0])))   # + the decoder-layer module call

    # ---------------- input GEMMs (attn_gemm_parallel_execute): fused_wqa_wkv (fp8 block, replicated) on the
    # default stream; compressor kv_score (bf16 torch.mm -> fp32), indexer weights_proj (bf16 ReplicatedLinear) and
    # indexer-compressor kv_score on aux streams 0..2 when T <= VLLM_MULTI_STREAM_GEMM_TOKEN_THRESHOLD (1024)
    # (V25:attention.py:372-430, envs.py:1854-1856; V21:deepseek_v4_attention.py:356-414, envs.py:1698-1700)
    GP = V + (A + ":372-430" if v25 else A + ":356-414")
    coff = 2 if r == 4 else 1

    def in_gemms(k):
        T, gph = k
        par = T <= 1024
        parts = [PIN.gemm(T, ql + D, H, "fp8_block", GP + " fused_wqa_wkv", gph),
                 _st(_bf16(T, 2 * coff * D, H, GP + " compressor kv_score (torch.mm out fp32)", gph), 1 if par else 0)]
        if c4:
            parts.append(_st(_bf16(T, ih, H, GP + " indexer.weights_proj", gph), 2 if par else 0))
            parts.append(_st(_bf16(T, 2 * 2 * idd, H, GP + " indexer compressor kv_score", gph), 3 if par else 0))
        return ehost(_cat(parts, gph), gph, n_in_gemms(T))
    ops["attn_in_gemms"] = (T_, in_gemms)
    ops["q_kv_rmsnorm"] = (T_, lambda k: ehost(PIN.ew("fused_q_kv_rmsnorm", k[0] * (ql + D), k[0] * (ql + D) * 2,
                                                      k[0] * (ql + D) * 2, V + (A + ":345-352" if v25 else A + ":430-436")
                                                      + " (Triton fused_q_kv_rmsnorm)", cc=5, graph=k[1]), k[1], N_QKV))

    # ---------------- attention_impl: wq_b + fused q-norm/RoPE/kv-quant/insert on default; compressor(s) and the
    # indexer on aux streams. V25 (attention.py:432-511): C4 -> 3-way (default wq_b+insert | aux0 indexer, whose
    # own wq_b+q-quant overlaps its compressor on aux2 (attention.py:784-807) | aux1 MLA compressor); C128 ->
    # 2-way. V21 (deepseek_v4_attention.py:438-493): C4 -> default runs wq_b+insert THEN the MLA compressor,
    # aux0 runs the whole indexer serially (wq_b, compressor, q-quant, indexer op; :1187-1209); C128 -> 2-way.
    AI = V + (A + ":432-511" if v25 else A + ":416-521")
    S_save = bpe("compressor_save_state")
    S_cmp = bpe("compressor_compress") + bpe("compressor_store") if r == 128 else bpe("compressor_compress_store")
    S_isave, S_icmp = bpe("index_compressor_save_state"), bpe("index_compressor_compress_store")

    def compressor(T, n_emit, gph, save_b, cmp_b, hd, which):
        """save_partial_states (Triton, grid T) + compress->norm->RoPE->quant->store (grid T; only ratio-boundary
        tokens emit a record). V25: CuTe-DSL for head 512, Triton for the indexer's head 128
        (V25:compressor.py:271-390; common/ops/save_partial_states.py:27; nvidia/ops/sparse_attn_compress_cutedsl.py:
        2074-2121; common/ops/fused_compress_quant_cache.py:31-104); V21: Triton for both
        (V21:deepseek_compressor.py:311-366). Bytes per token / per record from the catalog graph roles."""
        C = V + (CMP + ":271-390" if v25 else CMP + ":311-366") + " (" + which + ")"
        return [PIN.ew(which + "_save_partial_states", T * hd * 2, T * save_b / 2, T * save_b / 2, C, cc=4, graph=gph),
                launch.frame(R0, name=which + "_compress_norm_rope_store", grid=max(T, 1), occ=8,
                             u_cc=(n_emit / max(T, 1)) * coff * r * hd * 8, u_sfu=(n_emit / max(T, 1)) * hd,
                             hbm_bytes=max(n_emit, 0.0) * cmp_b + T * 16, dep=1, graph=gph, guessed=1,
                             cite=C + " (grid = tokens; per-record work from graph bytes)")]

    def n_emit(v, ratio):
        """Records the compressor emits this step: decode tokens cross a ratio boundary with probability 1/ratio;
        a prefill chunk of sq tokens after pfx emits floor((pfx+sq)/ratio) - floor(pfx/ratio)."""
        d = v["Bd"] * v["qd"] / ratio
        p = v["Bp"] * (math.floor((v["pfx"] + v["sqp"]) / ratio) - math.floor(v["pfx"] / ratio)) if v["Bp"] else 0
        return float(d + p)

    def indexer_op(k, gph):
        """SparseAttnIndexer (V25:SI:395-646; V21:SI:177-350): topk buffer clear (fill -1); prefill rows:
        cp_gather_indexer_k_quant_cache -> DeepGEMM fp8_fp4_mqa_logits (ragged) -> top_k_per_row_prefill; decode rows:
        DeepGEMM fp8_fp4_paged_mqa_logits -> V25: cooperative_topk (rows <= 32, cluster 8 if rows <= 8 else 4,
        csrc/libtorch_stable/cooperative_topk.cu:94-101) else persistent_topk; V21: persistent_topk always."""
        T, Bd, ctxd, Bp, Pp, sqp, skp = k
        parts = [PIN.ew("topk_indices_fill_-1", T * K_TOP, 0, T * K_TOP * 4, V + (SI + ":395-398" if v25 else SI + ":177"),
                        cc=0, graph=gph)]
        if Bp:
            vis = max((skp - sqp / 2.0) / 4.0, 1.0)
            kvu = Bp * skp / 4.0
            C = V + (SI + ":399-495" if v25 else SI + ":199-255")
            parts.append(PIN.ew("cp_gather_indexer_k_quant_cache", kvu * 132, kvu * 132, kvu * 132, C, cc=1, graph=gph))
            parts += LS.mqa_logits_ragged(R0, Pp, ih, idd, Pp * vis, Pp * vis, gph,
                                          C + " (DG sm90_fp8_mqa_logits via fp8_fp4_mqa_logits)", kv_unique_tok=kvu)
            parts += LS.topk_per_row(R0, Pp, vis, K_TOP, gph, C + " (top_k_per_row_prefill)", "top_k_per_row_prefill")
        if Bd:
            L4 = max(math.floor(ctxd / 4), 1)
            C = V + (SI + ":496-646" if v25 else SI + ":303-350")
            parts += LS.mqa_logits_paged(R0, Bd, 1, ih, idd, L4, Bd * L4, gph, C + " (DG fp8_fp4_paged_mqa_logits)")
            if v25 and Bd <= 32:
                parts += LS.topk_cooperative(R0, Bd, L4, K_TOP, gph, C + "; csrc/libtorch_stable/cooperative_topk.cu:16-42,94-101",
                                             8 if Bd <= 8 else 4)
            else:
                parts += LS.topk_per_row(R0, Bd, L4, K_TOP, gph, C + "; csrc/libtorch_stable/topk.cu:17-230 (persistent_topk "
                                         "priced as per-row radix select, guessed)", "persistent_topk", guessed=1)
        return parts

    def attn_impl_key(v):
        return (v["Tg"], v["agraph"], v["Bd"], v["ctxd"], v["Bp"], int(v["Pp"]), v["sqp"], v["skp"], v["pfx"])

    def attn_impl(k):
        Tg, gph, Bd, ctxd, Bp, Pp, sqp, skp, pfx = k
        vv = dict(Bd=Bd, qd=1, Bp=Bp, sqp=sqp, pfx=pfx)
        T = Tg
        ins = V + (A + ":513-600" if v25 else A + ":523-557") + "; csrc/" + ("libtorch_stable/" if v25 else "") + \
            "fused_deepseek_v4_qnorm_rope_kv_insert_kernel.cu"
        qw = T * (Hp if v25 else Hl) * D * 2            # V25 kernel returns the head-padded q (zero-filled pads)
        main = [PIN.gemm(T, Hl * D, ql, "fp8_block", AI + " wq_b (ColumnParallel)", gph),
                PIN.ew("fused_qnorm_rope_kv_rope_quant_insert", T * Hl * D + T * D, T * Hl * D * 2 + T * D * 2,
                       qw + T * BPT, ins, cc=8, graph=gph)]
        mla_cmp = compressor(T, n_emit(vv, r), gph, S_save, S_cmp, D, "mla_compressor")
        if not c4:
            parts = main + [_st(x, 1) for x in mla_cmp]
        else:
            k_idx = (T, Bd, ctxd, Bp, Pp, sqp, skp)
            icmp = compressor(T, n_emit(vv, 4), gph, S_isave, S_icmp, idd, "indexer_compressor")
            iq = [PIN.gemm(T, ih * idd, ql, "fp8_block", AI + " indexer.wq_b (Replicated fp8)", gph),
                  launch.frame(R0, name="fused_indexer_q_rope_quant", grid=T * ih, occ=8, u_cc=idd * 6,
                               hbm_bytes=T * ih * idd * 3 + T * ih * 8, graph=gph, guessed=0,
                               cite=V + SI + (":127-250" if v25 else "") + " (Triton grid (T, heads))")]
            iop = indexer_op(k_idx, gph)
            if v25:
                parts = main + [_st(x, 1) for x in iq + iop] + [_st(x, 2) for x in mla_cmp] + \
                    [_st(x, 3) for x in icmp]   # nested aux2 overlap approximated as its own stream
            else:
                parts = main + mla_cmp + [_st(x, 1) for x in iq[:1] + icmp + iq[1:] + iop]
        if not v25:
            # q padded to the FlashMLA head count after the join (V21:deepseek_v4_attention.py:514-517)
            parts.append(PIN.ew("F.pad_q_heads", T * Hp * D, T * Hl * D * 2, T * Hp * D * 2, V + A + ":514-517",
                                cc=0, graph=gph))
        return ehost(_cat(parts, gph), gph, n_attn_impl(Bp, Bd))
    ops["attn_impl"] = (attn_impl_key, attn_impl)

    # ---------------- sparse MLA: FlashMLA (FLASHMLA_SPARSE_DSV4, the CUDA default on sm90,
    # V25:nvidia/model.py:759-790). decode: flash_mla_with_kvcache sparse fp8, SWA window cache + extra compressed
    # cache (C4: indexer top-k remapped by compute_global_topk_indices_and_lens; C128: indices prebuilt in metadata)
    # (V25:FM:145-235; V21:A:804-913). prefill: per chunk of 4 requests, dequantize_and_gather (compressed + SWA) into
    # a bf16 workspace, combine_topk_swa_indices, flash_mla_sparse_fwd with topk_length (V25:FM:237-347;
    # V21:A:915-1046). Kernel lowerings: lower_sparse (FlashMLA@a6ec2ba7 SM90 sparse decode/prefill).
    def mla_key(v):
        return (v["Bd"], v["ctxd"], v["Bp"], int(v["Pp"]), v["sqp"], v["pfx"], v["agraph"])

    def mla(k):
        Bd, ctxd, Bp, Pp, sqp, pfx, gph = k
        parts = []
        if Bd:
            Lc = float(ctxd)
            swa = min(W, Lc)
            ext = min(K_TOP, math.floor(Lc / 4)) if c4 else math.floor(Lc / r)
            Cd = V + (FM + ":145-235" if v25 else A + ":804-913")
            if c4:
                parts += LS.convert_index(R0, Bd, K_TOP, gph, Cd + " (compute_global_topk_indices_and_lens, Triton)",
                                          name="compute_global_topk_indices_and_lens")
            ktot = LS._rup64(np.array([swa]))[0] + (LS._rup64(np.array([ext]))[0] if ext > 0 else 0)
            parts += LS.fmla_sparse_decode(R0, Bd, 1, Hp, ktot, D, BPT, gph, Cd + "; FMLA@a6ec2ba7",
                                           guessed=1, kv_unique_tok=Bd * (swa + math.floor(Lc / r)))
        if Bp:
            P = np.array([float(pfx)])
            isl = np.array([float(sqp)])
            rr = np.array([float(r)])
            _, swa, ext, _ = LS._lens(P, isl, rr, np.array([float(K_TOP)]), np.array([float(W)]))
            nch = np.array([math.ceil(Bp / 4)], float)     # PREFILL_CHUNK_SIZE 4 (V25:A:123; V21:A:89)
            pp = LS._attn_context_gather(R0, np.array([float(Pp)]), np.array([float(Bp)]), P + isl, isl,
                                         np.array([float(Hp)]), swa, ext, rr, P, "vllm", nch)
            Cp = V + (FM + ":237-347" if v25 else A + ":915-1046")
            for f in pp:
                f["graph"] = gph
                f["cite"] = f["cite"].astype(str) + "; " + Cp
            parts += pp
            if not v25:
                # per chunk of 4 requests, two small launches the gather/combine path issues besides its kernels:
                # seq_lens[...] // compress_ratio (GPU tensor) and combine_topk_swa_indices' torch.full(-1) of
                # [chunk tokens, M]; M = N + window + max_num_batched_tokens (V21:A:991-1030; cache_utils.py:445-470)
                n4 = int(nch[0])
                Mw = math.ceil(int(cfg.get("max_model_len") or 8192) / r) + W + int(cfg["max_num_batched_tokens"])
                for _ in range(n4):
                    if r > 1:
                        parts.append(PIN.ew("seq_lens_floordiv_ratio", 4, 16, 16, V + A + ":991-999", cc=1, graph=gph))
                    tk = Pp / n4
                    parts.append(PIN.ew("combine_indices_full_-1", tk * (K_TOP + W), 0, tk * (K_TOP + W) * 4,
                                        V + "vllm/v1/attention/ops/deepseek_v4_ops/cache_utils.py:445-470 (torch.full; "
                                        "width top_k + window, guessed)", cc=0, guessed=1, graph=gph))
        L = _cat(parts, gph) if parts else None
        return ehost(L, gph, n_mla(Bp, Bd))
    ops["sparse_mla"] = (mla_key, mla)

    # ---------------- output projection: fused inverse-RoPE + fp8 group quant (Triton), DeepGEMM fp8_einsum
    # 'bhr,hdr->bhd' (sm90 recipe (1,128,128) -> sm90_fp8_bmm over the local groups), wo_b RowParallel fp8 block
    # (V25:vllm/models/deepseek_v4/nvidia/ops/o_proj.py:13-70; V21:deepseek_v4_attention.py:324-354)
    OP = V + ("vllm/models/deepseek_v4/nvidia/ops/o_proj.py:13-70" if v25 else A + ":324-354")

    def oproj(k):
        T, gph = k
        parts = [PIN.ew("fused_inv_rope_fp8_quant", T * Hl * D, T * Hl * D * 2, T * Hl * D + T * Gl * (hpg * D // 128) * 4,
                        OP, cc=6, graph=gph)]
        parts += [f.assign(guessed=1) for f in LS.gemm(R0, T, ol, hpg * D, True, gph, "dg_fp8_einsum_bhr_hdr_bhd",
                                                       OP + "; DG@" + ("a6b593d2" if v25 else "891d57b4") +
                                                       ":csrc/apis/einsum.hpp:146-232 (sm90_fp8_bmm; tile guessed)", batch=Gl)]
        parts.append(PIN.gemm(T, H, Gl * ol, "fp8_block", OP + " wo_b", gph))
        return ehost(_cat(parts, gph), gph, N_OPROJ)
    ops["o_proj"] = (T_, oproj)
    ops["ar_attn"] = (T_, lambda k: ehost(_ar(k[0], H, tp, k[1], V + (A + ":232-239" if v25 else A + ":1002-1009") + " wo_b reduce"),
                                          k[1], u["ar"]))

    # ---------------- mHC before the FFN
    ops["mhc_ffn"] = (T_, lambda k: ehost(_mhc_post_pre(k[0], H, hc, it, k[1], MHC + "; " + LAYER, v25), k[1], n_mhc(k[0])))

    # ---------------- MoE: GateLinear (bf16 weight, fp32 logits): dsv3_router_gemm for T <= 16 on Hopper
    # ((7168, 384) instantiated), else cuBLAS bf16->fp32 torch.mm (V25:vllm/model_executor/layers/fused_moe/router/
    # gate_linear.py:26-34,72-99,119-144; V21:gate_linear.py:92-117). Routing: fused topk_softplus_sqrt with
    # e_score_correction_bias (layers >= num_hash_layers) or the tid2eid hash table (first 3 layers), same kernel
    # (V25:fused_topk_bias_router.py:223-234,305-306; nvidia/model.py:563-582). Experts: DeepseekV4FP8Config ->
    # Mxfp4MoEMethod -> select_deepseek_v4_mxfp4_moe_backend: TRTLLM MXFP8 (SM100 only) and DeepGEMM MXFP4
    # (SM100/120 only) are unsupported on sm90 -> MARLIN, W4A16 bf16 activations (VLLM_MARLIN_INPUT_DTYPE unset)
    # (V25:vllm/models/deepseek_v4/quant_config.py:134-155; fused_moe/oracle/mxfp4.py:327-346,563-629;
    # experts/trtllm_mxfp4_moe.py:85-87; experts/deep_gemm_moe.py:423-428; experts/marlin_moe.py:56-381,555-591;
    # quantization/utils/marlin_utils.py:640-659. V21:vllm/model_executor/models/deepseek_v4.py:197-209;
    # oracle/mxfp4.py:253-270,467-...; marlin_moe.py:323-385). Shared expert (DeepseekV4MLP, fp8 block, SiluAndMul
    # with swiglu clamp) on the shared-experts aux stream when T <= 256 (V25:fused_moe/runner/shared_experts.py:89-109,
    # envs.py:1843-1845; V21 envs.py:1687-1689). One TP all-reduce of the combined output (runner/moe_runner.py:433-464).
    MOE = V + (M + ":511-752" if v25 else M + ":710-922")

    def moe(k):
        T, gph = k
        if T <= 16:
            r_ = _bf16(T, E, H, MOE + " dsv3_router_gemm (kernel not lowered: priced as bf16 GEMM, guessed)", gph)
            r_["guessed"] = 1
            r_["name"] = "dsv3_router_gemm"
        else:
            r_ = _bf16(T, E, H, MOE + " cuBLAS bf16->fp32 router GEMM", gph)
        mo = PIN._moe_frame(T, "vllm_compressedtensorsw4a4mxfp4moe_marlin_marlinexperts_situ_as_silu", "w4a16_mxfp4",
                            H, I, E, K6, tp, 1, gph, MOE + " (Marlin MXFP4 W4A16; router = fused topk_softplus_sqrt "
                            + ("hash table" if hashed else "with bias") + ")", guessed=1)
        s = 1 if T <= 256 else 0
        sh = [_st(PIN.gemm(T, 2 * Is_r, H, "fp8_block", V + M + (":81-138" if v25 else ":73-122") + " shared gate_up", gph), s),
              _st(PIN.ew("silu_and_mul_with_clamp", T * Is_r, T * 2 * Is_r * 2, T * Is_r * 2, V + M + " SiluAndMulWithClamp",
                         cc=6, sfu=1, graph=gph), s),
              _st(PIN.gemm(T, H, Is_r, "fp8_block", V + M + " shared down_proj (reduce_results False)", gph), s)]
        extra = []
        if not v25:
            # V21 Marlin routed activation with the swiglu clamp is torch-native, not one fused kernel: Marlin gets
            # gemm1_clamp_limit = swiglu_limit (V21:vllm/model_executor/layers/fused_moe/oracle/mxfp4.py:1438-1454)
            # and _fused_marlin_moe calls swiglu_limit_func (V21:fused_moe/experts/marlin_moe.py:160-165) =
            # clamp(gate), clamp(up), F.silu, mul, output.copy_ (V21:fused_moe/utils.py:393-406): 5 launches, the
            # lowering's one silu_and_mul stands for the silu, the other 4 are added. Then the runner scales the
            # routed output by routed_scaling_factor (2.5, in place) and adds the shared output
            # (V21:fused_moe/runner/moe_runner.py:348-365,660-683): 2 launches.
            Il = int(math.ceil(I / tp / 128) * 128)
            e = T * K6 * Il
            CL = V + "vllm/model_executor/layers/fused_moe/utils.py:393-406 (swiglu_limit_func)"
            extra = [PIN.ew("swiglu_clamp_gate", e, e * 2 * 2, e * 2, CL, cc=1, graph=gph),
                     PIN.ew("swiglu_clamp_up", e, e * 2 * 2, e * 2, CL, cc=2, graph=gph),
                     PIN.ew("swiglu_mul", e, e * 2 * 2, e * 2, CL, cc=1, graph=gph),
                     PIN.ew("swiglu_copy_out", e, e * 2, e * 2, CL, cc=0, graph=gph)]
            if float(c.get("routed_scaling_factor", 1.0)) != 1.0:
                extra.append(PIN.ew("routed_scale_mul_", T * H, T * H * 2, T * H * 2, V + "vllm/model_executor/layers/"
                                    "fused_moe/runner/moe_runner.py:358-365", cc=1, graph=gph))
            extra.append(PIN.ew("shared_plus_routed_add", T * H, T * H * 4, T * H * 2, V + "vllm/model_executor/layers/"
                                "fused_moe/runner/moe_runner.py:678-679", cc=1, graph=gph))
        return ehost(_cat([r_, mo] + extra + sh, gph), gph, n_moe(T))
    ops["moe"] = (T_, moe)
    ops["ar_mlp"] = (T_, lambda k: ehost(_ar(k[0], H, tp, k[1], V + "vllm/model_executor/layers/fused_moe/runner/moe_runner.py (final AR)"),
                                         k[1], u["ar"]))

    # ---------------- per-step ops, attached to the first layer kind (count 1)
    if first:
        MF = V + (M + ":1061-1130" if v25 else M + ":1383-1432,1553-1580")

        def step_dev(k):
            T, gph = k
            parts = [PIN.ew("hc_expand_repeat", T * hc * H, T * H * 2, T * hc * H * 2, MF + " (embedding .repeat to hc_mult)", cc=0, graph=gph),
                     launch.frame(R0, name="mhc_post_tilelang_final", grid=T, occ=8, u_cc=hc * H * (hc + 1) * 2,
                                  hbm_bytes=T * (2 * hc * H * 2 + H * 2), graph=gph, cite=MF + " (final mhc_post)"),
                     PIN.ew("mtp_hidden_buffer_copy", T * hc * H, T * hc * H * 2, T * hc * H * 2, MF + " (_mtp_hidden_buffer copy_)", cc=0, graph=gph),
                     launch.frame(R0, name="hc_head_fuse_tilelang", grid=T, occ=8, u_cc=hc * H * 4 + hc * hc * H * 2,
                                  hbm_bytes=T * (hc * H * 2 + H * 2) + hc * hc * H * 4, graph=gph, guessed=1,
                                  cite=MF + "; " + (V + "vllm/model_executor/kernels/mhc/tilelang.py:613-640; tilelang_kernels.py:715-760"
                                                    if v25 else V + "vllm/model_executor/layers/mhc.py:844-1030") + " (two-pass, grid T)")]
            # per eager step, the model forward around the layers (V21:M:1383-1432): DeepseekV4Model module,
            # VocabParallelEmbedding (module, masked lookup binds, its TP all-reduce), unsqueeze/repeat, final
            # hc_post custom op (+ body + tilelang), _mtp_hidden_buffer slice/copy_, hc_head (@torch.compile'd,
            # V21:M:1552-1580: Dynamo guard evaluation + call, guessed 10), final norm
            n = u["mod"] + (u["mod"] + 6 + u["ar"]) + 2 + (u["cop"] + 5 + u["tl"]) + 2 + 10 + u["norm"]
            return ehost(_cat(parts, gph), gph, n)
        ops["step_hc_stream_and_head"] = (T_, step_dev)

        def step_meta(k):
            """Attention metadata built eagerly per step before the forward (graph 0): SWA indices (decode/prefill),
            prefill metadata, C128A top-k metadata, DeepGEMM paged-MQA schedule metadata; FlashMLA in-kernel tile
            planner once per layer type (C4A, C128A) on the first decode layer of each type, inside the forward
            (V25:vllm/v1/attention/backends/mla/sparse_swa.py:391-631; vllm/models/deepseek_v4/sparse_mla.py:197-300;
            nvidia/flashmla.py:195-217; V21:vllm/v1/attention/backends/mla/sparse_swa.py, flashmla_sparse.py)."""
            Bd, Bp, Td, Tp, agph = k
            C = V + ("vllm/v1/attention/backends/mla/sparse_swa.py:391-631; vllm/models/deepseek_v4/sparse_mla.py:197-300"
                     if v25 else "vllm/v1/attention/backends/mla/sparse_swa.py; flashmla_sparse.py")
            parts = []
            if Td:
                parts.append(PIN.ew("compute_swa_indices_and_lens_decode", Td * W, Td * 16, Td * W * 4, C, cc=2, graph=0, guessed=1))
                parts.append(launch.frame(R0, name="paged_mqa_logits_schedule_metadata", grid=1, occ=1, u_cc=Bd * 20 + 1000,
                                          hbm_bytes=Bd * 8 + SMS * 8, dep=3, graph=0, guessed=1,
                                          cite=C + "; DG get_paged_mqa_logits_metadata"))
                for t_ in ("c4a", "c128a"):
                    parts.append(launch.frame(R0, name="flashmla_tile_planner_" + t_, grid=1, occ=1, u_cc=Bd * 20 + 1000,
                                              hbm_bytes=Bd * 16 + SMS * 32, dep=3, graph=agph, guessed=1,
                                              cite=V + (FM + ":195-217" if v25 else A + ":873-895") + "; FMLA@a6ec2ba7 get_mla_metadata"))
            if Tp:
                parts.append(PIN.ew("compute_swa_indices_and_lens_prefill", Tp * W, Tp * 16, Tp * W * 4, C, cc=2, graph=0, guessed=1))
                parts.append(launch.frame(R0, name="compute_prefill_metadata", grid=1, occ=1, u_cc=Bp * 50 + 500,
                                          hbm_bytes=Bp * 64, dep=2, graph=0, guessed=1, cite=C))
            parts.append(PIN.ew("build_c128a_topk_metadata", (Td + Tp) * 64, (Td + Tp) * 16, (Td + Tp) * 64 * 4, C + " (width guessed)",
                                cc=2, graph=0, guessed=1))
            return _cat(parts, 0)
        ops["step_attn_metadata"] = (lambda v: (v["Bd"], v["Bp"], int(v["Td"]), int(v["Pp"]), v["agraph"]), step_meta)
    return ops


ARCH_LAYERS = {ARCH: layers_deepseek_v4}

# v0.25.1 vs v0.21.0, as priced (each cited inline above):
#  1. mHC: V25 fuses attn_norm/ffn_norm into mhc_pre_big_fuse_with_norm; V21 runs separate RMSNorm launches.
#  2. C4 attention_impl streams: V25 3-way (indexer | MLA compressor | indexer compressor); V21 2-way, the MLA
#     compressor serial after wq_b+insert on the default stream and the indexer serial on aux0.
#  3. Q head padding: V25 inside the fused insert kernel; V21 a separate F.pad launch.
#  4. Decode top-k: V25 cooperative_topk for <= 32 rows (cluster 8/4), persistent_topk above; V21 persistent_topk.
#  5. Compressor store kernel: V25 CuTe-DSL (head 512) / Triton (head 128); V21 Triton (same priced bytes).
#  6. DeepGEMM ref (a6b593d2 vs 891d57b4) and FlashInfer (0.6.13 vs 0.6.8.post1): kernel configs not distinguished
#     (fp8-block GEMMs priced from the pin's nearest lowered collection, LIBREF_GAP guessed=1 at both).
#  Not priced here (outside the layer builder): the model runner (V21 V1 GPUModelRunner, VLLM_USE_V2_MODEL_RUNNER
#  default 0, V21:vllm/envs.py:1711-1713; V25 default None = auto, V25:vllm/envs.py:1867-1869) and its sampler and
#  host path; the pin recipe's head_ops/host_terms (MRV2 at the pin) are used for both tags.
GUESSED = """
- tilelang mHC kernels (mhc_fused, big_fuse sinkhorn, hc_head) per-CTA work; DeepGEMM tf32 prenorm mainloop
- compressor compress/store per-record work (graph bytes, grid = tokens)
- persistent_topk priced as per-row radix; dsv3_router_gemm priced as a bf16 GEMM
- fp8_einsum (sm90_fp8_bmm) tile; FlashMLA MODEL1 extra-cache decode structure (lower_sparse, guessed=1)
- V25 nested indexer/compressor stream overlap approximated as a separate stream
- per-step attention metadata kernels (shapes, widths)
- Marlin MoE: lowered in breadth/lower_moe.py (thread config + blocks_per_sm from determine_exec_config, mma.sync); regs guessed (PTX JIT, no sm90 SASS)
"""
