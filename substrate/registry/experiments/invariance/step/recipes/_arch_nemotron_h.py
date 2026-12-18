"""Plugin: NemotronH (NemotronHForCausalLM: Nemotron-3 Super 120B-A12B FP8) at the vLLM pin
(vllm@3b3ffc977c2a, code analysis 2026-12-18). PIN = the pin recipe module (injected by _load_plugins).

Model facts (HF config.json of nvidia/NVIDIA-Nemotron-3-Super-120B-A12B-FP8 @744b1880a379, sha256 ff5d6d64...
= the catalog's derived_from hash): hybrid_override_pattern 'MEMEMEM*E...' (88 layers: 40 Mamba-2 'M', 40 latent
MoE 'E', 8 attention '*'); mamba 128 heads x head_dim 64, ssm_state 128, n_groups 8, conv_kernel 4, chunk_size 128,
mamba_ssm_cache_dtype float32; attention 32 q / 2 kv heads, head_dim 128, no RoPE; MoE 512 experts top-22,
moe_latent_size 1024, moe_intermediate 2688, relu2 non-gated, shared expert 5376 relu2; mtp_hybrid_override_pattern
'*E', num_nextn_predict_layers 1. quantization_config: modelopt FP8, static per-tensor activations
(input_activations.dynamic false), kv_cache_scheme fp8; ignore: every conv1d, fc1/fc2_latent_proj, the attention
layers whole, lm_head, mtp*.

Serve: TP8, enable_expert_parallel (EP8, DP1: no all2all; each rank runs its 64 local experts on all tokens and
the TP all-reduce outside the MoE sums them, V:vllm/model_executor/layers/fused_moe/config.py:1093-1096 as in the
pin's MiniMax note), max_model_len 32768, MTP k=5, prefix caching on (default, V:vllm/config/cache.py:271).

Every choice cites V:<path>:<lines> (V = vllm@3b3ffc977c2a:); guessed ones carry guessed=1.
"""
from __future__ import annotations

import math

import numpy as np
import pandas as pd

import launch  # noqa: E402  (sys.path set by the pin recipe)
import lower_linear as LL  # noqa: E402

PIN = globals()["PIN"]
V = PIN.V
R0 = PIN.R0
SMS = PIN.SMS
ARCH = "NemotronHForCausalLM"
NH = "vllm/model_executor/models/nemotron_h.py"
MTP = "vllm/model_executor/models/nemotron_h_mtp.py"
MX = "vllm/model_executor/layers/mamba/mamba_mixer2.py"
OPS = "vllm/model_executor/layers/mamba/ops/"

# HF config fields the catalog graph does not carry (config.json @744b1880a379, sha256 ff5d6d643b28)
MAMBA_HEAD_DIM = 64
CHUNK = 128
SSU_CFG_H200_FP32 = {   # V:vllm/model_executor/layers/mamba/ops/configs/selective_state_update/
    # headdim=64,dstate=128,device_name=NVIDIA_H200,cache_dtype=float32.json: effective_batch -> (BLOCK_SIZE_M, num_warps)
    8: (8, 4), 16: (4, 1), 32: (4, 1), 64: (4, 1), 128: (4, 1), 256: (4, 1), 512: (4, 1), 1024: (4, 1), 2048: (4, 1),
    4096: (4, 1), 8192: (4, 1), 12288: (8, 1), 16384: (8, 1), 24576: (8, 1), 32768: (4, 1), 49152: (4, 1),
    65536: (8, 2), 98304: (4, 1), 131072: (32, 4), 196608: (16, 1), 262144: (16, 1)}

SELFTEST_MODELS = {
    "nemotron-3-super-120b-a12b-fp8": {"tp": 8, "enable_expert_parallel": True, "max_model_len": 32768,
                                       "speculative_config": {"method": "mtp", "num_speculative_tokens": 5}},
}
# huggingface.co/nvidia/NVIDIA-Nemotron-3-Super-120B-A12B-FP8/resolve/744b1880a379/generation_config.json (== main),
# read 2026-12-18: do_sample true, temperature 1.0, top_p 0.95 -> top-p sampler path
GEN_CONFIG = {ARCH: ({"temperature": 1.0, "top_p": 0.95},
                     "nvidia/NVIDIA-Nemotron-3-Super-120B-A12B-FP8@744b1880a379 27d520b2df55")}
STAGED = {ARCH}
# not breakable: NemotronHModel is @support_torch_compile (V:NH:559-566), inductor O2; hybrid -> FULL_AND_PIECEWISE
# (V:vllm/model_executor/models/config.py:1196-1210,1341-1368); mamba_mixer2 is a piecewise splitting op
# (V:vllm/config/compilation.py:971-975,1357-1386). Default capture rule applies (Mamba2 backend UNIFORM_BATCH,
# decode_cudagraph_max_bs = min(max_num_seqs, max capture), V:vllm/v1/attention/backends/mamba_attn.py:97-98,135-140).
BREAKABLE = set()
CAPTURE_OVERRIDE = {}


# ============================================================================ helpers
def gemm_fp8t(M, N, K, cite, graph):
    """ModelOpt FP8 per-tensor linear (static input scale): CutlassFP8ScaledMMLinearKernel on sm90 (FlashInfer
    per-tensor kernel needs cc >= 100) (V:vllm/model_executor/kernels/linear/__init__.py:491-500;
    scaled_mm/flashinfer.py:36-57). Lowered at the nearest ref (vllm/0.31.0 CUTLASS configs, LIBREF_GAP); the
    lowering's per-token Inductor act quant stands in for the static per-tensor quant (guessed)."""
    M = int(max(M, 1))
    d = pd.DataFrame({"m": [M], "n": [int(N)], "k": [int(K)], "gemm_dtype": "fp8",
                      "kernel_source": "CutlassFP8ScaledMMLinearKernel", "collection": PIN.GEMM_COLL, "fw": "vllm",
                      "version": "0.31.0"})
    L = PIN.LG.gemm(d)
    L["guessed"] = np.maximum(L["guessed"], PIN.LIBREF_GAP)
    L.loc[L["name"] == "act_quant", "guessed"] = 1
    L["cite"] = L["cite"].astype(str) + "; " + cite
    L["graph"] = graph
    return L


def _ssu_cfg(eff):
    k = min(SSU_CFG_H200_FP32, key=lambda x: abs(x - eff))   # closest key (V:OPS+mamba_ssm.py:132-147)
    return SSU_CFG_H200_FP32[k]


# ============================================================================ Mamba-2 mixer
def _mamba_ops(graph, cfg, kind, T_):
    """MambaMixer2 (V:MX:286-646): in_proj (fp8) -> torch.ops.vllm.mamba_mixer2 custom op (conv1d + SSM, split op,
    outside piecewise graphs, inside FULL decode graphs, V:MX:607-646,1267-1283) -> Mixer2RMSNormGated (n_groups 8
    % tp 8 == 0 and n_groups != 1 -> forward_native, per-rank groups, no collective, V:MX:180-191,134-178) ->
    out_proj (fp8, RowParallel) -> AR + next add+RMSNorm."""
    H, tp, k = cfg["H"], cfg["tp"], cfg["spec_k"]
    rn = graph.node(kind, op="RecurrentUpdate")
    nh, N, G, W, I = rn["n_heads"], rn["state_size"], rn["n_groups"], rn["conv_kernel"], rn["intermediate_size"]
    P = MAMBA_HEAD_DIM
    assert nh * P == I
    Hl, Gl = nh // tp, G // tp
    conv_l = (I + 2 * G * N) // tp            # 1280 per rank: x | B | C (V:MX:354-368)
    nin = graph.node(kind, role="recurrent_in_proj")["n"] // tp   # z | xBC | dt = 2320 per rank (V:MX:370-382)
    st_len = W - 1 + k                        # conv state columns: kernel-1 + num_spec (V:vllm/model_executor/layers/mamba/mamba_utils.py:185-210)
    ssm_b = Hl * P * N * 4                    # fp32 ssm state per request (V:vllm/model_executor/models/config.py:1411-1433)
    ops = {}
    ops["in_proj"] = (T_, lambda kk: gemm_fp8t(kk[0], nin, H, V + MX + ":370-382 (in_proj fp8, MergedColumnParallel)", kk[1]))

    # ---- prefill rows: causal_conv1d_fn (Triton, BLOCK_M 8 x BLOCK_N 256, V:OPS+causal_conv1d.py:513,715-763) then
    # mamba_chunk_scan_combined_varlen (Triton SSD: cumsum, chunk_state, state_passing, bmm_chunk, chunk_scan,
    # V:OPS+ssd_combined.py:26-163; grids ssd_chunk_state.py:370,428-432, ssd_state_passing.py:158, ssd_bmm.py:184-188,
    # ssd_chunk_scan.py:572-576); FlashInfer SSD prefill is SM100-only, default TRITON (V:vllm/config/mamba.py).
    # Initial states (prefix-cache hit or later chunk): torch.where gather of ssm_state rows (V:MX:933-939).
    def pre(kk):
        b, sq, has_init = kk
        Ttok = b * sq
        C = V + OPS + "causal_conv1d.py:513,715-763 (Triton fwd, BLOCK_M=8, BLOCK_N=256, num_stages 2); " + V + MX + ":881-901"
        parts = [LL._g_conv_triton(R0, np.array([b], float), np.array([sq], float), conv_l, W, C)]
        if has_init:
            parts.append(PIN.ew("ssm_initial_states_where", b * ssm_b / 4, b * ssm_b, b * ssm_b, V + MX + ":933-939",
                                cc=1, graph=0))
        d = pd.DataFrame({"batch_size": [b], "seq_len": [sq], "nheads": [Hl], "head_dim": [P], "d_state": [N],
                          "n_groups": [Gl], "chunk_size": [CHUNK], "d_conv": [W]})
        ssd = LL._m2_ssd(d, R0)
        ssd["cite"] = (V + OPS + "ssd_combined.py:26-163; ssd_chunk_state.py:26-205,350-436; ssd_state_passing.py:18-160; "
                       "ssd_bmm.py:15-190; ssd_chunk_scan.py:47-580 (autotuned tiles: lowering's representative configs, "
                       "guessed); grids via lower_linear._m2_ssd (same varlen chunk grid)")
        ssd["guessed"] = 1
        # state_passing writes the final state straight into ssm_state (fp32) at final_state_indices (V:MX:942-972)
        parts.append(ssd)
        L = PIN._cat(parts, 0)
        L.loc[0, "host_ops"] = 20     # conv_ssm_forward Python: splits/views/metadata (V:MX:785-1000; count guessed)
        return L
    ops["mamba_prefill"] = (lambda v: (v["Bp"], v["sqp"], int(v["pfx"] > 0)) if v["Bp"] else None, pre)

    # ---- decode rows: causal_conv1d_update (Triton, grid (batch, cdiv(dim,256)), state_len kernel-1+(q-1) with spec,
    # V:OPS+causal_conv1d.py:1119-1300; V:MX:1000-1020) then selective_state_update Triton backend (MambaConfig.backend
    # TRITON, use_replayssm False by default: V:vllm/config/mamba.py; vllm/config/cache.py:330; V:MX:1187-1204;
    # V:OPS+ssu_dispatch.py:554-591) _selective_scan_update_kernel grid (cdiv(headdim,BM), batch, nheads), tuned H200 fp32
    # (BM, num_warps) by batch*nheads (V:OPS+mamba_ssm.py:111-190,617-707); TIE_HDIM (A/dt/dt_bias expanded with
    # stride 0, V:OPS+mamba_ssm.py:636-641; V:MX:1028-1035). Spec decode: state read from slot num_accepted-1, the
    # state of EVERY token stored to its own slot (multi-slot, 1+k blocks per request; V:OPS+mamba_ssm.py:351-371,
    # 404-470; V:vllm/v1/attention/backends/mamba_attn.py:142-155).
    def dec(kk):
        b, q, gph = kk
        C1 = V + OPS + "causal_conv1d.py:1119-1300 (update kernel, BLOCK_N=256, PDL)"
        g1 = b * math.ceil(conv_l / 256)
        conv = launch.frame(R0, name="causal_conv1d_update_triton", grid=g1, occ=8, u_cc=256 * q * (2 * W + 4),
                            u_sfu=256 * q * 2, hbm_bytes=b * q * conv_l * 2 * 2 + b * conv_l * st_len * 2 * 2 + conv_l * W * 2,
                            dep=3, graph=gph, cite=C1)
        BM, nw = _ssu_cfg(b * Hl)
        g2 = math.ceil(P / BM) * b * Hl
        writes = q if k else 1
        io = b * q * (Hl * P * 2 * 2 + 2 * Gl * N * 2 + Hl * 2)     # x, out, B, C, dt per token
        ssu = launch.frame(R0, name="selective_scan_update_triton", grid=g2, occ=min(32, 2048 // (32 * nw)),
                           u_cc=q * BM * N * 6, u_sfu=q * 2, u_chain=q,
                           hbm_bytes=b * ssm_b * (1 + writes) + io, dep=2, graph=gph, guessed=1,
                           cite=V + OPS + "mamba_ssm.py:251-506 (_selective_scan_update_kernel), 617-707 (grid, tuned cfg); "
                                "per-token chain/dep guessed")
        L = PIN._cat([conv, ssu], gph)
        if not gph:
            L.loc[0, "host_ops"] = 20     # conv_ssm_forward Python in eager/PIECEWISE steps (count guessed)
        return L
    ops["mamba_decode"] = (lambda v: ((v["Tg"] // v["q"]) if v["agraph"] else v["Bd"], v["qd"], v["agraph"]) if v["Bd"] else None, dec)

    # gated RMSNorm (forward_native under Inductor: x*silu(z), per-group variance, weight) - one fused kernel (guessed)
    ops["gated_norm"] = (T_, lambda kk: PIN.ew("gated_rmsnorm_inductor", kk[0] * I / tp, kk[0] * I / tp * 4, kk[0] * I / tp * 2,
                                               V + MX + ":129-178,640-641 (forward_native; Inductor fusion guessed)",
                                               cc=8, sfu=1, guessed=1, graph=kk[1]))
    ops["out_proj"] = (T_, lambda kk: gemm_fp8t(kk[0], H, I // tp, V + MX + ":509-516 (out_proj fp8, RowParallel)", kk[1]))
    ops["ar_norm"] = (T_, lambda kk: PIN._ar_norm_inductor(kk, H, tp, 1))
    return ops


# ============================================================================ attention (target and MTP)
def _attn_ops(graph, cfg, kind, T_, draft):
    """NemotronHAttention (V:NH:429-503): qkv_proj, no RoPE, Attention (FLASH_ATTN = FA3 first on sm90,
    V:vllm/platforms/cuda.py:167-179), o_proj. Target attention layers are excluded from quantization (whole
    layers in `ignore`) and the MTP block is 'mtp*' -> bf16 GEMMs. KV cache: kv_cache_dtype 'auto' resolves to the
    checkpoint's kv_cache_scheme fp8 (V:vllm/utils/torch_utils.py:470-540; vllm/engine/arg_utils.py:2349-2352;
    vllm/model_executor/layers/attention/attention.py:308-325) -> FA3 fp8 with the query quantized to fp8
    (QuantFP8 static, V:attention.py:513-573; flash_attn.py:418-424,755-771)."""
    H, tp = cfg["H"], cfg["tp"]
    att = graph.node(kind, op="Attention")
    HQ, HKV, D = att["n_q"], att["n_kv"], att["d_h"]
    Hq, Hk = HQ // tp, max(HKV // tp, 1)      # kv heads replicated: 2 < tp (V:NH:445-454)
    ops = {}
    if draft:
        # MTP start projections on the first pattern layer: enorm(embed) + hnorm(prev hidden) -> cat -> eh_proj
        # ColumnParallel bf16 with gather_output=True (V:MTP:78-121); inputs_embeds from the target's shared
        # embed_tokens (V:MTP:308-326; has_own_embed_tokens False, V:MTP:347-348).
        def pre(kk):
            T, gph = kk
            C = V + MTP + ":78-121,308-326"
            S = T * H * 2.0
            parts = [PIN.ew("embedding_gather", T * H, T * H * 2 + T * 8, T * H * 2, C, cc=1, graph=gph),
                     PIN.allreduce(S, tp, gph, V + "vllm/model_executor/layers/vocab_parallel_embedding.py:491 (variant by size, guessed)",
                                   "custom" if S < 256 * 2**10 else "symm"),
                     PIN.ew("enorm_hnorm_cat", T * 2 * H, T * 2 * H * 2, T * 2 * H * 2, C, cc=5, graph=gph),
                     PIN.gemm(T, H // tp, 2 * H, "bf16", C + " (eh_proj ColumnParallel bf16)", gph),
                     PIN.collective("all_gather", S, tp, gph, C + " (gather_output=True)")]
            return PIN._cat(parts, gph)
        ops["mtp_start_proj"] = (T_, pre)
    ops["qkv_proj"] = (T_, lambda kk: PIN.gemm(kk[0], (Hq + 2 * Hk) * D, H, "bf16", V + NH + ":463-471,499-500 (bf16: layer in ignore)", kk[1]))
    ops["q_quant"] = (T_, lambda kk: PIN.ew("query_quant_fp8_static", kk[0] * Hq * D, kk[0] * Hq * D * 2, kk[0] * Hq * D,
                                            V + "vllm/model_executor/layers/attention/attention.py:513-573 (QuantFP8 under Inductor)",
                                            cc=3, guessed=1, graph=kk[1]))
    ops.update(PIN._fa3_attention_ops(cfg, Hq, Hk, D, 1, W=0, aot=True,
                                      cite=V + "vllm/v1/attention/backends/flash_attn.py:418-424,755-771 (fp8 KV, fp8 q)"))
    ops["o_proj"] = (T_, lambda kk: PIN.gemm(kk[0], H, Hq * D, "bf16", V + NH + ":472-478 (bf16 RowParallel)", kk[1]))
    ops["ar_norm"] = (T_, lambda kk: PIN._ar_norm_inductor(kk, H, tp, 1))
    return ops


# ============================================================================ latent MoE (target fp8, MTP bf16)
def _moe_ops(graph, cfg, kind, T_, draft):
    """NemotronHMoE (V:NH:138-278): GateLinear router (bf16 weight, fp32 out; Hopper no-bias -> cuteDSL ll_bf16 for
    small M else cuBLAS bf16->fp32, V:vllm/model_executor/layers/fused_moe/router/gate_linear.py:80-118,302-400) on
    the full hidden; routed_input_transform fc1_latent_proj (bf16 ReplicatedLinear 4096->1024, excluded from quant)
    -> grouped top-k (sigmoid + bias, n_group 1) -> experts at hidden 1024 (relu2 non-gated) -> fc2_latent_proj
    (bf16 1024->4096, commutes with the TP sum so one reduce, V:NH:198-227) ; shared expert relu2 MLP TP-sharded
    (ColumnParallel up / RowParallel down, reduce_results False, V:NH:181-196,95-135), aux stream when tokens <= 256
    (V:vllm/model_executor/layers/fused_moe/runner/shared_experts.py:115-135); one AR + next norm."""
    H, tp = cfg["H"], cfg["tp"]
    ex = graph.node(kind, role="experts")
    E, K, I, Lat = ex["experts"], ex["top_k"], ex["n"], ex["latent_size"]
    Is = graph.node(kind, role="shared_up")["n"]
    fp8 = str(ex.get("weight_dtype", "bf16")) == "fp8" and not draft
    ops = {}
    ops["router"] = (T_, lambda kk: PIN.gemm(kk[0], E, H, "bf16", V + "vllm/model_executor/layers/fused_moe/router/gate_linear.py:302-400 "
                                             "(ll_bf16 for M<=16 priced as cuBLAS, guessed)", kk[1]))
    ops["fc1_latent"] = (T_, lambda kk: PIN.gemm(kk[0], Lat, H, "bf16", V + NH + ":200-208 (ReplicatedLinear, unquantized)", kk[1]))
    if fp8:
        # ModelOpt FP8 MoE (static per-tensor W/A) -> select_fp8_moe_backend: AITER no, FLASHINFER_TRTLLM SM100-only,
        # FLASHINFER_CUTLASS supports (kFp8StaticTensorSym x2) on sm90 + RELU2_NO_MUL + EP (V:vllm/model_executor/layers/
        # quantization/modelopt.py:520-545; fused_moe/oracle/fp8.py:85-108,520-528; experts/trtllm_fp8_moe.py:201-208;
        # experts/flashinfer_cutlass_moe.py:165-236). Tactic autotuned at warm-up vs the lowering's default (guessed).
        ops["moe"] = (T_, lambda kk: PIN._moe_frame(kk[0], "vllm_modeloptfp8moe_flashinfer_cutlass_flashinferexperts", "fp8",
                                                    Lat, I, E, K, cfg["moe_tp"], cfg["ep"], kk[1],
                                                    V + "vllm/model_executor/layers/fused_moe/oracle/fp8.py:85-108,520-528", guessed=1))
    else:
        # MTP experts bf16 ('mtp*' ignored): unquantized oracle on sm90 puts FLASHINFER_CUTEDSL first; the Sm90 CuTe-DSL
        # experts take RELU2_NO_MUL and linear EP placement (V:.../oracle/unquantized.py:52-90,141-146;
        # experts/flashinfer_cutedsl_sm90_moe.py:37-43,81-166). No lowering of that kernel: priced with the Triton
        # unquantized lowering (pin H200 configs or default), guessed=1 (as the pin prices MiniMax-M3).
        ops["moe"] = (T_, lambda kk: PIN._moe_frame(kk[0], "vllm_unquantizedfusedmoe_triton_tritonexperts", "bfloat16",
                                                    Lat, I, E, K, cfg["moe_tp"], cfg["ep"], kk[1],
                                                    V + "vllm/model_executor/layers/fused_moe/oracle/unquantized.py:52-90 (cute_dsl sm90; priced as Triton)",
                                                    guessed=1))
    ops["fc2_latent"] = (T_, lambda kk: PIN.gemm(kk[0], H, Lat, "bf16", V + NH + ":209-227 (ReplicatedLinear, commutes with TP sum)", kk[1]))

    def shared(kk):
        T, gph = kk
        C = V + NH + ":95-135,181-196 (shared relu2 MLP; maybe_fused_act_quant)"
        if fp8:
            up, dn = gemm_fp8t(T, Is // tp, H, C, gph), gemm_fp8t(T, H, Is // tp, C, gph)
        else:
            up, dn = PIN.gemm(T, Is // tp, H, "bf16", C, gph), PIN.gemm(T, H, Is // tp, "bf16", C, gph)
        act = PIN.ew("relu2", T * Is / tp, T * Is / tp * 2, T * Is / tp * (1 if fp8 else 2), C, cc=2, graph=gph)
        L = PIN._cat([up, act, dn], gph)
        L["stream"] = 1 if T <= 256 else 0
        return L
    ops["shared_expert"] = (T_, shared)
    ops["ar_norm"] = (T_, lambda kk: PIN._ar_norm_inductor(kk, H, tp, 1))
    if draft:
        # end of the MTP step: residual add + final_layernorm (V:MTP:184-188,217-223)
        ops["mtp_final_norm"] = (T_, lambda kk: PIN.ew("mtp_final_layernorm", kk[0] * H, kk[0] * H * 4, kk[0] * H * 2,
                                                       V + MTP + ":217-223", cc=5, graph=kk[1]))
    return ops


# ============================================================================ builder
def layers_nemotron_h(graph, cfg, kind, stage="fwd"):
    # KV cache fp8 from the checkpoint's kv_cache_scheme (see _attn_ops); resolve() reads only the serve flag.
    if not cfg.get("_nemotron_fixups"):
        cfg["_nemotron_fixups"] = True
        cfg["kv8"] = True
        cfg["summary"]["kv"] = "fp8 (checkpoint kv_cache_scheme; 'auto' resolves to it)"
        cfg["cites"]["kv"] = V + "vllm/utils/torch_utils.py:470-540; vllm/engine/arg_utils.py:2349-2352"
        # PIECEWISE replay count: the pin's compose prices 2*NL+1 (split at attention + KV update per layer). Here the
        # splits are 40 mamba_mixer2 + 8 unified_attention_with_output + 8 unified_kv_cache_update = 56 -> 57 pieces
        # (V:vllm/config/compilation.py:971-975,1357-1386): expressed through _nl (compose's only use) as 28.
        nm = sum(1 for k in graph.expand(graph.doc["stack"]) if graph.node(k, op="RecurrentUpdate") is not None)
        na = sum(1 for k in graph.expand(graph.doc["stack"]) if graph.node(k, op="Attention") is not None)
        cfg["_nl"] = (nm + 2 * na) // 2
        cfg["cites"]["piecewise"] = "splits mamba_mixer2 + attention + kv_cache_update; _nl set to splits/2"
        cfg["summary"]["mamba"] = "triton conv1d + SSD prefill, triton SSU decode (multi-slot spec), state fp32"
    draft = stage == "draft"
    T_ = lambda v: (v["Tg"], v["graph"])
    if graph.node(kind, op="RecurrentUpdate") is not None:
        return _mamba_ops(graph, cfg, kind, T_)
    if graph.node(kind, op="Attention") is not None:
        return _attn_ops(graph, cfg, kind, T_, draft)
    if graph.node(kind, role="experts") is not None:
        return _moe_ops(graph, cfg, kind, T_, draft)
    raise SystemExit(f"_arch_nemotron_h: layer kind {kind} not recognised")


ARCH_LAYERS = {ARCH: layers_nemotron_h}

GUESSED = """
- static per-tensor fp8 activation quant priced by the per-token Inductor quant lowering; CUTLASS configs at vllm/0.31.0
- SSD chain autotuned tiles (lower_linear._m2_ssd representative configs); SSU per-token chain/dep
- gated RMSNorm as one Inductor kernel; fp8 query quant as one kernel
- MTP bf16 MoE (CuTe-DSL sm90) priced with the Triton unquantized lowering; FlashInfer CUTLASS fp8 MoE default tactic
- router ll_bf16 (M<=16) priced as cuBLAS bf16
- conv_ssm_forward Python host ops (20 per eager mamba call)
- mamba prefix-cache block-boundary state copies and shared-prefix checkpoints not priced
- FA3 page size priced at 64 (hybrid alignment makes it 2176 tokens: 64*cdiv(544768 B, 64*256 B))
"""
