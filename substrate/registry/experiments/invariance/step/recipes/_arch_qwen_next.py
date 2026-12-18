"""Architecture plugin: Qwen hybrid gated-delta-net models at the vLLM pin (vllm@3b3ffc977c2a, H200 sm90).

  Qwen3_5MoeForConditionalGeneration  (qwen3.5-397b-a17b-fp8)  vllm/models/qwen3_5/nvidia/model.py
  Qwen4ExpForConditionalGeneration    (qwen3.8-flash-next-fp8) vllm/models/qwen4_exp/nvidia/model.py

Every choice was read from the vLLM source at the pin (code analysis 2026-12-18) and cites V:<path>:<lines>,
V = vllm@3b3ffc977c2a. Choices not read from code carry guessed=1. Reused kernel lowerings: breadth/lower_linear
(GDN conv / FlashInfer chunk / FLA recurrent families, lowered at FlashInfer 0.6.18 vs the pin's 0.7.6.post1:
LIBREF_GAP), lower_moe, lower_attention (through the pin recipe's FA3 helper), lower_sparse, lower_comm_misc.
`PIN` (the pin recipe module) is injected by _load_plugins before this file executes.
"""
from __future__ import annotations

import math

import numpy as np
import pandas as pd

import launch  # noqa: E402  (sys.path set by the pin recipe)
import lower_linear as LL  # noqa: E402
import lower_sparse as LS  # noqa: E402

P = PIN  # noqa: F821  (injected)
V = P.V
R0 = P.R0
ew, gemm, _cat = P.ew, P.gemm, P._cat
GAP = P.LIBREF_GAP
D = 128            # GDN head_k_dim == head_v_dim == 128 (config linear_key/value_head_dim)

Q35 = "Qwen3_5MoeForConditionalGeneration"
Q4X = "Qwen4ExpForConditionalGeneration"
QGDN = "vllm/model_executor/layers/mamba/gdn/qwen_gdn_linear_attn.py"
FLA = "vllm/third_party/flash_linear_attention/ops/"
NV35 = "vllm/models/qwen3_5/nvidia/model.py"


# ============================================================================ collectives / norms (shared)
def _ar_choice(S, tp):
    """Standalone all-reduce variant by size (V:vllm/distributed/device_communicators/cuda_communicator.py:399-483;
    custom_all_reduce.py:141,249-263; all_reduce_utils.py:31-37,58-64): TP8 custom < 256 KiB, symm-mem <= 64 MiB,
    NCCL above (TP<=4: 8 MiB / 32 MiB)."""
    ca = 8 * 2**20 if tp <= 4 else 256 * 2**10
    sy = (32 if tp <= 4 else 64) * 2**20
    return "custom" if S < ca else "symm" if S <= sy else "nccl"


def _ar(T, H, tp, gph, cite):
    S = T * H * 2.0
    return P.allreduce(S, tp, gph, cite + "; V:vllm/distributed/device_communicators/cuda_communicator.py:399-483", _ar_choice(S, tp))


def _gemma_add_norm(T, H, gph, cite):
    return ew("fi_gemma_fused_add_rmsnorm", T * H, T * H * 4, T * H * 4, cite, cc=5, graph=gph)


# ============================================================================ GDN kernels at the pin
def _packed_decode(b, Hk, Hv, gph, cite):
    """FLA fused_recurrent_gated_delta_rule_packed_decode (conv'd qkv in, gating + l2norm + delta rule + in-place
    fp32 state): BK=128, BV=4 on sm90 with an fp32 state ("tuned on H200"), num_warps 1, num_stages 3, grid
    (V/BV, B*HV) (V:vllm/third_party/flash_linear_attention/ops/fused_recurrent.py:455-495)."""
    BV = 4
    grid = (D / BV) * b * Hv
    hbm = b * Hv * D * D * 4 * 2 + b * (2 * Hk + Hv) * D * 2 + b * Hv * D * 2 + b * Hv * 2 * 2
    l2 = hbm + grid * 2 * D * 2
    return launch.frame(R0, name="fla_fused_recurrent_packed_decode_bv4", grid=grid, occ=16,
                        u_cc=BV * D * 8 + 2 * D * 4, u_sfu=6, hbm_bytes=hbm, l2_bytes=l2, dep=3, graph=gph,
                        cite=cite + "; " + V + FLA + "fused_recurrent.py:455-495")


def _sigmoid_gating_update(b, Hk, Hv, gph, cite):
    """FLA fused_sigmoid_gating_delta_rule_update (mixed-batch decode rows): BK=128, BV=32, 4 warps, 3 stages,
    grid (1, V/32, N*HV) (V:vllm/third_party/flash_linear_attention/ops/fused_sigmoid_gating.py:184-280)."""
    BV = 32
    grid = (D / BV) * b * Hv
    hbm = b * Hv * D * D * 4 * 2 + b * (2 * Hk + Hv) * D * 2 + b * Hv * D * 2 + b * Hv * 2 * 2
    return launch.frame(R0, name="fla_fused_sigmoid_gating_delta_rule_update", grid=grid, occ=4,
                        u_cc=BV * D * 8 / 4 + 2 * D * 4, u_sfu=6, hbm_bytes=hbm, l2_bytes=hbm + grid * 2 * D * 2, dep=3,
                        graph=gph, cite=cite + "; " + V + FLA + "fused_sigmoid_gating.py:184-280")


def _state_copy(name, n_states, Hv, cite, gph=0, guessed=0):
    """gather_initial_states / scatter_states / checkpoint copies of [Hv, D, D] fp32 states (Triton, block size not
    read: priced as an elementwise copy)."""
    n = n_states * Hv * D * D
    return ew(name, n, n * 4, n * 4, cite, cc=1, graph=gph, guessed=1 if guessed else 0)


def _fi_chunk(bp, sq, Pp, Hk, Hv, cite):
    """FlashInfer chunk_gated_delta_rule (sm90, K == V == 128, gdn_prefill_backend auto; V:QGDN:354-360,458-482):
    use_cp 'auto' when num_prefill_tokens >= 8192 else False (V:QGDN:255-257,2752-2756). Lowered at FI 0.6.18
    (breadth/lower_linear _g_fi_fused / _g_fi18): LIBREF_GAP."""
    A = lambda x: np.array([float(x)])
    if Pp >= 8192:
        L = LL._g_fi18(R0, A(bp), A(sq), A(Hk), A(Hv), cite + "; " + V + QGDN + ":2752-2756 use_cp auto")
    else:
        L = LL._g_fi_fused(R0, A(bp), A(sq), A(Hk), A(Hv), "fi_chunk_gated_delta_rule_sm90", cite + "; " + V + QGDN + ":2752-2756 use_cp False")
    L["guessed"] = np.maximum(L["guessed"], GAP)
    L["graph"] = 0
    return L


def gdn_core_ops(Hk, Hv, W, cfg, prefix_cache=True, spec=False):
    """qwen_gdn_attention_core (custom op, @eager_break_during_capture: inside FULL decode graphs only;
    V:QGDN:1673,2184,3301-3346; vllm/compilation/breakable_cudagraph.py:75-124). Decode rows = query_len 1
    (decode_threshold 1, V:vllm/v1/attention/backends/gdn_attn.py:491-528) without spec; with spec the q = 1+k
    verification rows take the fused MTP decode kernel (see qwen3.8)."""
    C = (2 * Hk + Hv) * D
    A = lambda x: np.array([float(x)])
    cite = V + QGDN
    blk = int(cfg["block"])

    def key(v):
        return (v["Bd"], v["qd"], v["Bp"], v["sqp"], int(v["Pp"]), v["agraph"])

    def low(k):
        bd, qd, bp, sqp, Pp, gph = k
        parts = []
        if bp == 0:
            # decode-only: causal_conv1d_update + packed decode (VLLM_ENABLE_FLA_PACKED_RECURRENT_DECODE=1,
            # V:vllm/envs.py:143,1308; QGDN:2212-2224,2983-3040)
            if spec and qd > 1:
                return _cat(gdn_spec_decode(bd, qd, Hk, Hv, W, gph), gph)
            c = LL._g_conv_update_triton(R0, A(bd), A(C), A(W), cite + ":2983-3040 causal_conv1d_update")
            parts += [c.assign(graph=gph), _packed_decode(bd, Hk, Hv, gph, cite + ":2212-2224")]
            return _cat(parts, gph)
        if bd == 0:
            # pure prefill: CUDA gdn_prefill_conv (conv + q/k/v split + g, beta, l2norm, exp(g)) in one kernel
            # (V:QGDN:2294-2325; vllm/model_executor/layers/mamba/ops/gdn_prefill_conv.py:3-49;
            # csrc/mamba/gdn_prefill_conv.cu). Grid not read: priced as the Triton conv grid + the prep writes.
            cv = LL._g_conv_triton(R0, A(bp), A(sqp), A(C), A(W), cite + ":2294-2325 gdn_prefill_conv (CUDA; grid guessed)")
            cv["name"] = "gdn_prefill_conv_cuda"
            cv["hbm_bytes"] = cv["hbm_bytes"] + Pp * (C * 2 + Hv * 8)
            cv["guessed"] = 1
            parts.append(cv)
        else:
            # mixed: Triton causal_conv1d_fn over all rows, fused_post_conv_prep on prefill rows, decode rows by
            # fused_sigmoid_gating_delta_rule_update, outputs copied together (V:QGDN:2355-2389,2459-2471,2540-2559,2666-2667)
            T = bd * qd + Pp
            grid = (bd * qd + bp * math.ceil(sqp / 8)) * math.ceil(C / 256)
            parts.append(launch.frame(R0, name="causal_conv1d_fwd_triton", grid=grid, occ=8, u_cc=8 * 256 * (2 * W + 4),
                                      u_sfu=8 * 256 * 2, hbm_bytes=T * C * 4 + (bd + bp) * C * (W - 1) * 4 + C * W * 2,
                                      dep=3, graph=0, cite=cite + ":2355-2365; " + V + "vllm/model_executor/layers/mamba/ops/causal_conv1d.py"))
            parts.append(ew("fused_post_conv_prep", Pp * C, Pp * (C * 2 + Hv * 4), Pp * (C * 2 + Hv * 8), cite + ":2459-2471",
                            cc=8, sfu=0.1, graph=0))
            parts.append(_sigmoid_gating_update(bd * qd, Hk, Hv, 0, cite + ":2385-2389,2540-2559"))
            parts.append(ew("copy_decode_out", bd * qd * Hv * D, bd * qd * Hv * D * 2, bd * qd * Hv * D * 2, cite + ":2666-2667", cc=1, graph=0))
        # prefill rows: gather initial states -> FlashInfer chunk -> scatter states (V:QGDN:2659,2748-2750);
        # fp32 casts of g/beta in fi_chunk_gated_delta_rule (V:QGDN:561-565)
        parts.append(_state_copy("gather_initial_states", bp, Hv, V + "vllm/model_executor/layers/mamba/ops/gather_initial_states.py; " + cite + ":2748-2750"))
        parts.append(ew("g_beta_to_fp32", Pp * Hv * 2, Pp * Hv * 2 * 2, Pp * Hv * 2 * 4, cite + ":561-565", cc=1, graph=0))
        parts.append(_fi_chunk(bp, sqp, Pp, Hk, Hv, cite + ":354-360,458-482"))
        parts.append(_state_copy("scatter_states", bp, Hv, V + "vllm/model_executor/layers/mamba/ops/scatter_states.py; " + cite + ":2659"))
        if prefix_cache:
            # mid-prefill states at block boundaries exported for prefix caching (MambaPrefillCheckpointExporter,
            # V:QGDN:2773-2805; FlashInfer checkpoint alignment 64, gdn_attn.py:46): one state copy per crossed block
            nck = bp * (sqp // blk)
            if nck:
                parts.append(_state_copy("prefill_checkpoint_export", nck, Hv, cite + ":2773-2805 (copy count guessed)", guessed=1))
        return _cat(parts, 0)
    return key, low


def gdn_spec_decode(bd, qd, Hk, Hv, W, gph):
    """Spec verification rows (q = 1 + k): VLLM_GDN_DECODE_KERNEL 'cuda' (V:vllm/envs.py:144) -> CUDA
    fused_gdn_decode_post_conv_mtp with its conv update, active only with a speculative config (V:QGDN:1071-1073;
    csrc/gdn/fused_gdn_decode_kernel.cu). Kernel grid not read: one CTA per (request, v-head), the q tokens walked
    serially over an fp32 state held on chip (guessed)."""
    C = (2 * Hk + Hv) * D
    A = lambda x: np.array([float(x)])
    c = LL._g_conv_update_triton(R0, A(bd), A(C * qd), A(W), V + QGDN + ":1071-1073 conv update over q tokens (guessed fused form)")
    c["guessed"] = 1
    grid = bd * Hv
    hbm = bd * Hv * D * D * 4 * 2 + bd * qd * ((2 * Hk + Hv) * D * 2 + Hv * D * 2 + Hv * 4) + bd * Hv * D * D * 4 * (qd - 1)
    k = launch.frame(R0, name="fused_gdn_decode_post_conv_mtp", grid=grid, occ=2, u_cc=qd * D * D * 8 / 1, u_sfu=qd * 8,
                     u_chain=qd, hbm_bytes=hbm, dep=2 + qd, graph=gph, guessed=1,
                     cite=V + "csrc/gdn/fused_gdn_decode_kernel.cu; " + V + QGDN + ":1071-1073 (per-token states kept for rollback: bytes guessed)")
    return [c.assign(graph=gph), k]


# ============================================================================ Qwen3.5 MoE (FP8 block)
def _moe_ops(ops, graph, cfg, kind, T_, fp8_shared=True, cite_model=NV35):
    """Router bf16 GateLinear -> cuBLAS (V:vllm/model_executor/layers/fused_moe/router/gate_linear.py:302-401),
    topk_softmax + renormalize (fused_topk_router.py:20-32; inside the MoE lowering's router). Experts: block fp8,
    sm90, EP 8 > 1 -> FLASHINFER_CUTLASS (V:vllm/model_executor/layers/fused_moe/oracle/fp8.py:128-138;
    flashinfer_cutlass_moe.py:131-134,160-162,200-207,387-426), DP 1: no all2all (fused_moe/config.py:1093-1096),
    64 local experts on all tokens (config.py:1304-1317); FlashInfer autotuned vs lowered default tactic (guessed).
    Shared expert Qwen3MoeMLP TP-sharded, sigmoid(shared_expert_gate) multiply inside the MLP, aux stream for
    T <= 256 (V:vllm/model_executor/models/qwen3_moe.py:126-133; runner/shared_experts.py:130-161; envs.py:2326)."""
    H, tp = cfg["H"], cfg["tp"]
    ex = graph.node(kind, role="experts")
    E, K, I = ex["experts"], ex["top_k"], ex["n"]
    sg = graph.node(kind, role="shared_gate_up")
    Is = sg["n"] // 2
    ops["router"] = (T_, lambda k: gemm(k[0], E, H, "bf16", V + "vllm/model_executor/layers/fused_moe/router/gate_linear.py:302-401", k[1]))
    ks = "vllm_fp8moe_flashinfer_cutlass_flashinferexperts" if cfg["ep"] > 1 else "vllm_fp8moe_triton_tritonexperts"
    ops["moe"] = (T_, lambda k: P._moe_frame(k[0], ks, "fp8_block", H, I, E, K, cfg["moe_tp"], cfg["ep"], k[1],
                                              V + "vllm/model_executor/layers/fused_moe/oracle/fp8.py:128-138; experts/flashinfer_cutlass_moe.py:387-426",
                                              guessed=int(cfg["ep"] > 1)))
    sdt = "fp8_block" if fp8_shared else "bf16"

    def shared(k):
        T, gph = k
        C = V + "vllm/model_executor/models/qwen3_moe.py:126-133"
        L = _cat([gemm(T, 2 * Is // tp, H, sdt, C, gph),
                  ew("silu_and_mul", T * Is / tp, T * 2 * Is / tp * 2, T * Is / tp * 2, C, cc=4, sfu=1, graph=gph),
                  gemm(T, H, Is // tp, sdt, C, gph),
                  gemm(T, 1, H, "bf16", C + " shared_expert_gate (bf16, replicated)", gph),
                  ew("sigmoid_gate_mul", T * H, T * H * 2 + T * 4, T * H * 2, C, cc=4, sfu=1, graph=gph)], gph)
        L["stream"] = 1 if T <= 256 else 0
        return L
    ops["shared_expert"] = (T_, shared)


def layers_qwen3_5(graph, cfg, kind):
    """Qwen3.5 MoE on CUDA: vllm/models/qwen3_5/nvidia/model.py (V:vllm/models/qwen3_5/__init__.py:17-25). Breakable
    CUDA graphs, compile mode NONE (V:vllm/config/vllm.py:88-97,170-179,936-960): FULL graph for uniform decode,
    else segments between eager GDN cores / attention (V:vllm/compilation/breakable_cudagraph.py:75-124)."""
    H, tp, c = cfg["H"], cfg["tp"], cfg["config"]
    T_ = lambda v: (v["Tg"], v["graph"])
    ops = {}
    # input norm: the previous layer's MoE all-reduce is NOT fused (ep != 1 -> moe_partial_ok False, V:NV35:359-376;
    # late AR V:vllm/model_executor/layers/fused_moe/runner/moe_runner.py:533-539,840-854) -> standalone AR then
    # FlashInfer gemma_fused_add_rmsnorm (V:NV35:224-230)
    ops["moe_ar_input_norm"] = (T_, lambda k: _cat([_ar(k[0], H, tp, k[1], V + NV35 + ":359-376"),
                                                    _gemma_add_norm(k[0], H, k[1], V + NV35 + ":224-230")], k[1]))

    # post-mixer AR + gemma norm: FlashInfer allreduce_fusion (kARResidualRMSNorm) for T*H*2 <= 0.5 MiB at TP8
    # (64 tokens), else AR + gemma_fused_add_rmsnorm (V:vllm/config/compilation.py:229-233;
    # vllm/model_executor/layers/fused_allreduce_gemma_rms_norm.py:58-116,160-179; NV35:313-324)
    def post_ar(k):
        T, gph = k
        C = V + "vllm/model_executor/layers/fused_allreduce_gemma_rms_norm.py:58-116,160-179"
        lim = (2 if tp <= 4 else 0.5) * 2**20
        if T * H * 2 <= lim:
            return _cat([P.fused_ar_norm(T, H, tp, gph, C)], gph)
        return _cat([_ar(T, H, tp, gph, C), _gemma_add_norm(T, H, gph, C)], gph)
    ops["post_mixer_ar_norm"] = (T_, post_ar)

    rec = graph.node(kind, op="RecurrentUpdate")
    if rec is not None:
        Hv_all = rec["n_heads"]
        Hk_all = int(c.get("linear_num_key_heads", Hv_all // 4))
        Hk, Hv = Hk_all // tp, Hv_all // tp
        W = rec["conv_kernel"]
        nqkvz = graph.node(kind, role="recurrent_in_proj_qkvz")["n"]
        nba = graph.node(kind, role="recurrent_in_proj_ba")["n"]
        no = graph.node(kind, role="mixer_out")
        # in_proj_qkvz fp8 block (V:QGDN:1228-1252); in_proj_a/b bf16 (checkpoint modules_to_not_convert) cuBLAS on
        # the aux stream when T <= 256 in a capturing graph (V:QGDN:251-254,917-941,1603-1616)
        ops["in_proj_qkvz"] = (T_, lambda k: gemm(k[0], nqkvz // tp, H, "fp8_block", V + QGDN + ":1228-1252", k[1]))

        def ba(k):
            L = gemm(k[0], nba // tp, H, "bf16", V + QGDN + ":917-941,1603-1616", k[1])
            L["stream"] = 1 if (k[0] <= 256 and k[1]) else 0
            return L
        ops["in_proj_ba"] = (T_, ba)
        ops["gdn_core"] = gdn_core_ops(Hk, Hv, W, dict(cfg, block=_hybrid_block(graph, cfg)))
        # gated RMSNorm (z strided from qkvz), Triton grid (cdiv(T, rows), HV), no fp8 quant for a block-fp8 out_proj
        # (V:vllm/models/qwen3_5/common/fused_gdn_gated_norm.py:117-137; NV35:166-186)
        ops["gated_norm"] = (T_, lambda k: ew("fused_gdn_gated_rms_norm", k[0] * Hv * D, k[0] * Hv * D * 4, k[0] * Hv * D * 2,
                                              V + "vllm/models/qwen3_5/common/fused_gdn_gated_norm.py:117-137", cc=8, sfu=0.1, graph=k[1]))
        ops["out_proj"] = (T_, lambda k: gemm(k[0], H, no["k"] // tp, "fp8_block", V + NV35 + ":313-324", k[1]))
    else:
        att = graph.node(kind, op="Attention")
        HQ, HKV, Dh = att["n_q"], att["n_kv"], att["d_h"]
        Hq, Hk = HQ // tp, max(HKV // tp, 1)
        Q3N = "vllm/model_executor/models/qwen3_next.py"
        # qkv (q | gate | k | v), fp8 block; KV heads replicated to 1 per rank (V:Q3N:322-345)
        ops["qkv_proj"] = (T_, lambda k: gemm(k[0], (2 * Hq + 2 * Hk) * Dh, H, "fp8_block", V + Q3N + ":322-345", k[1]))
        rot = int(Dh * float(c.get("rope_parameters", {}).get("partial_rotary_factor", c.get("partial_rotary_factor", 1.0))))
        # one Triton kernel: gate split + gemma q/k RMSNorm + partial NeoX rope (rotary_dim) + gate copy
        # (V:Q3N:386-409,426-453; vllm/model_executor/layers/fused_qk_norm_rope.py:16,139)
        ops["qk_norm_rope_gate"] = (T_, lambda k: ew("fused_qk_rmsnorm_rope_gate", k[0] * (2 * Hq + Hk) * Dh,
                                                     k[0] * (2 * Hq + Hk) * Dh * 2 + k[0] * rot * 4, k[0] * (2 * Hq + Hk) * Dh * 2,
                                                     V + "vllm/model_executor/layers/fused_qk_norm_rope.py:16,139", cc=8, sfu=0.1, graph=k[1]))
        # FLASH_ATTN = FA3 (head 256, V:vllm/platforms/cuda.py:174; fa_utils.py:99-101), bf16 KV ('auto',
        # V:vllm/config/cache.py:249). Hybrid page = 576 tokens (mamba page alignment, V:vllm/platforms/interface.py:
        # 1180-1238): 576 % BN(80) != 0 -> the same non-TMA paged path the helper's page-64 rule picks.
        ops.update(P._fa3_attention_ops(cfg, Hq, Hk, Dh, 1 if cfg["kv8"] else 2, W=0, aot=True,
                                        cite=V + "vllm/v1/attention/backends/flash_attn.py:480,482,995-1005 (page 576)"))
        ops["sigmoid_gate_mul"] = (T_, lambda k: ew("fused_sigmoid_gate_mul", k[0] * Hq * Dh, k[0] * Hq * Dh * 4, k[0] * Hq * Dh * 2,
                                                    V + Q3N + ":485-499; " + NV35 + ":349", cc=4, sfu=1, graph=k[1]))
        ops["o_proj"] = (T_, lambda k: gemm(k[0], H, Hq * Dh, "fp8_block", V + NV35 + ":349", k[1]))
    _moe_ops(ops, graph, cfg, kind, T_)
    return ops


# ============================================================================ Qwen4Exp (Qwen3.8-Flash-Next)
M4 = "vllm/models/qwen4_exp/nvidia/model.py"
HC4 = "vllm/models/qwen4_exp/nvidia/hyperconnection.py"
OPS4 = "vllm/models/qwen4_exp/nvidia/ops/hc.py"
QSA4 = "vllm/models/qwen4_exp/nvidia/qsa.py"
QOPS4 = "vllm/models/qwen4_exp/nvidia/ops/qsa.py"
QIDX4 = "vllm/models/qwen4_exp/nvidia/ops/qsa_indexer.py"
HC_PAD = 336       # hc down (rank 320) + inject (hc 4) = 324 columns, padded to 336 (V:HC4:198-213)


def hc_mix_ops(T, H, nhc, rank, gph, inject=True, cite=""):
    """One hyper-connection combine_and_mix (V:M4:400-426; HC4:268-293), replicated on every rank (no HC SP:
    enable_hc_sp default False and DP 1, V:vllm/config/parallel.py:303,990-1009; common/hyperconnection.py:41-46):
      combine + grouped gemma RMSNorm: Triton _hc_combine_norm_kernel, grid (T*hc) (V:OPS4:594-648)
      down + inject + SiLU (N = rank+hc padded 336, K = hc*H): M <= 4 CuTe-DSL FMA dot kernel; 5 <= M <= 48 CuTe-DSL
        split-K warp MMA (mma.sync, cluster DSMEM reduce); M > 48 cuBLAS F.linear + Triton _hc_silu_kernel
        (V:vllm/models/qwen4_exp/nvidia/ops/cute_dsl/hc_down_silu.py:28-35,55-58; HC4:198-213; OPS4:212-224)
      up + sigmoid gate + stream mix (N = hc*H, K = rank): T <= 16 CuTe-DSL hc_up_gate_mix_small_m; T >= 512 Triton
        _hc_up_gate_mix_triton_kernel (64x128x32, 4 warps); else cuBLAS up GEMM + Triton _hc_gate_mix_kernel
        (V:HC4:238-251; OPS4:178-200,371-401; ops/cute_dsl/hc_up_gate_mix_small_m.py:61-64).
    CuTe-DSL grids are not lowered from their kernels: guessed=1."""
    K4 = nhc * H
    npad = HC_PAD if inject else int(math.ceil(rank / 16) * 16)
    parts = [ew("hc_combine_norm", T * K4, T * (K4 * 2 + H * 2), T * K4 * 2 * 2, V + OPS4 + ":594-648", cc=6, sfu=0.05, graph=gph)]
    wd = npad * K4 * 2
    if T <= 4:
        parts.append(launch.frame(R0, name="cute_hc_down_silu_fma", grid=npad, occ=8, u_cc=2.0 * T * K4,
                                  hbm_bytes=wd + T * K4 * 2 + T * npad * 2, l2_bytes=wd + npad * T * K4 * 2, dep=2,
                                  graph=gph, guessed=1, cite=V + "vllm/models/qwen4_exp/nvidia/ops/cute_dsl/_hc_down_silu_fma.py:194-196; " + cite))
    elif T <= 48:
        nsplit = max(1, P.SMS // max(1, math.ceil(npad / 16)))
        parts.append(launch.frame(R0, name="cute_hc_down_silu_mma_splitk", grid=math.ceil(npad / 16) * nsplit, occ=2,
                                  u_tc_bf16=2.0 * 16 * 16 * K4 / nsplit * math.ceil(T / 16), mma_v2=1.0,
                                  hbm_bytes=wd + T * K4 * 2 + T * npad * 2, dep=3, graph=gph, guessed=1,
                                  cite=V + "vllm/models/qwen4_exp/nvidia/ops/cute_dsl/_hc_down_silu_mma.py:193-223; " + cite))
    else:
        parts.append(gemm(T, npad, K4, "bf16", V + HC4 + ":210-213", gph))
        parts.append(ew("hc_silu", T * npad, T * npad * 2, T * npad * 2, V + OPS4 + ":212-224", cc=4, sfu=1, graph=gph))
    wu = K4 * rank * 2
    io_r, io_w = T * (rank * 2 + K4 * 2), T * (H * 2 + K4 * 2)
    if T <= 16:
        parts.append(launch.frame(R0, name="cute_hc_up_gate_mix_small_m", grid=(H // 16) * max(1, math.ceil(T / 16)), occ=4,
                                  u_cc=2.0 * min(T, 16) * nhc * 16 * rank, u_sfu=16 * nhc * min(T, 16),
                                  hbm_bytes=wu + io_r + io_w, dep=2, graph=gph, guessed=1,
                                  cite=V + "vllm/models/qwen4_exp/nvidia/ops/cute_dsl/hc_up_gate_mix_small_m.py:61-64; " + V + HC4 + ":238-242"))
    elif T >= 512:
        tiles = math.ceil(T / 64) * math.ceil(K4 / 128)
        parts.append(launch.frame(R0, name="hc_up_gate_mix_triton", grid=tiles, occ=2, u_tc_bf16=2.0 * 64 * 128 * rank,
                                  u_cc=64 * 128 * 6, u_sfu=64 * 128, hbm_bytes=wu + io_r + io_w,
                                  l2_bytes=wu * math.ceil(T / 64) + io_r + io_w, graph=gph,
                                  cite=V + OPS4 + ":371-401 (64x128x32, 4 warps, 4 stages); " + V + HC4 + ":243-245"))
    else:
        parts.append(gemm(T, K4, rank, "bf16", V + HC4 + ":250-251", gph))
        parts.append(ew("hc_gate_mix", T * K4, T * K4 * 2 * 2, io_w, V + OPS4 + ":178-200 (BLOCK 512)", cc=6, sfu=0.25, graph=gph))
    return parts


def _hybrid_block(graph, cfg, ssm_bytes=4):
    """Hybrid KV block with prefix caching: 64 * cdiv(mamba page, 64 * attention bytes/token) per rank
    (V:vllm/platforms/interface.py:1180-1238; vllm/model_executor/models/config.py:1196-1210,1361-1366; mamba state
    shapes V:vllm/model_executor/layers/mamba/mamba_utils.py:36-52,280-301; fp32 ssm state: mamba_ssm_dtype)."""
    tp = cfg["tp"]
    kr = next(k for k in graph.kinds if graph.node(k, op="RecurrentUpdate", recurrent_kind="gdn") is not None)
    ka = next(k for k in graph.kinds if graph.node(k, op="Attention", holds_engine_kv=True) is not None)
    rec = graph.node(kr, op="RecurrentUpdate", recurrent_kind="gdn")
    Hv_all = rec["n_heads"]
    Hk_all = (graph.node(kr, role="recurrent_in_proj_qkvz")["n"] // D - 2 * Hv_all) // 2
    C = (2 * Hk_all + Hv_all) * D // tp
    page = (rec["conv_kernel"] - 1) * C * 2 + (Hv_all // tp) * D * D * ssm_bytes
    att = graph.node(ka, op="Attention", holds_engine_kv=True)
    per_tok = 2 * max(att["n_kv"] // tp, 1) * att["d_h"] * (1 if cfg["kv8"] else 2)
    return 64 * math.ceil(page / (64 * per_tok))


def _qsa_ops(ops, graph, cfg, kind, T_):
    """QSA (block-sparse GQA with a compressed-key indexer), V:QSA4. Projections: one bf16 cuBLAS GEMM for
    q|gate|k|v|indexer-q|indexer-k (Qwen4ExpQSAQKVIndexerLinear, V:QSA4:799,937-948; no sm90 skinny plan,
    V:vllm/models/qwen4_exp/nvidia/low_latency_gemm.py:106-151). One Triton _qsa_prepare_kernel (indexer q/k norm +
    rope, raw-key ring, compressed-key write, QK-norm/rope/gate, main KV write; num_warps 1,
    V:vllm/models/qwen4_exp/nvidia/ops/qsa_prepare.py:536-686; nvidia/qsa_indexer.py:291-338; the fused form needs
    rotary_dim 64 / neox, not checked against the checkpoint config: guessed). _run_qsa is an eager break (V:QSA4:997)."""
    H, tp = cfg["H"], cfg["tp"]
    att = graph.node(kind, op="Attention", holds_engine_kv=True)
    idx = graph.node(kind, role="block_index_scores")
    HQ, HKV, Dh, topk = att["n_q"], att["n_kv"], att["d_h"], int(att.get("index_topk", 2048))
    Hq, Hk = HQ // tp, max(HKV // tp, 1)
    ih, idd, cr = idx["n_q"], idx["d_h"], int(idx.get("compress_ratio", 4))
    nidx = graph.node(kind, role="indexer_qk_proj")["n"]
    Nqkv = (2 * Hq + 2 * Hk) * Dh + nidx
    btop = topk // cr                                   # selected blocks (512)
    cols = btop * cr + cr - 1                           # selection width 2051 (V:QIDX4:280-286)
    ops["qkv_indexer_proj"] = (T_, lambda k: gemm(k[0], Nqkv, H, "bf16", V + QSA4 + ":799,937-948", k[1]))
    ops["qsa_prepare"] = (T_, lambda k: ew("qsa_prepare_triton", k[0] * Nqkv, k[0] * Nqkv * 2,
                                           k[0] * ((2 * Hq) * Dh * 2 + 2 * Hk * Dh * 2 + idd * 2 * 2 + ih * idd * 2),
                                           V + "vllm/models/qwen4_exp/nvidia/ops/qsa_prepare.py:536-686", cc=8, sfu=0.1,
                                           graph=k[1], threads=32, guessed=1))

    def indexer(rows, reqs, ncols, kv_tok, gph, prefill):
        """Indexer scores over compressed keys (bf16 index cache, V:vllm/config/attention.py:108,281-287): decode Triton
        _qsa_mqa_paged_uniform_kernel grid (reqs, cdiv(cols, 64*tiles)), prefill _qsa_mqa_paged_prefill_kernel
        (V:QIDX4:289-305,651-676,732-768). Then block top-k (512): sm90 'auto' -> cooperative_topk for rows <= 64 else
        persistent_topk (V:QIDX4:475-484,587-610)."""
        ncols = max(int(ncols), 1)
        progs = reqs * math.ceil(ncols / 64)
        tiles = 1 if progs < 16384 else 2 if progs < 32768 else 4 if progs < 131072 else 8
        grid = (reqs * math.ceil(ncols / (64 * tiles))) if not prefill else rows * math.ceil(ncols / 64) / max(1, rows // max(reqs, 1)) * max(1, math.ceil(rows / max(reqs, 1) / 16))
        fl = 2.0 * rows * ih * idd * ncols
        mr = max(16, (rows // max(reqs, 1)) * ih)
        parts = [launch.frame(R0, name="qsa_mqa_paged_" + ("prefill" if prefill else "uniform"), grid=max(1, grid), occ=4,
                              u_tc_bf16=fl / max(1, grid) * max(1.0, 16.0 / mr), mma_v2=1.0,
                              hbm_bytes=kv_tok * idd * 2 + rows * ih * idd * 2 + rows * ncols * 4,
                              l2_bytes=rows * ncols * idd * 2 / max(1, mr / ih) + rows * ncols * 4, dep=2, graph=gph, guessed=1,
                              cite=V + QIDX4 + (":732-768" if prefill else ":289-305,651-676"))]
        if rows <= 64:
            parts += LS.topk_cooperative(R0, rows, ncols, btop, gph, V + QIDX4 + ":587-610 cooperative_topk", 4)
        else:
            parts += LS.topk_per_row(R0, rows, ncols, btop, gph, V + QIDX4 + ":587-610 (persistent_topk priced as per-row radix, guessed)",
                                     "persistent_topk", guessed=1)
        return parts

    def sparse(rows, reqs, valid, kv_unique, gph, prefill):
        """Triton _qsa_sparse_paged_gqa_splitk_kernel (output gate fused), grid (rows, kv heads, splits), BLOCK_M 4,
        (block_n, target_splits, num_warps) from the sm90 bf16 table keyed on rows*kv_heads; FlashInfer QSA and the fp8
        kernel need SM100 (V:QOPS4:603-627,835-957; ops/qsa_flashinfer.py:29-30; qsa.py:590-621). Then
        _qsa_merge_splitk_kernel when splits > 1. BLOCK_M 4 x dot -> padded mma.sync (guessed)."""
        bp = rows * Hk
        if bp > 2048:
            bn, ts, nw = (32, 1, 1) if prefill else (64, 1, 2)
        elif bp <= 32:
            bn, ts, nw = 64, 64, 2
        elif bp <= 64:
            bn, ts, nw = 32, 16, 1
        elif bp <= 256:
            bn, ts, nw = 32, 8, 1
        else:
            bn, ts, nw = 32, 4, 1
        valid = max(1.0, float(valid))
        sp = max(1, min(ts, math.ceil(valid / bn)))
        grid = rows * Hk * sp
        kv_row = Hk * Dh * 2 * 2
        gath = rows * valid * kv_row
        fl_pad = 2.0 * 16 * (valid / sp) * (Dh + Dh)
        parts = [launch.frame(R0, name="qsa_sparse_paged_gqa_splitk", grid=grid, occ=max(1, 16 // nw), u_tc_bf16=fl_pad, mma_v2=1.0,
                              u_cc=Hq * (valid / sp) * 6, u_sfu=Hq * valid / sp,
                              hbm_bytes=min(gath, kv_unique * kv_row) + rows * Hq * Dh * 2 * 3 + rows * valid * 4,
                              l2_bytes=gath + rows * valid * 4, u_chain=valid / sp / bn, graph=gph, guessed=1,
                              cite=V + QOPS4 + ":603-627,835-957 (block_n %d, splits %d, warps %d)" % (bn, ts, nw))]
        if sp > 1:
            parts.append(ew("qsa_merge_splitk", rows * Hq * Dh, rows * Hq * (Dh + 1) * 4 * sp, rows * Hq * Dh * 2,
                            V + QOPS4 + ":835-957", cc=3 * sp, sfu=0.1, graph=gph))
        return parts

    def att_key(v):
        return (v["Bd"], v["qd"], v["ctxd"], v["Bp"], v["sqp"], v["skp"], int(v["Pp"]), v["agraph"])

    def att(k):
        bd, qd, ctxd, bp, sqp, skp, Pp, gph = k
        parts = []
        if bd:
            rows = bd * qd
            ncol = ctxd / cr
            parts += indexer(rows, bd, ncol, bd * ncol, gph, False)
            parts += sparse(rows, bd, min(ctxd, cols), bd * ctxd, gph, False)
        if bp:
            vis = max(skp - sqp / 2.0, 1.0)
            parts += indexer(Pp, bp, vis / cr, bp * skp / cr, 0, True)
            parts += sparse(Pp, bp, min(vis, cols), bp * skp, 0, sqp > 3)
        return _cat(parts)
    ops["qsa_attention"] = (att_key, att)
    ops["o_proj"] = (T_, lambda k: gemm(k[0], H, Hq * Dh, "bf16", V + QSA4 + " (RowParallel o_proj, bf16 cuBLAS)", k[1]))
    ops["o_proj_ar"] = (T_, lambda k: _cat([_ar(k[0], H, tp, k[1], V + M4 + " o_proj all-reduce")], k[1]))


def layers_qwen4_exp(graph, cfg, kind, stage="fwd"):
    """Qwen4Exp on CUDA: vllm/models/qwen4_exp/nvidia/model.py (V:vllm/models/qwen4_exp/__init__.py:44-49). Breakable
    CUDA graphs, compile mode NONE (V:vllm/config/vllm.py:135-138,936-960); eager breaks at the GDN core, _run_qsa,
    the PLE short conv and the PLE prefetch/finalize (V:vllm/model_executor/layers/mamba/gdn/qwen_gdn_linear_attn.py:3370;
    QSA4:997; nvidia/ple_layer.py:355; common/ngram_embedding.py:803,848). No sequence parallelism at DP 1, so the
    graph's AllGather/ReduceScatter nodes do not run (V:M4:408-440)."""
    H, tp = cfg["H"], cfg["tp"]
    T_ = lambda v: (v["Tg"], v["graph"])
    ops = {}
    hcd = graph.node(kind, role="attn_hc_down") or graph.node(kind, role="mlp_hc_down")
    rank = hcd["n"]
    nhc = hcd["k"] // H
    # two combine_and_mix per layer (attention/mixer side, MLP side)
    ops["hc_mix_x2"] = (T_, lambda k: (lambda L: pd.concat([L, L], ignore_index=True))(_cat(hc_mix_ops(k[0], H, nhc, rank, k[1], cite=V + HC4), k[1])))
    if stage == "draft" and graph.node(kind, role="mtp_fc_embedding") is not None:
        # MTP pre: Triton fused_pre_fc_norms_split, fc_embedding [T,H] and fc_hidden [T,hc,H] (3-D -> F.linear),
        # ColumnParallel with gather_output (V:vllm/models/qwen4_exp/nvidia/mtp.py:351-404)
        fe = graph.node(kind, role="mtp_fc_embedding")
        fh = graph.node(kind, role="mtp_fc_hidden")
        MT = "vllm/models/qwen4_exp/nvidia/mtp.py:351-404"

        def pre(k):
            T, gph = k
            return _cat([ew("fused_pre_fc_norms_split", T * (nhc + 1) * H, T * (nhc + 1) * H * 2, T * (nhc + 1) * H * 2, V + MT, cc=5, graph=gph),
                         gemm(T, fe["n"] // tp, fe["k"], "bf16", V + MT + " fc_embedding (sm90 skinny plan at M<=16 not priced: guessed)", gph),
                         P.collective("all_gather", T * fe["n"] * 2.0, tp, gph, V + MT + " gather_output"),
                         gemm(T * nhc, fh["n"] // tp, fh["k"], "bf16", V + MT + " fc_hidden", gph),
                         P.collective("all_gather", T * nhc * fh["n"] * 2.0, tp, gph, V + MT + " gather_output")], gph)
        ops["mtp_pre_fc"] = (T_, pre)
        fd = graph.node(kind, role="mtp_final_hc_down")
        ops["mtp_final_hc"] = (T_, lambda k: _cat(hc_mix_ops(k[0], H, nhc, fd["n"], k[1], inject=False, cite=V + MT + " final mixer"), k[1]))

    rec = graph.node(kind, op="RecurrentUpdate", recurrent_kind="gdn")
    if rec is not None:
        Hv_all = rec["n_heads"]
        nqkvz = graph.node(kind, role="recurrent_in_proj_qkvz")["n"]
        Hk_all = (nqkvz // D - 2 * Hv_all) // 2
        Hk, Hv, W = Hk_all // tp, Hv_all // tp, rec["conv_kernel"]
        nba = graph.node(kind, role="recurrent_in_proj_ba")["n"]
        no = graph.node(kind, role="mixer_out")
        # GDN: flat q|k|v|z layout, overlap_ba_proj True, bf16 projections on cuBLAS (no sm90 skinny plan,
        # V:M4:307-314; low_latency_gemm.py:106-151); ba on the aux stream for T <= 256 while capturing (V:QGDN:254,1599-1616)
        ops["in_proj_qkvz"] = (T_, lambda k: gemm(k[0], nqkvz // tp, H, "bf16", V + M4 + ":307-314", k[1]))

        def ba(k):
            L = gemm(k[0], nba // tp, H, "bf16", V + QGDN + ":254,1599-1616", k[1])
            L["stream"] = 1 if (k[0] <= 256 and k[1]) else 0
            return L
        ops["in_proj_ba"] = (T_, ba)
        spec = cfg["spec_k"] > 0
        kf, lf = gdn_core_ops(Hk, Hv, W, dict(cfg, block=_hybrid_block(graph, cfg)), spec=spec)

        def core(k):
            L = lf(k)
            bd, qd, bp = k[0], k[1], k[2]
            if not (spec and bp == 0 and qd > 1):
                # gated norm outside the fused MTP decode kernel: FLA layer_norm_fwd gated (V:QGDN:3287-3298), eager
                T = bd * qd + k[4]
                L = _cat([L, ew("fla_layer_norm_gated", T * Hv * D, T * Hv * D * 4, T * Hv * D * 2, V + QGDN + ":3287-3298",
                                cc=8, sfu=0.1, graph=k[5] if bp == 0 else 0)])
            return L
        ops["gdn_core"] = (kf, core)
        ops["out_proj"] = (T_, lambda k: gemm(k[0], H, no["k"] // tp, "bf16", V + M4 + ":307-314", k[1]))
        ops["out_proj_ar"] = (T_, lambda k: _cat([_ar(k[0], H, tp, k[1], V + M4 + " out_proj all-reduce")], k[1]))
    if graph.node(kind, op="Attention", holds_engine_kv=True) is not None:
        _qsa_ops(ops, graph, cfg, kind, T_)
    ple = graph.node(kind, role="ple_ngram_embedding")
    if ple is not None:
        _ple_ops(ops, graph, cfg, kind, T_, ple)
    # MoE: Qwen4ExpSparseMoeBlock (moe_backend auto, not mega_moe; V:M4:342-349; vllm/config/kernel.py:411); shared
    # expert inside FusedMoE (defer_shared_add TP1-only, V:M4:213-223); bf16 shared expert, fp8 block routed experts
    _moe_ops(ops, graph, cfg, kind, T_, fp8_shared=False, cite_model=M4)
    ops["moe_ar"] = (T_, lambda k: _cat([_ar(k[0], H, tp, k[1], V + M4 + ":211-212 routed+shared all-reduce")], k[1]))
    return ops


def _ple_ops(ops, graph, cfg, kind, T_, ple):
    """PLE n-gram embedding layer (layer 1). EngramConfig default cpu_offload True -> pinned-host table read by UVA
    (Qwen4ExpPLEPinnedHostEmbedding, V:vllm/config/vllm.py:1623-1626; config/engram.py:47; nvidia/ngram_embedding.py:
    437-457; common/ngram_embedding.py:750-756), vocab-sharded over TP: Triton _ple_ngram_ids_kernel, then on a
    prefetch stream Triton _lookup_ple_embedding_from_pinned_kernel (zero-copy UVA, own rows only), finalize: wait +
    int8 all-reduce + copy (V:vllm/models/qwen4_exp/common/ops/ple.py:130-148; common/ngram_embedding.py:663-694,
    804-871). The prefetch is issued before layer 0 (V:M4:667-684): that overlap is not priced (guessed). Then fp8
    dequant, kv_proj, Triton _ple_gate_kernel (norms + gate), Triton _ple_conv_kernel (+ writeback for spec/prefill)
    with the residual adds fused (V:common/ngram_embedding.py:412-423; nvidia/ple_layer.py:116-124,229-253,440;
    common/ops/ple.py:242-277,540-659)."""
    H, tp = cfg["H"], cfg["tp"]
    rpt, rb = ple["rows_per_token"], ple["row_bytes"]
    obt = ple["out_bytes_per_token"]
    kvp = graph.node(kind, role="ple_kv_proj")
    nrm = graph.node(kind, role="ple_norms")
    cio = graph.node(kind, role="ple_conv_io")
    sc = graph.node(kind, role="ple_conv")
    PL = "vllm/models/qwen4_exp/common/ngram_embedding.py"

    def fetch(k):
        T, gph = k
        S = T * rpt * rb * 1.0
        return _cat([ew("ple_ngram_ids", T * rpt, T * 8 * 4, T * rpt * 8, V + "vllm/models/qwen4_exp/common/ops/ple.py:130-148", cc=8, graph=gph),
                     launch.frame(R0, name="lookup_ple_embedding_from_pinned_uva", grid=max(1, T * rpt), occ=16,
                                  pcie_bytes=S / tp, pcie_steps=1, hbm_bytes=S, dep=2, graph=0, guessed=1,
                                  cite=V + PL + ":663-694,804-846 (UVA gather, own rows; overlap with layer 0 not priced)"),
                     P.allreduce(S, tp, 0, V + PL + ":849-871 int8 all-reduce", _ar_choice(S, tp)),
                     ew("ple_copy_dequant", T * rpt * rb, T * rpt * rb * 2, T * obt * 2, V + PL + ":412-423,849-871", cc=2, graph=gph)], gph)
    ops["ple_fetch"] = (lambda v: (v["Tg"], v["agraph"]), fetch)
    ops["ple_kv_proj"] = (T_, lambda k: gemm(k[0], kvp["n"], kvp["k"], "bf16", V + "vllm/models/qwen4_exp/nvidia/ple_layer.py:116-124,440 (replicated)", k[1]))
    ops["ple_gate"] = (T_, lambda k: ew("ple_gate_triton", k[0] * nrm["bytes_per_token"] / 4, k[0] * nrm["bytes_per_token"] / 2,
                                        k[0] * nrm["bytes_per_token"] / 2, V + "vllm/models/qwen4_exp/common/ops/ple.py:242-277", cc=6, sfu=0.1, graph=k[1]))
    Cc = sc["intermediate_size"]

    def conv(k):
        T, B, gph, wb = k
        parts = [launch.frame(R0, name="ple_conv_triton", grid=T * math.ceil(Cc / 512), occ=4, u_cc=512 * (2 * sc["conv_kernel"] + 4),
                              hbm_bytes=T * cio["bytes_per_token"] + B * Cc * (sc["conv_kernel"] - 1) * sc.get("conv_dilation", 1) * 2 * 2,
                              dep=2, graph=gph, cite=V + "vllm/models/qwen4_exp/common/ops/ple.py:540-659")]
        if wb:
            parts.append(ew("ple_conv_writeback", B * Cc * (sc["conv_kernel"] - 1) * sc.get("conv_dilation", 1),
                            B * Cc * 12 * 2, B * Cc * 12 * 2, V + "vllm/models/qwen4_exp/common/ops/ple.py:540-659 (state rows guessed)",
                            cc=1, graph=gph, guessed=1))
        return _cat(parts, gph)
    ops["ple_conv"] = (lambda v: (v["Tg"], v["B"], v["agraph"], int(cfg["spec_k"] > 0 or v["Bp"] > 0)), conv)


# ============================================================================ per-step extras (head HC, mamba align)
def step_extras(graph, cfg):
    """Ops outside the per-layer stack: Qwen4Exp final hyper-connection mixer before the final norm and the copy of the
    multi-stream state into the MTP hidden buffer (V:M4:581-593,729-759); model runner V2 mamba prefix-cache align
    kernel every step (Triton preprocess_mamba_align_fused_kernel, V:vllm/v1/worker/gpu/model_states/mamba_hybrid.py:
    102-124,210-228; launch shape not read: guessed)."""
    out = []
    ident = lambda g: g
    if cfg["arch"] == Q4X:
        fd = next((n for n in graph.head if n.get("role") == "final_hc_down"), None)
        if fd is not None:
            H = cfg["H"]
            nhc = fd["k"] // H

            def fin(k):
                T, gph = k
                parts = hc_mix_ops(T, H, nhc, fd["n"], gph, inject=False, cite=V + M4 + ":729-735 final mixer (use_combine False)")
                if cfg["spec_k"]:
                    parts.append(ew("copy_mtp_hidden_buffer", T * nhc * H, T * nhc * H * 2, T * nhc * H * 2, V + M4 + ":581-593,754-759", cc=1, graph=gph))
                return _cat(parts, gph)
            out.append(P.Op("head/final_hc_mixer", "head", P._view_key(ident, lambda v: (v["Tg"], v["graph"])), fin))
    out.append(P.Op("head/mamba_align_preprocess", "head", P._view_key(ident, lambda v: (int(v["B"]),)),
                    lambda k: ew("preprocess_mamba_align_fused", k[0] * 64, k[0] * 64 * 8, k[0] * 64 * 8,
                                 V + "vllm/v1/worker/gpu/model_states/mamba_hybrid.py:102-124,210-228", cc=2, graph=0, guessed=1)))
    return out


_base_ops = P.ops


def _ops_with_extras(graph, cfg):
    out = _base_ops(graph, cfg)
    if cfg["arch"] in (Q35, Q4X):
        out += step_extras(graph, cfg)
    return out


# Hook: the pin's ops() has no per-architecture step-level (non-layer) op list; wrap it for these two architectures
# only (other architectures pass through unchanged).
P.ops = _ops_with_extras


# ============================================================================ exports
ARCH_LAYERS = {Q35: layers_qwen3_5, Q4X: layers_qwen4_exp}
STAGED = {Q4X}
BREAKABLE = {Q35, Q4X}        # V:vllm/config/vllm.py:88-97,135-138,170-179
CAPTURE_OVERRIDE = {}         # no Qwen3.5 / Qwen4Exp capture override (V:vllm/model_executor/models/config.py:1196-1210,1629-1671)
SELFTEST_MODELS = {
    "qwen3.5-397b-a17b-fp8": {"tp": 8, "enable_expert_parallel": True, "max_num_seqs": 256, "language_model_only": True,
                              "enable_prefix_caching": True},
    "qwen3.8-flash-next-fp8": {"tp": 8, "enable_expert_parallel": True, "max_num_seqs": 256, "enable_prefix_caching": True,
                               "speculative_config": {"method": "mtp", "num_speculative_tokens": 2}},
}
# huggingface.co/<repo>/resolve/main/generation_config.json read 2026-12-18 (sha256 prefix)
GEN_CONFIG = {
    Q35: ({"temperature": 0.6, "top_p": 0.95, "top_k": 20}, "Qwen/Qwen3.5-397B-A17B-FP8 303aba891d66"),
    Q4X: ({"temperature": 1.0, "top_p": 0.95, "top_k": 20}, "Qwen/Qwen3.8-Flash-Next-FP8 e70c136c1b78"),
}
