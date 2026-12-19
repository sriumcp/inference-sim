"""Kernel launches to compile, one group per (project, version). Each group calls the project's own launch function
(bundled from the exact commit) with stand-in tensors of the measured shapes, so the constexprs, num_warps,
num_stages and argument specialisation are the ones the code picks. Where a launch function needs a value the
GPU run read from the device (capability, platform, env knob), it is set in `overrides` with the reason.

Usage: python compile_jit.py <group> [<group> ...]
"""
import triton.language as tl

import harness as H
from harness import Bundler, Src, T, bf16, fp8e4m3, fp32, i32, i64, label, u8

COMMITS = {
    # vLLM 0.19 rows (legacy collector, vllm_marlin_int4_moe int4_wo) ran the v0.19.0 tag; torch 2.10.0
    # (requirements/cuda.txt) pins triton 3.6.0 (pytorch@v2.10.0:.ci/docker/triton_version.txt)
    "vllm-0.19": "2a69949bdadf0e8942b7a1619b229cb475beef20",
    # vLLM 0.25 rows ran dd10e03f95 (the v0.25.0 tag parent; audit/audit_dense.json, collector note)
    "vllm-0.25": "dd10e03f95f94edbea1975c67ace3a35ec9a8a40",
    # vLLM 0.30 rows ran image v0.30.0, vllm ced6857afa (= the v0.30.0 tag)
    "vllm-0.30": "ced6857afa0ea7b2e3f0846a62e1394e90f15607",
    # SGLang 0.5.14: image tag v0.5.14 (tag only) -> the tag commit
    "sglang-0.5.14": "49e384ce9d304648e9959666ecb8ce8cd98d0deb",
    # SGLang 0.5.21: image v0.5.21, source e00930c548 (= the v0.5.21 tag)
    "sglang-0.5.21": "e00930c5489053f26d86b179cee0d087f846acbb",
}

# H200 values the measured runs read from the device or environment.
VLLM_OVR = {
    "envs": Src("__kc__.Env(VLLM_BATCH_INVARIANT=False, VLLM_TRITON_USE_TD=None)"),
    "current_platform": Src("__kc__.Platform()"),
    "logger": Src("__kc__.Logger()"),
    "init_logger": Src("lambda *a, **k: __kc__.Logger()"),
    "set_triton_allocator": Src("lambda *a, **k: None"),
}
SGL_OVR = {
    "_is_cuda": True, "_is_hip": False, "_is_cpu": False, "_is_cpu_amx_available": False, "_use_aiter": False,
    "_is_gfx95": False, "_is_gfx1250": False, "_is_npu": False, "_is_musa": False,
    "CUDA_CAPABILITY": (9, 0),
    "is_batch_invariant_mode_enabled": Src("lambda: False"),
    "is_sm90_supported": Src("lambda *a, **k: True"),
    "is_sm100_supported": Src("lambda *a, **k: False"),
    "is_arch_support_pdl": Src("lambda *a, **k: True"),
    "get_global_server_args": Src("lambda: __kc__.Env(enable_deterministic_inference=False, "
                                  "enable_fused_moe_sum_all_reduce=False)"),
    "get_exec": Src("lambda: __kc__.Env(deterministic=__kc__.Env(enable_deterministic_inference=False))"),
    "padding_size": 0,
    "logger": Src("__kc__.Logger()"),
}

MINIMAX = dict(E=256, H=3072, I=1536, topk=8)  # MiniMax-M2.7 (catalog graph), tp1
MOE_M = (32, 256, 4096)  # small (BM16 / swap_ab in vLLM), decode (128-512), large (>=2048)


def _align_em(numel, E, bm, ver):
    # vllm@dd10e03f95/ced6857afa:vllm/model_executor/layers/fused_moe/moe_align_block_size.py:74-80
    if ver.startswith("vllm"):
        em = numel + E * (bm - 1)
        return min(numel * bm, em) if numel < E else em
    # sglang@v0.5.14:python/sglang/srt/layers/moe/moe_runner/triton_utils/moe_align_block_size.py:62-65
    return numel * bm if numel < E else numel + (E + 1) * (bm - 1)


def group_vllm_moe(ver):
    c = COMMITS[ver]
    b = Bundler("vllm", c, VLLM_OVR, follow=("vllm.model_executor.layers.fused_moe.utils",))
    m = b.load("vllm/model_executor/layers/fused_moe/fused_moe.py",
               ["invoke_fused_moe_triton_kernel", "get_default_config", "fused_moe_kernel"])
    E, Hd, I, k = (MINIMAX[x] for x in ("E", "H", "I", "topk"))
    for M in MOE_M:
        cfg = m.get_default_config(M, E, I, Hd, k, "fp8_w8a8", [128, 128])
        for gemm, (N, K, mul, tk, Mrows) in dict(w13=(2 * I, Hd, False, k, M), w2=(Hd, I, True, 1, M * k)).items():
            em = _align_em(M * k, E, cfg["BLOCK_SIZE_M"], ver)
            args = dict(
                A=T((Mrows, K), fp8e4m3), B=T((E, N, K), fp8e4m3), C=T((M, k, N), bf16),
                A_scale=T((Mrows, K // 128), fp32), B_scale=T((E, N // 128, K // 128), fp32),
                topk_weights=T((M, k), fp32), sorted_token_ids=T((em,), i32),
                expert_ids=T((-(-em // cfg["BLOCK_SIZE_M"]),), i32), num_tokens_post_padded=T((1,), i32),
                mul_routed_weight=mul, top_k=tk, config=dict(cfg), compute_type=tl.bfloat16,
                use_fp8_w8a8=True, use_int8_w8a8=False, use_int8_w8a16=False, use_int4_w4a16=False,
                per_channel_quant=False, block_shape=[128, 128], B_bias=None)
            with label(f"{ver}/fused_moe_fp8block/{gemm}/M{M}", family="moe_triton_fp8_block", engine=ver,
                       shape=dict(MINIMAX, M=M, gemm=gemm, N=N, K=K), config=cfg,
                       launch="vllm@%s:vllm/model_executor/layers/fused_moe/fused_moe.py "
                              "invoke_fused_moe_triton_kernel + get_default_config" % c[:10]):
                m.invoke_fused_moe_triton_kernel(**args)
    return b


def group_sglang_moe(ver, vllm_cfg_from=None):
    c = COMMITS[ver]
    if ver == "sglang-0.5.14":
        kpath = "python/sglang/srt/layers/moe/moe_runner/triton_utils/fused_moe_triton_kernels.py"
        cpath = "python/sglang/srt/layers/moe/moe_runner/triton_utils/fused_moe_triton_config.py"
    else:
        kpath = "python/sglang/kernels/ops/moe/fused_moe_triton_kernels.py"
        cpath = "python/sglang/srt/layers/moe/moe_runner/triton_utils/fused_moe_triton_config.py"
    ovr = dict(SGL_OVR)
    # block-fp8 activation quant runs inside invoke_fused_moe_kernel (a separate kernel); only its output
    # dtypes/shapes matter here: fp8 A, fp32 row-major (M, K/128) scales (column_major_scales=False default,
    # sglang@v0.5.14:python/sglang/srt/layers/quantization/fp8_kernel.py:514-524)
    ovr["sglang_per_token_group_quant_fp8"] = Src(
        "lambda A, bk, *a, **k: (__kc__.T(A.shape, __kc__.fp8e4m3), __kc__.T((A.shape[0], A.shape[1] // bk), __kc__.fp32))")
    b = Bundler("sglang", c, ovr, follow=())
    m = b.load(kpath, ["invoke_fused_moe_kernel", "fused_moe_kernel"])
    mc = b.load(cpath, ["get_default_config"])
    E, Hd, I, k = (MINIMAX[x] for x in ("E", "H", "I", "topk"))
    vm = None
    if vllm_cfg_from:
        vb = Bundler("vllm", COMMITS[vllm_cfg_from], VLLM_OVR, follow=("vllm.model_executor.layers.fused_moe.utils",))
        vm = vb.load("vllm/model_executor/layers/fused_moe/fused_moe.py", ["get_default_config"])
    for M in MOE_M:
        # the collector: get_moe_configs(E, I, ...) is None for this shape (no JSON), so get_default_config
        # (aisim@8ae6b6580:python/aisimulate/collector/sglang/collect_moe.py:1166-1181); one config for both GEMMs
        # through override_config, so down_config is None and down_moe_use_tma is False.
        cfgs = [("own", mc.get_default_config(M, E, 2 * I, Hd, k, "fp8_w8a8", False, [128, 128]))]
        if vm is not None:
            vc = vm.get_default_config(M, E, I, Hd, k, "fp8_w8a8", [128, 128])
            vc = {kk: vv for kk, vv in vc.items() if kk != "SPLIT_K"}
            if vc != cfgs[0][1]:
                cfgs.append(("vllmcfg", vc))
        for tag, cfg in cfgs:
            for gemm, (N, K, mul, tk, Mrows) in dict(w13=(2 * I, Hd, False, k, M), w2=(Hd, I, True, 1, M * k)).items():
                em = _align_em(M * k, E, cfg["BLOCK_SIZE_M"], ver)
                kw = dict(A=T((Mrows, K), bf16), B=T((E, N, K), fp8e4m3), bias=None, C=T((M * k, N), bf16),
                          A_scale=None, B_scale=T((E, N // 128, K // 128), fp32), B_zp=None,
                          topk_weights=T((M, k), fp32), topk_ids=T((M, k), i32), sorted_token_ids=T((em,), i32),
                          expert_ids=T((-(-em // cfg["BLOCK_SIZE_M"]),), i32), num_tokens_post_padded=T((1,), i32),
                          mul_routed_weight=mul, top_k=tk, config=dict(cfg), compute_type=tl.bfloat16,
                          use_fp8_w8a8=True, use_int8_w8a8=False, use_int8_w8a16=False, use_int4_w4a16=False,
                          per_channel_quant=False, block_shape=[128, 128], c_sorted=False, filter_expert=True)
                if gemm == "w2":
                    kw.update(a_use_tma=False, b_use_tma=False, fuse_sum_all_reduce=False, router_topk=k)
                with label(f"{ver}/fused_moe_fp8block/{gemm}/M{M}/{tag}", family="moe_triton_fp8_block", engine=ver,
                           shape=dict(MINIMAX, M=M, gemm=gemm, N=N, K=K), config=cfg, config_source=tag,
                           launch="sglang@%s:%s invoke_fused_moe_kernel + get_default_config" % (c[:10], kpath)):
                    m.invoke_fused_moe_kernel(**kw)
    return b


# Gemma-4 31B attention shapes (catalog graph): sliding layers hd256 (32 q / 16 kv heads), global hd512 (32 / 4).
ATTN = [dict(d=256, H=32, Hkv=16, W=1024), dict(d=256, H=32, Hkv=16, W=-1), dict(d=512, H=32, Hkv=4, W=-1)]


def group_sglang_attn(ver):
    c = COMMITS[ver]
    if ver == "sglang-0.5.14":
        path = "python/sglang/srt/layers/attention/triton_ops/extend_attention.py"
        follow = ("sglang.srt.layers.attention.triton_ops",)
    else:
        path = "python/sglang/kernels/ops/attention/extend_attention.py"
        follow = ("sglang.kernels.ops.attention",)
    ovr = dict(SGL_OVR)
    ovr["envs"] = Src("__kc__.Env()")
    b = Bundler("sglang", c, ovr, follow=follow)
    m = b.load(path, ["extend_attention_fwd", "_fwd_kernel"])
    bsz, isl, prefix = 1, 4096, 0
    for a in ATTN:
        for kvdt in (bf16, fp8e4m3):
            d, Hq, Hkv, W = a["d"], a["H"], a["Hkv"], a["W"]
            # q is bf16 unless the whole kernel is fp8 (collector quantizes q outside the timed region for fp8 KV)
            qdt = kvdt
            Tn = bsz * isl
            slots = 65536
            args = [T((Tn, Hq, d), qdt), T((Tn, Hkv, d), kvdt), T((Tn, Hkv, d), kvdt), T((Tn, Hq, d), bf16),
                    T((slots, Hkv, d), kvdt), T((slots, Hkv, d), kvdt), T((bsz + 1,), i32), T((bsz + 1,), i32),
                    T((max(prefix, 1),), i64), None, True, None, isl, 1.0, 1.0]
            kw = dict(sm_scale=d ** -0.5, logit_cap=0.0, sliding_window_size=(W - 1 if W > 0 else -1), sinks=None,
                      window_kv_offsets=(T((bsz,), i32) if W > 0 else None), xai_temperature_len=-1)
            nm = f"{ver}/extend_attention/hd{d}/{'fp8' if kvdt is fp8e4m3 else 'bf16'}/{'swa' if W > 0 else 'full'}"
            with label(nm, family="attention_triton_extend", engine=ver, shape=dict(a, isl=isl, kv=str(kvdt)),
                       launch="sglang@%s:%s extend_attention_fwd" % (c[:10], path)):
                m.extend_attention_fwd(*args, **kw)
    return b


GROUPS = {
    "vllm-0.25-moe": lambda: group_vllm_moe("vllm-0.25"),
    "vllm-0.30-moe": lambda: group_vllm_moe("vllm-0.30"),
    "sglang-0.5.14-moe": lambda: group_sglang_moe("sglang-0.5.14", vllm_cfg_from="vllm-0.25"),
    "sglang-0.5.21-moe": lambda: group_sglang_moe("sglang-0.5.21", vllm_cfg_from="vllm-0.30"),
    "sglang-0.5.14-attn": lambda: group_sglang_attn("sglang-0.5.14"),
    "sglang-0.5.21-attn": lambda: group_sglang_attn("sglang-0.5.21"),
}


# ----------------------------------------------------------------------------------------------- linear attention
COMMITS["vllm-0.24"] = "ee0da84ab9e04ac7610e28580af62c365e898389"  # image v0.24.0, vllm ee0da84ab9 (= tag)
COMMITS["trtllm-1.3.0rc29"] = "c76f4a856447820aa1f994b053da7580d69b657d"  # image 1.3.0rc29, TRT-LLM c76f4a8564

FLA_OVR = {
    "torch": Src("__kc__.TorchShim()"),
    "is_nvidia_hopper": True, "is_nvidia": True, "is_amd": False, "is_intel": False, "is_intel_alchemist": False,
    "device": "cuda", "device_platform": "nvidia", "use_cuda_graph": False,
    "check_shared_mem": Src("lambda *a, **k: True"),  # H200: 227 KB opt-in smem per block
    "input_guard": Src("lambda f: f"), "contiguous": Src("lambda f: f"), "tensor_cache": Src("lambda f: f"),
    "autotune_cache_kwargs": {}, "SUPPRESS_LEVEL": 0,
    # chunk metadata built on the host from cu_seqlens values; the stand-in carries the sequence lengths
    "prepare_chunk_indices": Src("lambda cu, bt, *a, **k: __kc__.T((sum(-(-l // bt) for l in cu.kc_lens), 2), cu.dtype)"),
    "prepare_chunk_offsets": Src("lambda cu, bt, *a, **k: __kc__.T((len(cu.kc_lens) + 1,), cu.dtype)"),
}
GDN = dict(Hk=16, Hv=32, D=128)  # Qwen3.5 / Qwen3-Next GDN layer, tp1 (catalog graph)


def _cu(lens):
    t = T((len(lens) + 1,), i32)
    t.kc_lens = list(lens)
    return t


def group_sglang_gdn(ver):
    c = COMMITS[ver]
    ovr = dict(SGL_OVR, **FLA_OVR)
    b = Bundler("sglang", c, ovr, follow=("sglang.srt.layers.attention.fla",))
    base = "python/sglang/srt/layers/attention/fla/"
    chunk = b.load(base + "chunk.py", ["chunk_gated_delta_rule_fwd"])
    l2 = b.load(base + "l2norm.py", ["l2norm_fwd"])
    Hk, Hv, D = GDN["Hk"], GDN["Hv"], GDN["D"]
    lens = [2048, 2048, 2048, 2048]
    Tn = sum(lens)
    q, k = T((1, Tn, Hk, D), bf16), T((1, Tn, Hk, D), bf16)
    v = T((1, Tn, Hv, D), bf16)
    meta = dict(family="gdn_fla_chunk", engine=ver, shape=dict(GDN, lens=lens),
                launch="sglang@%s:%schunk.py chunk_gated_delta_rule_fwd (+ l2norm_fwd q,k)" % (c[:10], base))
    with label(f"{ver}/gdn/l2norm", **meta):
        l2.l2norm_fwd(q)
    with label(f"{ver}/gdn/chain", **meta):
        chunk.chunk_gated_delta_rule_fwd(q=q, k=k, v=v, g=T((1, Tn, Hv), fp32), beta=T((1, Tn, Hv), bf16),
                                         scale=D ** -0.5, initial_state=T((64, Hv, D, D), fp32),
                                         initial_state_indices=T((len(lens),), i32), cu_seqlens=_cu(lens))
    return b


def group_vllm_gdn(ver):
    c = COMMITS[ver]
    ovr = dict(VLLM_OVR, **FLA_OVR)
    b = Bundler("vllm", c, ovr, follow=("vllm.model_executor.layers.fla.ops", "vllm.model_executor.layers.mamba.ops",
                                         "vllm.v1.attention.backends.utils"))
    fr = b.load("vllm/model_executor/layers/fla/ops/fused_recurrent.py",
                ["fused_recurrent_gated_delta_rule_packed_decode"])
    cc = b.load("vllm/model_executor/layers/mamba/ops/causal_conv1d.py", ["causal_conv1d_fn", "causal_conv1d_update"])
    Hk, Hv, D = GDN["Hk"], GDN["Hv"], GDN["D"]
    dim, W = (2 * Hk + Hv) * D, 4
    for B in (32, 256):
        with label(f"{ver}/gdn/packed_decode/B{B}", family="gdn_recurrent_decode", engine=ver, shape=dict(GDN, B=B),
                   launch="vllm@%s:vllm/model_executor/layers/fla/ops/fused_recurrent.py "
                          "fused_recurrent_gated_delta_rule_packed_decode" % c[:10]):
            fr.fused_recurrent_gated_delta_rule_packed_decode(
                mixed_qkv=T((B, dim), bf16), a=T((B, Hv), bf16), b=T((B, Hv), bf16), A_log=T((Hv,), fp32),
                dt_bias=T((Hv,), fp32), scale=D ** -0.5, initial_state=T((B + 1, Hv, D, D), fp32),
                out=T((B, 1, Hv, D), bf16), ssm_state_indices=T((B,), i32), use_qk_l2norm_in_kernel=True)
        # conv state cache: (lines, width-1, dim) storage viewed as (lines, dim, width-1)
        cs = T((B + 1, dim, W - 1), bf16, strides=((W - 1) * dim, 1, dim))
        with label(f"{ver}/gdn/conv1d_update/B{B}", family="gdn_conv1d_update", engine=ver, shape=dict(dim=dim, W=W, B=B),
                   launch="vllm@%s:vllm/model_executor/layers/mamba/ops/causal_conv1d.py causal_conv1d_update" % c[:10]):
            cc.causal_conv1d_update(T((B, dim), bf16), cs, T((dim, W), bf16), bias=None, activation="silu",
                                    conv_state_indices=T((B,), i32))
    lens = [2048, 2048, 2048, 2048]
    Tn = sum(lens)
    md = H.Env(nums_dict={8: dict(tot=Tn // 8)}, batch_ptr=T((1024,), i32), token_chunk_offset_ptr=T((1024,), i32))
    with label(f"{ver}/gdn/conv1d_fwd", family="gdn_conv1d_fwd", engine=ver, shape=dict(dim=dim, W=W, lens=lens),
               launch="vllm@%s:vllm/model_executor/layers/mamba/ops/causal_conv1d.py causal_conv1d_fn" % c[:10]):
        cc.causal_conv1d_fn(T((dim, Tn), bf16, strides=(1, dim)), T((dim, W), bf16), None,
                            T((64, dim, W - 1), bf16, strides=((W - 1) * dim, 1, dim)), _cu(lens),
                            cache_indices=T((len(lens),), i32), has_initial_state=T((len(lens),), H.boolean),
                            activation="silu", metadata=md)
    return b


MAMBA2 = dict(nheads=128, headdim=64, dstate=128, ngroups=8, chunk_size=128)  # Nemotron-H class mixer


def group_trt_mamba(ver):
    c = COMMITS[ver]
    ovr = {"torch": Src("__kc__.TorchShim()")}
    b = Bundler("trtllm", c, ovr, follow=("tensorrt_llm._torch.modules.mamba",))
    base = "tensorrt_llm/_torch/modules/mamba/"
    cs = b.load(base + "ssd_chunk_state.py", ["_chunk_cumsum_fwd", "_chunk_state_fwd"])
    sp = b.load(base + "ssd_state_passing.py", ["_state_passing_fwd"])
    bm = b.load(base + "ssd_bmm.py", ["_bmm_chunk_fwd"])
    sc = b.load(base + "ssd_chunk_scan.py", ["_chunk_scan_fwd"])
    h, p, n, g, Q = (MAMBA2[x] for x in ("nheads", "headdim", "dstate", "ngroups", "chunk_size"))
    L = 8192
    nc = L // Q
    x, dt = T((1, L, h, p), bf16), T((1, L, h), bf16)
    Bm, Cm = T((1, L, g, n), bf16), T((1, L, g, n), bf16)
    seq_idx = T((1, L), i32)
    meta = dict(family="mamba2_ssd", engine=ver, shape=dict(MAMBA2, L=L),
                launch="TensorRT-LLM@%s:%sssd_combined.py _mamba_chunk_scan_combined_fwd (each stage's host fn)" % (c[:10], base))
    with label(f"{ver}/mamba2/chunk_cumsum", **meta):
        cs._chunk_cumsum_fwd(dt, T((h,), fp32), Q, dt_bias=T((h,), fp32), dt_softplus=True, dt_limit=(0.0, float("inf")))
    dA, dtc = T((1, h, nc, Q), fp32), T((1, h, nc, Q), fp32)
    with label(f"{ver}/mamba2/chunk_state", **meta):
        cs._chunk_state_fwd(Bm, x, dtc, dA, seq_idx=seq_idx, states_in_fp32=True)
    with label(f"{ver}/mamba2/state_passing", **meta):
        sp._state_passing_fwd(T((1, nc, h, p * n), fp32), dA, initial_states=None, seq_idx=seq_idx, chunk_size=Q,
                              out_dtype=bf16, is_cont_batched=True, chunk_offsets=T((nc,), i32))
    with label(f"{ver}/mamba2/bmm_chunk", **meta):
        bm._bmm_chunk_fwd(Cm, Bm, Q, seq_idx=seq_idx, output_dtype=fp32)
    with label(f"{ver}/mamba2/chunk_scan", **meta):
        sc._chunk_scan_fwd(T((1, nc, g, Q, Q), fp32), x, dtc, dA, Cm, T((1, nc, h, p, n), bf16), D=T((h,), fp32),
                           z=None, seq_idx=seq_idx, chunk_indices=T((nc,), i32), chunk_offsets=T((nc,), i32),
                           initial_states=None, out=T((1, L, h, p), bf16))
    return b


GROUPS.update({
    "sglang-0.5.14-gdn": lambda: group_sglang_gdn("sglang-0.5.14"),
    "vllm-0.24-gdn": lambda: group_vllm_gdn("vllm-0.24"),
    "trtllm-1.3.0rc29-mamba": lambda: group_trt_mamba("trtllm-1.3.0rc29"),
})


# ----------------------------------------------------------------------------------------------- MiniMax sparse (MSA)
def group_sglang_msa(ver):
    """flash_prefill_with_topk_index as the H200 collector runs it: not gfx95, so the else branch
    _flash_attn_fwd_with_block_score_kernel (DISABLE_INDEX_VALUE, all autotune configs; BLOCK_SIZE_K 64 ones fail the
    static_assert BLOCK_SIZE_K >= block_size=128) and the _topk_index_kernel. Geometry: lower_sparse.py _geom_msa
    (tp1: 4 index heads, index dim 128, block 128, topk 16, init 0, local 1)."""
    c = COMMITS[ver]
    ovr = dict(SGL_OVR)
    ovr.update({"torch": Src("__kc__.TorchShim()"), "is_gfx95_supported": Src("lambda *a, **k: False")})
    b = Bundler("sglang", c, ovr, follow=("sglang.kernels.ops.attention.minimax_sparse",))
    path = "python/sglang/kernels/ops/attention/minimax_sparse/prefill/flash_with_topk_idx.py"
    m = b.load(path, ["flash_prefill_with_topk_index"])
    nidx, kh, D, bq, bk = 4, 1, 128, 64, 128
    for isl in (8192,):
        bs, slots = 1, 65536
        Tn = bs * isl
        nqb = -(-isl // bq)
        for kvdt in (bf16, fp8e4m3):
            nm = f"{ver}/msa/prefill_score/isl{isl}/{'fp8' if kvdt is fp8e4m3 else 'bf16'}"
            with label(nm, family="msa_index_score", engine=ver, shape=dict(nidx=nidx, kh=kh, d=D, isl=isl, bs=bs,
                                                                             kv=str(kvdt)),
                       launch="sglang@%s:%s flash_prefill_with_topk_index" % (c[:10], path)):
                m.flash_prefill_with_topk_index(
                    T((Tn, nidx, D), bf16), T((slots, kh, D), kvdt), None, None,
                    T((8, 131072), i32), T((bs,), i32), T((bs + 1,), i32), T((bs,), i32), T((bs,), i32),
                    isl, isl, bq, bk, 16, init_blocks=0, local_blocks=1, disable_index_value=True,
                    cu_seqblocks_q=T((bs + 1,), i32), max_seqblock_q=nqb, all_seqblock_q=nqb * bs)
    return b


GROUPS.update({"sglang-0.5.21-msa": lambda: group_sglang_msa("sglang-0.5.21")})


# ----------------------------------------------------------------------------------------------- Triton decode attention
def group_sglang_decode(ver):
    """_decode_att_m_fwd (MHA stage 1, kv_group_num 1): BLOCK_N 64, 4 warps, 2 stages, BLOCK_DMODEL = BLOCK_DV = 512
    (Gemma-4 hd512 rows with g = 1; head counts are runtime values, kv_group_num 1 is the constexpr)."""
    c = COMMITS[ver]
    if ver == "sglang-0.5.14":
        path = "python/sglang/srt/layers/attention/triton_ops/decode_attention.py"
        follow = ()
    else:
        path = "python/sglang/kernels/ops/attention/decode_attention.py"
        follow = ("sglang.kernels.ops.attention",)
    ovr = dict(SGL_OVR)
    ovr.update({"envs": Src("__kc__.Env()"), "torch": Src("__kc__.TorchShim()"),
                "is_gfx95_supported": Src("lambda *a, **k: False"), "is_gfx1250_supported": Src("lambda *a, **k: False"),
                "get_device_core_count": Src("lambda *a, **k: 132")})
    b = Bundler("sglang", c, ovr, follow=follow)
    m = b.load(path, ["_decode_att_m_fwd"])
    B, H, d, S, slots = 8, 4, 512, 8, 65536
    for kvdt in (bf16, fp8e4m3):
        nm = f"{ver}/decode_stage1/hd{d}/g1/{'fp8' if kvdt is fp8e4m3 else 'bf16'}"
        with label(nm, family="attention_triton_decode", engine=ver, shape=dict(B=B, H=H, Hkv=H, d=d, splits=S, kv=str(kvdt)),
                   launch="sglang@%s:%s _decode_att_m_fwd" % (c[:10], path)):
            m._decode_att_m_fwd(T((B, H, d), bf16), T((slots, H, d), kvdt), T((slots, H, d), kvdt),
                                T((B, H, S, d), fp32), T((B, H, S), fp32), T((B + 1,), i32), T((B * 4096,), i64),
                                T((B,), i32), S, d ** -0.5, 0.0)
    return b


GROUPS.update({"sglang-0.5.14-decode": lambda: group_sglang_decode("sglang-0.5.14"),
               "sglang-0.5.21-decode": lambda: group_sglang_decode("sglang-0.5.21")})


# ----------------------------------------------------------------------------------------------- fused_moe config sweep
# Every distinct (BLOCK_SIZE_M, BLOCK_SIZE_N, BLOCK_SIZE_K, num_warps, num_stages) the fp8 block-quant breadth rows select:
# the tuned H200 JSONs at the collected (E, N) (vllm/model_executor/layers/fused_moe/configs/E=..,N=..,device_name=
# NVIDIA_H200,dtype=fp8_w8a8,block_shape=[128,128].json; sglang .../configs/triton_*/...) and get_default_config,
# including vLLM >= 0.29's refined g x g block (BLOCK_SIZE_N = BLOCK_SIZE_K = g). Block sizes, warps and stages are
# constexprs / launch options; N, K and the strides are runtime ints (16-divisibility specialised), so registers,
# smem and the k-loop depend on the config, not the shape: each config is compiled once at the MiniMax tensors.
# vLLM's launch clamps BLOCK_SIZE_K to min(block_shape) itself (vllm@dd10e03f95:fused_moe.py:805).
VLLM_SWEEP = [(8, 32, 128, 4, 4), (8, 32, 128, 4, 5), (8, 64, 128, 4, 3), (8, 64, 128, 4, 4), (8, 64, 128, 4, 5),
              (16, 64, 128, 4, 3), (16, 64, 128, 4, 4), (16, 64, 128, 4, 5), (16, 128, 128, 4, 2), (16, 128, 128, 4, 4),
              (16, 128, 128, 4, 5), (16, 128, 128, 8, 3), (16, 128, 128, 8, 4), (32, 128, 128, 4, 3),
              (64, 64, 128, 4, 3), (64, 128, 128, 4, 2), (64, 128, 128, 4, 4), (64, 256, 128, 8, 3),
              (16, 64, 64, 4, 3), (64, 64, 64, 4, 3), (16, 32, 32, 4, 3), (64, 32, 32, 4, 3)]
SGL_SWEEP = [(16, 64, 128, 4, 2), (16, 64, 128, 4, 3), (16, 64, 128, 4, 4), (16, 64, 128, 4, 5), (16, 128, 64, 4, 3),
             (16, 128, 128, 4, 2), (16, 128, 128, 4, 3), (16, 128, 128, 4, 4), (16, 128, 128, 4, 5), (16, 256, 64, 4, 2),
             (16, 256, 64, 4, 3), (16, 256, 128, 4, 2), (32, 64, 128, 4, 3), (32, 128, 64, 4, 3), (32, 128, 128, 4, 3),
             (64, 32, 128, 4, 3), (64, 64, 128, 4, 2), (64, 64, 128, 4, 3), (64, 64, 128, 4, 4), (64, 128, 128, 4, 2),
             (64, 128, 128, 4, 4), (128, 64, 128, 4, 4)]


def group_vllm_moe_sweep(ver):
    c = COMMITS[ver]
    b = Bundler("vllm", c, VLLM_OVR, follow=("vllm.model_executor.layers.fused_moe.utils",))
    m = b.load("vllm/model_executor/layers/fused_moe/fused_moe.py",
               ["invoke_fused_moe_triton_kernel", "get_default_config", "fused_moe_kernel"])
    E, Hd, I, k = (MINIMAX[x] for x in ("E", "H", "I", "topk"))
    M = 256
    base = m.get_default_config(M, E, I, Hd, k, "fp8_w8a8", [128, 128])
    for bm, bn, bk, w, st in VLLM_SWEEP:
        cfg = dict(base, BLOCK_SIZE_M=bm, BLOCK_SIZE_N=bn, BLOCK_SIZE_K=bk, num_warps=w, num_stages=st)
        g = min(bk, 128)  # the refined g x g block (bk < 128) carries block_shape [g, g]
        for gemm, (N, K, mul, tk, Mrows) in dict(w13=(2 * I, Hd, False, k, M), w2=(Hd, I, True, 1, M * k)).items():
            em = _align_em(M * k, E, bm, ver)
            args = dict(
                A=T((Mrows, K), fp8e4m3), B=T((E, N, K), fp8e4m3), C=T((M, k, N), bf16),
                A_scale=T((Mrows, K // g), fp32), B_scale=T((E, N // g, K // g), fp32),
                topk_weights=T((M, k), fp32), sorted_token_ids=T((em,), i32),
                expert_ids=T((-(-em // bm),), i32), num_tokens_post_padded=T((1,), i32),
                mul_routed_weight=mul, top_k=tk, config=dict(cfg), compute_type=tl.bfloat16,
                use_fp8_w8a8=True, use_int8_w8a8=False, use_int8_w8a16=False, use_int4_w4a16=False,
                per_channel_quant=False, block_shape=[g, g], B_bias=None)
            with label(f"{ver}/fused_moe_fp8block_sweep/{gemm}/BM{bm}_BN{bn}_BK{bk}_w{w}_s{st}", family="moe_triton_fp8_block",
                       engine=ver, shape=dict(MINIMAX, M=M, gemm=gemm, N=N, K=K, group=g), config=cfg, config_source="sweep",
                       launch="vllm@%s:vllm/model_executor/layers/fused_moe/fused_moe.py "
                              "invoke_fused_moe_triton_kernel (config sweep)" % c[:10]):
                m.invoke_fused_moe_triton_kernel(**args)
    return b


def group_sglang_moe_sweep(ver):
    c = COMMITS[ver]
    if ver == "sglang-0.5.14":
        kpath = "python/sglang/srt/layers/moe/moe_runner/triton_utils/fused_moe_triton_kernels.py"
    else:
        kpath = "python/sglang/kernels/ops/moe/fused_moe_triton_kernels.py"
    ovr = dict(SGL_OVR)
    ovr["sglang_per_token_group_quant_fp8"] = Src(
        "lambda A, bk, *a, **k: (__kc__.T(A.shape, __kc__.fp8e4m3), __kc__.T((A.shape[0], A.shape[1] // bk), __kc__.fp32))")
    b = Bundler("sglang", c, ovr, follow=())
    m = b.load(kpath, ["invoke_fused_moe_kernel", "fused_moe_kernel"])
    E, Hd, I, k = (MINIMAX[x] for x in ("E", "H", "I", "topk"))
    M = 256
    for bm, bn, bk, w, st in SGL_SWEEP:
        cfg = dict(BLOCK_SIZE_M=bm, BLOCK_SIZE_N=bn, BLOCK_SIZE_K=bk, GROUP_SIZE_M=32, num_warps=w, num_stages=st)
        for gemm, (N, K, mul, tk, Mrows) in dict(w13=(2 * I, Hd, False, k, M), w2=(Hd, I, True, 1, M * k)).items():
            em = _align_em(M * k, E, bm, ver)
            kw = dict(A=T((Mrows, K), bf16), B=T((E, N, K), fp8e4m3), bias=None, C=T((M * k, N), bf16),
                      A_scale=None, B_scale=T((E, N // 128, K // 128), fp32), B_zp=None,
                      topk_weights=T((M, k), fp32), topk_ids=T((M, k), i32), sorted_token_ids=T((em,), i32),
                      expert_ids=T((-(-em // bm),), i32), num_tokens_post_padded=T((1,), i32),
                      mul_routed_weight=mul, top_k=tk, config=dict(cfg), compute_type=tl.bfloat16,
                      use_fp8_w8a8=True, use_int8_w8a8=False, use_int8_w8a16=False, use_int4_w4a16=False,
                      per_channel_quant=False, block_shape=[128, 128], c_sorted=False, filter_expert=True)
            if gemm == "w2":
                kw.update(a_use_tma=False, b_use_tma=False, fuse_sum_all_reduce=False, router_topk=k)
            with label(f"{ver}/fused_moe_fp8block_sweep/{gemm}/BM{bm}_BN{bn}_BK{bk}_w{w}_s{st}", family="moe_triton_fp8_block",
                       engine=ver, shape=dict(MINIMAX, M=M, gemm=gemm, N=N, K=K), config=cfg, config_source="sweep",
                       launch="sglang@%s:%s invoke_fused_moe_kernel (config sweep)" % (c[:10], kpath)):
                m.invoke_fused_moe_kernel(**kw)
    return b


GROUPS.update({"vllm-0.25-moe-sweep": lambda: group_vllm_moe_sweep("vllm-0.25"),
               "vllm-0.30-moe-sweep": lambda: group_vllm_moe_sweep("vllm-0.30"),
               "sglang-0.5.14-moe-sweep": lambda: group_sglang_moe_sweep("sglang-0.5.14"),
               "sglang-0.5.21-moe-sweep": lambda: group_sglang_moe_sweep("sglang-0.5.21")})


def group_vllm_wna16(ver):
    """fused_moe_kernel_gptq_awq through vLLM 0.19's own invoke_fused_moe_wna16_triton_kernel + get_default_config, int4
    w4a16 symmetric (zp None), group 128, the legacy collector's weights (src-aic@ed15900c6:collector/vllm/
    collect_moe_v2.py:223-262: packed uint8 (E, N, K//2), bf16 scales (E, N, K//128)). M chosen so that
    should_moe_wna16_use_cuda is False (M * topk / E > 6) for the Triton path, plus bs=1 configs (BN 32 / BK 64)."""
    c = COMMITS[ver]
    b = Bundler("vllm", c, VLLM_OVR, follow=("vllm.model_executor.layers.fused_moe.utils",))
    m = b.load("vllm/model_executor/layers/fused_moe/fused_moe.py",
               ["invoke_fused_moe_wna16_triton_kernel", "get_default_config", "fused_moe_kernel_gptq_awq"])
    E0, Hd, I, k = (MINIMAX[x] for x in ("E", "H", "I", "topk"))
    # E 8 = the M2.7 shape at ep 32 (8 local experts): the Triton path at M 16 / 32 (BLOCK_SIZE_M 16 / 32)
    for M, E in ((256, E0), (1024, E0), (4096, E0), (16, 8), (32, 8)):
        cfg = m.get_default_config(M, E, I, Hd, k, "int4_w4a16", [0, 128])
        for gemm, (N, K, mul, tk, Mrows) in dict(w13=(2 * I, Hd, False, k, M), w2=(Hd, I, True, 1, M * k)).items():
            em = _align_em(M * k, E, cfg["BLOCK_SIZE_M"], ver)
            args = dict(A=T((Mrows, K), bf16), B=T((E, N, K // 2), u8), C=T((M, k, N), bf16),
                        B_scale=T((E, N, K // 128), bf16), B_zp=None, topk_weights=T((M, k), fp32),
                        sorted_token_ids=T((em,), i32), expert_ids=T((-(-em // cfg["BLOCK_SIZE_M"]),), i32),
                        num_tokens_post_padded=T((1,), i32), mul_routed_weight=mul, top_k=tk, config=dict(cfg),
                        compute_type=tl.bfloat16, use_int8_w8a16=False, use_int4_w4a16=True, block_shape=[0, 128])
            with label(f"{ver}/fused_moe_gptq_awq_int4/{gemm}/M{M}_E{E}", family="moe_triton_wna16", engine=ver,
                       shape=dict(MINIMAX, E=E, M=M, gemm=gemm, N=N, K=K), config=cfg,
                       launch="vllm@%s:vllm/model_executor/layers/fused_moe/fused_moe.py "
                              "invoke_fused_moe_wna16_triton_kernel + get_default_config" % c[:10]):
                m.invoke_fused_moe_wna16_triton_kernel(**args)
    return b


GROUPS.update({"vllm-0.19-wna16": lambda: group_vllm_wna16("vllm-0.19")})
