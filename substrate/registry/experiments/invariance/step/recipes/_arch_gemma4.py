"""Gemma 4 dense text tower (Gemma4ForConditionalGeneration) at the pin, vllm@3b3ffc977c2a, H200 sm90.

Model: gemma-4-31b-it-fp8-dynamic (RedHatAI/gemma-4-31B-it-FP8-dynamic): 50 sliding layers (d 256, Hq 32 / Hkv 16,
window 1024) + 10 full layers (d 512, Hq 32 / Hkv 4, attention_k_eq_v), compressed-tensors W8A8 FP8 (per-channel
weight, dynamic per-token activation), lm_head tied to the bf16 embedding, final_logit_softcapping 30. Serve:
TP 1, --kv-cache-dtype fp8, everything else at pin defaults.

Code read at the pin (V = vllm@3b3ffc977c2a:, VFA = vllm-flash-attn@8bfb5666d315, the pin's FA build,
V:cmake/external_projects/vllm_flash_attn.cmake:41-42; FA4 cute DSL installed by :84-115):

* Model: V:vllm/model_executor/models/gemma4.py. Whole Gemma4Model under torch.compile (support_torch_compile
  unless kv_sharing_fast_prefill, :1172-1175) -> Inductor O2 with piecewise splits at attention + KV update.
  Attention (:454-688): one QKVParallelLinear (k_eq_v full layers load K into both K and V slots, so N = (Hq+2Hkv)*d
  on every layer, :494-525,664-668), q_norm / k_norm / v_norm (RMSNorm, v without weight) and neox RoPE, then
  Attention(q, k, v) (:593-604,654-688); scaling 1.0. Decoder (:840-905): input_norm -> attn -> post_attn_norm ->
  fused add + pre_ffn_norm -> MLP (gate_up, gelu_tanh*mul, down; :310-341) -> post_ffn_norm -> + residual ->
  * layer_scalar. enable_moe_block False, hidden_size_per_layer_input 0 (no PLE), num_kv_shared_layers 0.
  Norms are native RMSNorm (custom ops off under Inductor, V:vllm/config/vllm.py:210-229 enable_norm_fusion /
  enable_act_fusion false) -> Inductor generates the norm+quant and act+quant kernels.
* Linear: compressed-tensors W8A8 FP8 dynamic per-token (V:vllm/model_executor/layers/quantization/
  compressed_tensors/schemes/compressed_tensors_w8a8_fp8.py:40-79,147) -> init_fp8_linear_kernel ->
  _POSSIBLE_FP8_KERNELS[CUDA] = [FlashInferFP8ScaledMM (cc >= 100 only, scaled_mm/flashinfer.py:39-65),
  CutlassFP8ScaledMMLinearKernel, ...] (V:vllm/model_executor/kernels/linear/__init__.py:491-500,778-850;
  Humming only reorders ahead of Marlin, quantization/utils/humming/priority.py:26-49) -> CUTLASS c3x scaled_mm
  (lowering/vllm_fp8_linear.py configs at vllm 0.31.0 / CUTLASS v4.7.1, the pin's CUTLASS: LIBREF_GAP).
  lm_head / embed_tokens ignored by the checkpoint quant -> bf16 F.linear.
* Attention backend: Gemma4Config.verify_and_update_config (V:vllm/model_executor/models/config.py:571-636) sees
  head dims {256, 512}, FA4 supported on sm90 (VFA flash_attn_interface.py:72-86, V:vllm/vllm_flash_attn/
  flash_attn_interface.py) -> attention_config.flash_attn_version = 4, backend left None. The model is an mm-prefix
  LM (use_bidirectional_attention 'vision', V:vllm/transformers_utils/model_arch_config_convertor.py:819-826), so
  sm90 puts TRITON_FLASH_ATTN first (V:vllm/platforms/cuda.py:166-176): composite Triton (image-mask batches) +
  FlashAttention (causal), V:vllm/v1/attention/backends/triton_flash_attn.py:19-72. Text batches route to the
  causal child (MMPrefixAttentionRouting.select, V:vllm/v1/attention/backends/composite.py:23-52,87-116) = FA4:
  - d 256 sliding, fp8 KV: SM90 native FP8 (query fp8-quantized in the Attention layer, V:vllm/model_executor/
    layers/attention/attention.py:512-529,566-575; FA4_SM90_FP8_HEAD_SIZES, V:vllm/v1/attention/backends/
    fa_utils.py:13-15). Tile (64,64) when max_q*G <= 64 else (128,64) (VFA:flash_attn/cute/config.py:296-323).
  - d 512 full, fp8 KV: SM90 fp8_kv_dequant path, bf16 Q, page 64 == tile_n 64 (V:flash_attn.py:427-455,1279-1287;
    VFA config.py:278-279; interface.py:1100-1114); FP8 WGMMA for both MMAs (VFA flash_fwd_sm90.py:182-215,
    mma_dtype = kv_dtype), atom_layout_n 2 -> both MMA WGs compute S (qk_mult 2, as lower_attention.lower_vllm_fa4).
  - splits: FA4-only builders never set AOT metadata, so max_num_splits = 0 -> FA4 heuristic
    num_splits_heuristic (V:flash_attn.py:844-857,1048-1066; VFA config.py:194-211,1426-1459; native-fp8 clamp
    :1451-1459; two-CTA rule fits only hdim_v <= 128, :326-341).
  - descales: uncalibrated scale 1.0 -> no descale copy kernels (V:flash_attn.py:1311-1330).
  - KV write: reshape_and_cache_flash fp8 (do_kv_cache_update, V:flash_attn.py:1572-1610), a splitting op.
  - cudagraph support = min(Triton, FA ALWAYS, routing UNIFORM_SINGLE_TOKEN_DECODE since every sliding layer
    clamps its window, composite.py:104-112) -> FULL graphs for uniform 1-token decode, PIECEWISE otherwise:
    the pin's default capture rule holds (no CAPTURE_OVERRIDE).
* Logits: LogitsProcessor(soft_cap=30) (gemma4.py:1665-1670) -> eager in-place div_ / tanh_ / mul_ over the logits
  (V:vllm/model_executor/layers/logits_processor.py:239-244): added to the head stage by wrapping PIN.head_ops.
* Sampler: generation_config top_k 64, top_p 0.95 -> FlashInfer top-k/top-p path.
* Vision encoder: not on the decode path; a text-only request runs no encoder op (encoder runs only for steps
  scheduling image tokens), so it costs nothing per text step.
"""
from __future__ import annotations

import math

import numpy as np
import pandas as pd

V = PIN.V  # noqa: F821  (PIN is injected by vllm-0.35.0.py:_load_plugins)
LA, LG, launch = PIN.LA, PIN.LG, PIN.launch  # noqa: F821
R0, SMS, _cat, ew = PIN.R0, PIN.SMS, PIN._cat, PIN.ew  # noqa: F821
M_ = "vllm/model_executor/models/gemma4.py"
VFA = "vllm-fa@8bfb5666d315:flash_attn/cute/"

SELFTEST_MODELS = {"gemma-4-31b-it-fp8-dynamic": {"tp": 1, "kv_cache_dtype": "fp8"}}
GEN_CONFIG = {"Gemma4ForConditionalGeneration": (
    {"temperature": 1.0, "top_p": 0.95, "top_k": 64},
    "RedHatAI/gemma-4-31B-it-FP8-dynamic@d4ab4f579dd3 d4226bbe3117")}


# ---------------------------------------------------------------- FP8 per-token x per-channel CUTLASS GEMM
def gemm_fp8_tok(M, N, K, cite, graph=1, fused_quant=True):
    """CutlassFP8ScaledMMLinearKernel (c3x scaled_mm sm90). fused_quant: the dynamic per-token activation quant
    is fused by Inductor into the producing norm / activation kernel, so the lowering's standalone act_quant
    launches are dropped (their bytes are priced in that kernel)."""
    d = pd.DataFrame({"m": [int(max(M, 1))], "n": [int(N)], "k": [int(K)], "gemm_dtype": "fp8",
                      "kernel_source": "CutlassFP8ScaledMMLinearKernel", "collection": PIN.GEMM_COLL,  # noqa: F821
                      "fw": "vllm", "version": "0.31.0"})
    L = LG.gemm(d)
    if fused_quant:
        L = L[~L["name"].isin(["act_quant", "quant_extra_launch"])].reset_index(drop=True)
    L["guessed"] = np.maximum(L["guessed"], PIN.LIBREF_GAP)  # noqa: F821
    L["cite"] = L["cite"].astype(str) + "; " + cite + "; " + V + "vllm/model_executor/kernels/linear/__init__.py:491-500"
    L["graph"] = graph
    return L


# ---------------------------------------------------------------- FA4 sm90 (one varlen call per layer)
def _fa4_call(maxq, maxk, Btot, Hq, Hk, d, W, native):
    """Call-wide FA4 choices: tile, pack, splits (VFA config.py:238-279,296-323,1395-1462)."""
    g = Hq // Hk
    local = W > 0 and maxk > W
    if native:
        tm, tn = (64, 64) if maxq * g <= 64 else (128, 64)
    else:
        tm, tn = (64, 64) if d > 256 else (128, 64 if local else 80)
    pack = g > 1
    loaded = min(maxk, (W - 1) + 0 + 1 + tm) if local else maxk
    mblk = -(-(maxq * (g if pack else 1)) // tm)
    total_mblocks = Btot * Hk * (1 if pack else g) * mblk
    nblk = -(-loaded // tn)
    if nblk <= 4 or total_mblocks == 0:
        s = 1
    else:
        s = max(1, min(SMS // total_mblocks, 128, nblk))
    if native and s > 1:
        s = min(s, max(1, nblk), max(1, SMS // max(1, total_mblocks)))
    return tm, tn, pack, s, local


def fa4_launches(b, sq, sk, call, Hq, Hk, d, W, native, cite, graph):
    if b <= 0:
        return []
    tm, tn, pack, s, local = call
    wl = (W - 1) if (local and W - 1 < sk - 1) else -1
    causal = sq > 1 and wl < 0
    A = lambda v: np.array([v])
    nwg = tm // 64 * (2 if d > 256 else 1)   # VFA config.py:526-528
    units = b * (Hk if pack else Hq) * (-(-(sq * (Hq // Hk if pack else 1)) // tm)) * s
    waves = math.ceil(units / SMS)
    f = LA.fa_core(R0, b=A(b), sq=A(sq), sk=A(sk), H=A(Hq), Hkv=A(Hk), d=A(d), dv=A(d), causal=A(causal), wl=A(wl),
                   elem_q=A(1 if native else 2), elem_kv=A(1), BM=A(tm), BN=A(tn), pack=A(pack), splits=A(s),
                   name="fa4_fwd_sm90_" + ("native_fp8" if native else "fp8kv_dequant"), d_mma=A(d), dv_mma=A(d),
                   occ=1.0, persistent=False, qk_mult=2.0 if d > 256 else 1.0, ilp=float(max(nwg, 1)),
                   tc_fp8=A(True), dep=3.0 * waves if d > 256 else 3.0, guessed=1,
                   cite=VFA + ("config.py:296-323 (native fp8 tile); flash_fwd_sm90.py:115-119 (V transposed in producer)"
                               if native else "config.py:278-279; flash_fwd_sm90.py:108-111,182-215 (fp8 WGMMA, atom_layout_n 2)")
                   + "; " + cite)
    out = [f]
    if s > 1:
        out.append(LA.fa3_combine(R0, rows_q=A(b * sq), H=A(Hq), dv=A(d), splits=A(s),
                                  cite=VFA + "flash_fwd_combine.py (FA4 combine; tile guessed as FA3's)"))
    for x in out:
        x["graph"] = graph
        x["guessed"] = 1
    return out


def _attn_ops(Hq, Hk, D, W, native, cite):
    """kv_write + one FA4 call priced as a decode group and a prefill group sharing the call's tile/splits."""
    def kvw(k):
        T, gph = k
        return LA.kv_store(R0, tokens=np.array([T]), Hkv=Hk, d=D, dv=D, elem_kv=1, name="reshape_and_cache_flash_fp8",
                           cite=V + "vllm/v1/attention/backends/flash_attn.py:1572-1610; csrc/cache_kernels.cu").assign(graph=gph)

    def call_of(v):
        maxq = max(v["qd"] if v["Bd"] else 0, v["sqp"] if v["Bp"] else 0, 1)
        maxk = max(v["ctxd"] if v["Bd"] else 0, v["skp_max"] if v["Bp"] else 0, 1)
        return _fa4_call(int(maxq), int(maxk), int(v["B"]), Hq, Hk, D, W, native)

    def dec(k):
        b, q, sk, call, gph = k
        return _cat(fa4_launches(b, q, sk, call, Hq, Hk, D, W, native, cite, gph), gph)

    def pre(k):
        b, sq, sk, call = k
        return _cat(fa4_launches(b, sq, sk, call, Hq, Hk, D, W, native, cite, 0), 0)
    return {"kv_write": (lambda v: (int(v["T"]), v["agraph"]), kvw),
            "attn_decode": (lambda v: (v["Bd"], v["qd"], v["ctxd"], call_of(v), v["agraph"]) if v["Bd"] else None, dec),
            "attn_prefill": (lambda v: (v["Bp"], v["sqp"], v["skp"], call_of(v)) if v["Bp"] else None, pre)}


# ---------------------------------------------------------------- the layer
def layers_gemma4(graph, cfg, kind):
    H, tp, c = cfg["H"], cfg["tp"], cfg["config"]
    if tp != 1:
        raise SystemExit("recipe vllm-0.35.0 / gemma4: only TP 1 analysed")
    if not cfg["kv8"]:
        raise SystemExit("recipe vllm-0.35.0 / gemma4: only kv_cache_dtype fp8 analysed (bf16 KV runs FA3/FA4 mix)")
    att = graph.node(kind, op="Attention")
    HQ, HKV, D = att["n_q"], att["n_kv"], att["d_h"]
    W = int(att.get("window", 0) or 0)
    sliding = W > 0
    Hq, Hk = HQ // tp, max(HKV // tp, 1)
    qkv = graph.node(kind, role="qkv_proj")
    gu = graph.node(kind, role="mlp_gate_up")
    dn = graph.node(kind, role="mlp_down")
    I = gu["n"] // 2
    native = D <= 256          # FA4_SM90_FP8_HEAD_SIZES; d 512 -> fp8_kv_dequant with bf16 Q
    rot = D if sliding else int(D * float(c.get("rope_parameters", {}).get("full_attention", {}).get("partial_rotary_factor", 1.0)))
    T_ = lambda v: (v["Tg"], v["graph"])
    ops = {}
    # previous layer's post_ffn_norm + residual add + layer_scalar, this layer's input_norm + fp8 per-token quant:
    # one Inductor reduction kernel (grouping guessed; V:M_:840-905)
    ops["norm_add_quant_in"] = (T_, lambda k: ew("inductor_postffn_add_scalar_inputnorm_fp8quant", k[0] * H,
                                                 k[0] * H * 4, k[0] * H * 3 + k[0] * 4,
                                                 V + M_ + ":840-905 (Inductor fusion grouping guessed)", cc=12, guessed=1, graph=k[1]))
    ops["qkv_proj"] = (T_, lambda k: gemm_fp8_tok(k[0], qkv["n"], qkv["k"], V + M_ + ":511-525", k[1]))
    # q_norm/k_norm/v_norm + RoPE (+ static per-tensor fp8 query quant on the native-fp8 layers): Inductor
    # kernels, priced as a q kernel and a k/v kernel (count guessed)
    def qkvnorm(k):
        T, gph = k
        qn, kvn = T * Hq * D, T * 2 * Hk * D
        C = V + M_ + ":654-688; vllm/model_executor/layers/attention/attention.py:566-575 (query_quant)"
        return _cat([ew("inductor_qnorm_rope" + ("_fp8quant" if native else ""), qn, qn * 2 + T * rot * 4,
                        qn * (1 if native else 2), C, cc=10, guessed=1, graph=gph),
                     ew("inductor_kvnorm_rope", kvn, kvn * 2 + T * rot * 4, kvn * 2, C, cc=10, guessed=1, graph=gph)], gph)
    ops["qkv_norm_rope"] = (T_, qkvnorm)
    ops.update(_attn_ops(Hq, Hk, D, W, native, V + "vllm/v1/attention/backends/flash_attn.py:1440-1566; "
                         "triton_flash_attn.py:63-72 (causal child)"))
    # o_proj: the attention output leaves a splitting op, so its per-token quant is a standalone Inductor kernel
    ops["o_proj"] = (T_, lambda k: gemm_fp8_tok(k[0], H, Hq * D, V + M_ + ":532-538", k[1], fused_quant=False))
    ops["norm_add_quant_mid"] = (T_, lambda k: ew("inductor_postattn_norm_add_preffn_norm_fp8quant", k[0] * H,
                                                  k[0] * H * 4, k[0] * H * 3 + k[0] * 4,
                                                  V + M_ + ":862-867 (fused add + RMSNorm; Inductor grouping guessed)",
                                                  cc=12, guessed=1, graph=k[1]))
    ops["gate_up_proj"] = (T_, lambda k: gemm_fp8_tok(k[0], gu["n"], gu["k"], V + M_ + ":310-341", k[1]))
    ops["gelu_mul_quant"] = (T_, lambda k: ew("inductor_gelu_tanh_mul_fp8quant", k[0] * I, k[0] * 2 * I * 2,
                                              k[0] * I + k[0] * 4, V + "vllm/model_executor/layers/activation.py:848,857 "
                                              "(GeluAndMul tanh, native under Inductor)", cc=14, sfu=1, guessed=1, graph=k[1]))
    ops["down_proj"] = (T_, lambda k: gemm_fp8_tok(k[0], dn["n"], dn["k"], V + M_ + ":310-341", k[1]))
    return ops


ARCH_LAYERS = {"Gemma4ForConditionalGeneration": layers_gemma4}


# ---------------------------------------------------------------- head extra: final logit soft-cap
_prev_head_ops = PIN.head_ops  # noqa: F821


def _head_ops_gemma4(graph, cfg, stage="head", view=lambda g: g, rows_fn=None, sampler=True):
    out = _prev_head_ops(graph, cfg, stage=stage, view=view, rows_fn=rows_fn, sampler=sampler)
    cap = (cfg.get("config") or {}).get("final_logit_softcapping")
    if cfg.get("arch") != "Gemma4ForConditionalGeneration" or not cap:
        return out
    Vv = cfg["V"]
    rf = rows_fn or (lambda v: v["B"] if cfg["spec_k"] == 0 else v["Bd"] * v["qd"] + v["Bp"])
    C = V + "vllm/model_executor/layers/logits_processor.py:239-244 (in-place div_/tanh_/mul_, eager)"

    def soft(k):
        r = k[0]
        BV = r * Vv
        return _cat([ew("logits_div", BV, BV * 2, BV * 2, C, cc=1, graph=0),
                     ew("logits_tanh", BV, BV * 2, BV * 2, C, cc=4, sfu=1, graph=0),
                     ew("logits_mul", BV, BV * 2, BV * 2, C, cc=1, graph=0)], 0)
    out.append(PIN.Op(f"{stage}/logit_softcap", stage, PIN._view_key(view, lambda v: (int(rf(v)),)), soft))  # noqa: F821
    return out


PIN.head_ops = _head_ops_gemma4  # noqa: F821
