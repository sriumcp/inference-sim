"""Kimi-K2.5 (KimiK25ForConditionalGeneration) at the pin, vllm@3b3ffc977c2a, H200, TP8, DP1, no EP.

Code analysis 2026-12-18 (V = vllm@3b3ffc977c2a:):
  * Model: KimiK25ForConditionalGeneration builds the text tower as DeepseekV2ForCausalLM
    (V:vllm/model_executor/models/kimi_k25.py:381-389; registry V:vllm/model_executor/models/registry.py:93,483),
    i.e. vllm/model_executor/models/deepseek_v2.py, NOT the deepseek_v32 nvidia package. DeepseekV2Model is
    @support_torch_compile (V:deepseek_v2.py:1365) and the architecture is not in the breakable set
    (V:vllm/config/vllm.py:99-141), so compile is Inductor O2 with FULL_AND_PIECEWISE graphs and the pin's
    default capture rule (no CAPTURE_OVERRIDE).
  * Quantization (config.json quantization_config): compressed-tensors int4 group-32 symmetric weights on the
    routed experts only; attention, shared experts, the dense layer-0 MLP, lm_head and the vision tower are
    bf16 (ignore list). Routed experts -> CompressedTensorsWNA16MoEMethod (V:vllm/model_executor/layers/
    quantization/compressed_tensors/compressed_tensors_moe/compressed_tensors_moe.py:97-147) -> WNA16 oracle
    (V:vllm/model_executor/layers/fused_moe/oracle/int_wna16.py:165-187): FLASHINFER_TRTLLM needs SM100
    (V:.../experts/trtllm_mxint4_moe.py:45-55); prioritize_humming moves HUMMING ahead of MARLIN on sm90
    (V:vllm/model_executor/layers/quantization/utils/humming/priority.py:11-49), humming-kernels==0.1.20 is a
    hard requirement (V:requirements/cuda.txt:32-33), int4 group-32 is a supported WNA16 key
    (V:.../experts/fused_humming_moe.py:102-121,465-522); no EP -> HummingIndexedExperts ('indexed' gemm,
    V:fused_humming_moe.py:124-138,787-960): moe_align_block_size (x2 when the w2 tuning block differs),
    humming w13 then w2 kernels. Humming kernel internals are an external package not in the tree: priced
    with the vLLM Marlin MoE lowering (same int4 x bf16 mma.sync-class structure: align, w13, act, w2, sum),
    guessed=1.
  * Router: GateLinear bf16 weight with out_dtype None (no moe_router_dtype, V:deepseek_v2.py:138-148,324-329)
    -> none of the cuteDSL/fp32/cuBLAS-fp32 tiers apply, tier 7 F.linear (cuBLAS bf16)
    (V:vllm/model_executor/layers/fused_moe/router/gate_linear.py:302-400). Top-k: use_grouped_topk with
    n_group 1/topk_group 1 does NOT degenerate (routing method DeepSeekV3 vs MiniMax2 differs,
    V:.../router/router_factory.py:172-215; V:.../fused_moe/config.py:163-186) -> GroupedTopKRouter
    (fused grouped_topk kernel, 'grouped' in the MoE lowering's router).
  * Shared expert: bf16 DeepseekV2MLP, TP-sharded, reduce_results False, added inside the MoE runner on the aux
    stream when tokens <= 256 (V:deepseek_v2.py:362-375; V:.../fused_moe/runner/shared_experts.py:74-139).
    No sequence-parallel MoE (needs an all2all backend, V:vllm/config/parallel.py:990-1005; DP1 TP-only).
  * Attention: DeepseekV2MLAAttention -> MultiHeadLatentAttentionWrapper (V:deepseek_v2.py:939-1187;
    V:vllm/model_executor/layers/mla.py): fused_qkv_a_proj (replicated bf16, N = 1536 + 576), q_a_layernorm and
    kv_a_layernorm (fuse_qkv_rmsnorm False), q_b_proj (column-parallel), deepseek_yarn RoPE (custom ops off under
    Inductor -> native -> Inductor), MLA KV write (unified_mla_kv_cache_update, a split op), MLAAttention, o_proj
    (row-parallel, all-reduce).
    Backend on sm90, bf16 KV: FLASH_ATTN_MLA is first (V:vllm/platforms/cuda.py:180-188) and supports sm90 bf16
    (V:vllm/v1/attention/backends/mla/flashattn_mla.py:36-83). Its builder sets reorder_batch_threshold = 512
    ("small prefills with decode pathway", VARLEN, V:flashattn_mla.py:123-126; V:vllm/v1/attention/backends/
    utils.py:996-1066 split_decodes_and_prefills, short extends counted as decodes): every request with <= 512
    new tokens (fresh prefills included) runs the absorbed MQA path: torch.bmm W_UK_T into the q concat
    (V:vllm/model_executor/layers/attention/mla_attention.py:1521-1560), FA3 varlen with q = q_pe (64),
    q_v = q_nope-latent (512), shared latent KV (V:flashattn_mla.py:348-395), torch.bmm W_UV (_v_up_proj,
    V:mla_attention.py:1784-1830). FA3 AOT scheduler metadata (fa_aot_schedule, FA3) built in the metadata
    builder; max_num_splits 32 when decode tokens <= max capture size else 1 (V:flashattn_mla.py:140-266).
    Requests with > 512 new tokens: forward_mha (V:mla_attention.py:3541-3618): kv_b_proj up-projection of the new
    tokens, k concat, FA3 MHA prefill (MLA prefill backend on sm90 = FLASH_ATTN only, V:vllm/platforms/
    interface.py:464-520), and with a cached/computed prefix the chunked-context path (V:mla_attention.py:
    3262-3380): gather_and_maybe_dequant_cache, kv_b_proj on the context, FA3 non-causal, merge_attn_states.
    Workspace min(max(8*max_model_len, 4*max_num_seqs*block), 64Ki) = 64Ki tokens (V:mla_attention.py:2615-2640):
    one context chunk per step for context <= 64Ki tokens.
  * AR + norm: two per layer, the pin's Inductor AR+RMSNorm fusion rule (enable_allreduce_rms_fusion: TP>1,
    sm90, FlashInfer present, V:vllm/config/vllm.py:232-255) -> PIN._ar_norm_inductor.
  * Vision encoder: not on the decode path. MRV2 prepare_inputs_embeds calls execute_mm_encoder with the step's
    scheduled encoder inputs only (V:vllm/v1/worker/gpu/model_states/default.py:151-191); a text-only step
    schedules none, and gather_mm_embeddings returns early when every request is past its prompt
    (V:vllm/v1/worker/gpu/mm/encoder_runner.py:242-270). Per step it costs no device kernel beyond the token
    embedding gather (which runs eagerly via inputs_embeds, outside the compiled graph) plus a small pinned
    is_mm_embed host tensor; the pin's head_ops prices the gather at the step's graph flag (see HOOKS).
  * Sampler: generation_config.json has no sampling fields (max_length, eos only) -> gumbel default.

HOOKS (not expressible through ARCH_LAYERS; minimal override below):
  * geometry: FLASH_ATTN_MLA's reorder threshold (512) differs from the pin's q-based decode split. This plugin
    wraps PIN.geometry and, for this architecture only, adds g["mla"] = the decode-path/MHA-path split at 512.
    A generic hook would be a per-architecture `REORDER_THRESHOLD` (or geometry extra fields) in the pin.
  * embedding for inputs_embeds (multimodal) models runs eagerly (graph=0); head_ops uses the step's graph flag.
"""
from __future__ import annotations

import math

import numpy as np
import pandas as pd

PIN = globals()["PIN"]          # injected by the pin recipe's _load_plugins before exec
V = PIN.V
LM, LS = PIN.LM, PIN.LS
import lower_mla as LMLA  # noqa: E402

ARCH = "KimiK25ForConditionalGeneration"
REORDER = 512      # V:vllm/v1/attention/backends/mla/flashattn_mla.py:126
DS = "vllm/model_executor/models/deepseek_v2.py"
MLA = "vllm/model_executor/layers/attention/mla_attention.py"
FAMLA = "vllm/v1/attention/backends/mla/flashattn_mla.py"
GROUP = 32         # config.json quantization_config group_size

# int4 group-32 weights: 0.5 B + one bf16 scale per 32 (lower_moe's int4_wo assumes group 128)
LM.WB.setdefault("int4_wo_g32", 0.5 + 2.0 / GROUP)
LM.TC.setdefault("int4_wo_g32", "bf16")
LM.AB.setdefault("int4_wo_g32", 2.0)

SELFTEST_MODELS = {"kimi-k2.5": {"tp": 8, "enable_prefix_caching": True, "mm_encoder_tp_mode": "data"}}
# huggingface.co/moonshotai/Kimi-K2.5/resolve/main/generation_config.json read 2026-12-18 (x-repo-commit 94b44e57fb47;
# catalog revision 4d01dfe0332d): {"max_length": 262144, "eos_token_id": 163586}, no sampling fields.
GEN_CONFIG = {ARCH: ({}, "moonshotai/Kimi-K2.5 5431db52f431")}


# ---------------------------------------------------------------- geometry hook (reorder threshold 512)
_base_geometry = PIN.geometry


def _mla_split(batch):
    new = np.array([r[0] for r in batch], float)
    ctx = np.array([r[1] for r in batch], float)
    d = new <= REORDER
    p = ~d
    m = dict(Bd=int(d.sum()), Td=float(new[d].sum()))
    m["qd"] = int(round(new[d].mean())) if d.any() else 0
    m["ctxd"] = int(round((ctx[d] + new[d]).mean())) if d.any() else 0
    m["Bp"] = int(p.sum())
    m["Pp"] = float(new[p].sum())
    m["sqp"] = int(round(new[p].mean())) if p.any() else 0
    m["pfx"] = int(round(ctx[p].mean())) if p.any() else 0
    return m


def geometry(batch, cfg):
    g = _base_geometry(batch, cfg)
    if cfg.get("arch") == ARCH:
        g["mla"] = _mla_split(batch)
    return g


PIN.geometry = geometry


# ---------------------------------------------------------------- helpers
def _acc_frame(acc, graph, cite):
    L = acc.out()
    L["row"] = 0
    L["graph"] = int(graph)
    L["guessed"] = np.maximum(L["guessed"].astype(int), PIN.LIBREF_GAP)
    L["cite"] = L["cite"].astype(str) + "; " + cite
    return L


def _mla_view(v):
    """The 512-threshold split for the target pass; drafter views (none here) fall back to the pin split."""
    m = v.get("mla")
    if m is not None:
        return m
    return dict(Bd=v["Bd"], Td=v["Td"], qd=v["qd"], ctxd=v["ctxd"], Bp=v["Bp"], Pp=v["Pp"], sqp=v["sqp"], pfx=v["pfx"])


# ---------------------------------------------------------------- the layer builder
def layers_kimi_k25(graph, cfg, kind):
    H, tp, c = cfg["H"], cfg["tp"], cfg["config"]
    att = graph.node(kind, op="Attention")
    HQ = att["n_q"]
    Hl = HQ // tp
    lat, rope = att["kv_lora_rank"], att["qk_rope_head_dim"]
    nope, vd, ql = int(c["qk_nope_head_dim"]), int(c["v_head_dim"]), int(c["q_lora_rank"])
    qk = nope + rope
    cap = cfg["max_capture"]
    T_ = lambda v: (v["Tg"], v["graph"])
    gemm = PIN.gemm
    ew = PIN.ew
    ops = {}

    ops["ar_norm"] = (T_, lambda k: PIN._ar_norm_inductor(k, H, tp, 2))
    # fused_qkv_a_proj: replicated bf16 [q_lora | kv_lora + rope] (V:deepseek_v2.py:991-1005; mla.py forward)
    ops["fused_qkv_a_proj"] = (T_, lambda k: gemm(k[0], ql + lat + rope, H, "bf16", V + DS + ":991-1005", k[1]))
    # q_a_layernorm + kv_a_layernorm on the split output; RMSNorm custom op off under Inductor -> one fused
    # Inductor kernel (fusion of the two guessed)
    ops["qkv_a_norms"] = (T_, lambda k: ew("q_kv_a_rmsnorm_inductor", k[0] * (ql + lat), k[0] * (ql + lat) * 2,
                                           k[0] * (ql + lat) * 2, V + "vllm/model_executor/layers/mla.py (fuse_qkv_rmsnorm False)",
                                           cc=5, guessed=1, graph=k[1]))
    ops["q_b_proj"] = (T_, lambda k: gemm(k[0], Hl * qk, ql, "bf16", V + DS + ":1018-1027", k[1]))
    # deepseek_yarn RoPE on q_pe (Hl heads) and k_pe (1): native -> Inductor
    ops["rope"] = (T_, lambda k: ew("rope_deepseek_yarn_inductor", k[0] * (Hl + 1) * rope,
                                    k[0] * (Hl + 1) * rope * 2 + k[0] * rope * 4, k[0] * (Hl + 1) * rope * 2,
                                    V + "vllm/model_executor/layers/rotary_embedding/deepseek_scaling_rope.py:115-135 (native under Inductor)",
                                    cc=4, guessed=1, graph=k[1]))
    # MLA KV write: concat_and_cache_mla of [kv_c_normed | k_pe] (576 bf16) per token (split op)
    ops["kv_write"] = (lambda v: (int(v["T"]), v["agraph"]),
                       lambda k: PIN.LA.kv_store(PIN.R0, tokens=np.array([k[0]]), Hkv=1, d=lat + rope, dv=0, elem_kv=2,
                                                 name="concat_and_cache_mla", cite=V + MLA + ":916-958 (unified_mla_kv_cache_update)").assign(graph=k[1]))

    # ---- absorbed MQA path (requests with <= 512 new tokens)
    def dec_key(v):
        m = _mla_view(v)
        if not m["Bd"]:
            return None
        return (m["Bd"], max(1, int(round(m["Td"] / m["Bd"]))), m["ctxd"], int(m["Td"]), v["agraph"])

    def dec(k):
        b, q, sk, td, gph = k
        tok = b * q
        parts = [PIN.bmm_bf16(Hl, tok, lat, nope, "bmm_w_uk_t", V + MLA + ":1521-1560 (torch.bmm into the q concat)", gph),
                 ew("q_pe_concat", tok * Hl * rope, tok * Hl * rope * 2, tok * Hl * rope * 2, V + MLA + ":1539-1560", cc=1, graph=gph)]
        acc = LMLA.Acc()
        rows = np.array([0])
        A = lambda x: np.array([x], float)
        # metadata: get_scheduler_metadata in the builder (eager, outside the graph)
        LMLA.tiny(acc, rows, "fa3_mla.prepare_varlen_aot", V + FAMLA + ":178-202,234-262", graph=0, dep=2.0)
        splits_cap = 32 if td <= cap else 1          # V:flashattn_mla.py:227-232
        LMLA.fa3_mla_absorbed(acc, rows, B=A(b), H=A(Hl), Lq=A(q), Lk=A(sk), causal=True, splits_cap=splits_cap,
                              prepare=False, graph=gph, kv_bytes=2, name="fa3_mla_absorbed",
                              cite=V + FAMLA + ":348-395 (flash_attn_varlen_func q_v=q_nope); VFA@8bfb566")
        parts.append(_acc_frame(acc, gph, V + FAMLA + ":123-126,227-232"))
        parts.append(PIN.bmm_bf16(Hl, tok, vd, lat, "bmm_w_uv", V + MLA + ":1784-1830 (_v_up_proj torch.bmm)", gph))
        return PIN._cat(parts, gph)
    ops["mla_decode"] = (dec_key, dec)

    # ---- MHA prefill path (requests with > 512 new tokens)
    def pre_key(v):
        m = _mla_view(v)
        if not m["Bp"]:
            return None
        return (m["Bp"], m["sqp"], m["pfx"])

    def pre(k):
        b, sq, pfx = k
        P = b * sq
        C = V + MLA + ":3541-3618 (forward_mha)"
        parts = [gemm(P, Hl * (nope + vd), lat, "bf16", C + " kv_b_proj new tokens", 0),
                 ew("concat_k_nope_k_pe", P * Hl * qk, P * Hl * (nope + rope) * 2, P * Hl * qk * 2, C, cc=1, graph=0)]
        acc = LMLA.Acc()
        rows = np.array([0])
        A = lambda x: np.array([x], float)
        LMLA.fa3_mha_prefill(acc, rows, B=A(b), H=A(Hl), L=A(sq), graph=0, name="fa3_prefill_192_128",
                             cite=V + "vllm/v1/attention/backends/mla/prefill/flash_attn.py; vllm/platforms/interface.py:464-520 (sm90 -> FLASH_ATTN)")
        if pfx > 0:
            Cc = V + MLA + ":3262-3380 (_compute_prefill_context, one chunk <= 64Ki)"
            Ct = b * pfx
            LMLA.elementwise(acc, rows, "gather_and_maybe_dequant_cache", A(Ct * (lat + rope)), A(Ct * (lat + rope) * 2 * 2), Cc, graph=0)
            # FA3 non-causal over the context, d 192 / dv 128, MHA, returns LSE
            LMLA.attn_tiles(acc, rows, "fa3_prefill_context_192_128", B=A(b), Hk=A(Hl), G=np.ones(1), Lq=A(sq), Lk=A(pfx),
                            dqk=qk, dv=vd, BM=128, BN=128, packed=False, causal=False,
                            kv_row_bytes=(qk + vd) * 2, q_bytes=2, tc="bf16", splits=np.ones(1),
                            cite=Cc + "; FA3 hdim192 tile (lower_mla)", graph=0, guessed=1, persistent=1, ilp=2.0)
            LMLA.elementwise(acc, rows, "merge_attn_states", A(P * Hl * vd), A(P * Hl * (vd * 2 * 2 + 8) + P * Hl * vd * 2),
                             V + "vllm/v1/attention/ops/merge_attn_states.py", graph=0, ops=6.0, sfu=1.0)
        fa = _acc_frame(acc, 0, C)
        parts.append(fa)
        if pfx > 0:
            Ct = b * pfx
            parts.insert(2, gemm(Ct, Hl * (nope + vd), lat, "bf16", V + MLA + ":3343-3346 kv_b_proj context", 0))
            parts.insert(3, ew("concat_k_nope_k_pe_ctx", Ct * Hl * qk, Ct * Hl * (nope + rope) * 2, Ct * Hl * qk * 2,
                               V + MLA + ":3351", cc=1, graph=0))
        else:
            parts.append(ew("prefill_out_copy", P * Hl * vd, P * Hl * vd * 2, P * Hl * vd * 2, C + " (output.copy_)", cc=1, graph=0))
        return PIN._cat(parts, 0)
    ops["mla_prefill"] = (pre_key, pre)

    ops["o_proj"] = (T_, lambda k: gemm(k[0], H, Hl * vd, "bf16", V + DS + ":1045-1052", k[1]))

    ex = graph.node(kind, role="experts")
    if ex is not None:
        E, K8, I = ex["experts"], ex["top_k"], ex["n"]
        sg = graph.node(kind, role="shared_gate_up")
        Is = sg["n"] // 2
        ops["router"] = (T_, lambda k: gemm(k[0], E, H, "bf16", V + "vllm/model_executor/layers/fused_moe/router/gate_linear.py:302-400 (tier 7 F.linear, out_dtype None)", k[1]))

        def moe(k):
            L = PIN._moe_frame(k[0], "vllm_compressedtensorswna16moe_marlin_marlinexperts", "int4_wo_g32", H, I, E, K8,
                               cfg["moe_tp"], cfg["ep"], k[1],
                               V + "vllm/model_executor/layers/fused_moe/oracle/int_wna16.py:165-187; quantization/utils/humming/priority.py:11-49; "
                               "experts/fused_humming_moe.py:787-960 (HummingIndexedExperts; humming kernels priced as Marlin)",
                               guessed=1)
            return L
        ops["moe"] = (T_, moe)

        def shared(k):
            T, gph = k
            L = PIN._cat([gemm(T, 2 * Is // tp, H, "bf16", V + DS + ":362-375 (shared expert, bf16)", gph),
                          ew("silu_and_mul_inductor", T * Is / tp, T * 2 * Is / tp * 2, T * Is / tp * 2, V + DS + ":247-292", cc=4, sfu=1, graph=gph),
                          gemm(T, H, Is // tp, "bf16", V + DS + ":247-292", gph)], gph)
            L["stream"] = 1 if T <= 256 else 0        # V:.../fused_moe/runner/shared_experts.py:74-139
            return L
        ops["shared_expert"] = (T_, shared)
    else:
        gu = graph.node(kind, role="mlp_gate_up")
        Id = gu["n"] // 2
        ops["mlp"] = (T_, lambda k: PIN._cat([gemm(k[0], 2 * Id // tp, H, "bf16", V + DS + ":247-292 (dense layer 0, bf16)", k[1]),
                                              ew("silu_and_mul_inductor", k[0] * Id / tp, k[0] * 2 * Id / tp * 2, k[0] * Id / tp * 2, V + DS, cc=4, sfu=1, graph=k[1]),
                                              gemm(k[0], H, Id // tp, "bf16", V + DS + ":247-292", k[1])], k[1]))
    return ops


ARCH_LAYERS = {ARCH: layers_kimi_k25}
