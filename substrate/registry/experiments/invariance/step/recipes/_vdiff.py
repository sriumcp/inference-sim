"""Shared version-diff overrides for vLLM 0.20.2 / 0.21.0 / 0.22.0 / 0.25.1 against the pin recipe
(recipes/vllm-0.35.0.py, vllm@3b3ffc977c2a). Not a recipe itself (leading underscore: the pin's plugin loader only
globs _arch_*.py). A version recipe calls `build(globals(), "<ver>")`.

Every override cites T:<path>:<lines> at the tag (T = vllm@v<ver>, per-tag line numbers in FACTS) and P:<path>:<lines>
at the pin (P = vllm@3b3ffc977c2a). Diffs were derived with `git diff v<ver> 3b3ffc977c2a -- <path>` / `git show
v<ver>:<path>` on the paths each op dispatches through (code analysis 2026-12-18). Nothing is fitted; choices not read
from code carry guessed=1 and are listed in GUESSED_V.

What is the SAME at all four tags as at the pin (checked, no override):
  * batch defaults 8192 / 1024 on H200 (T:vllm/engine/arg_utils.py ~2208-2226 / 2311-2329 / 2426-2444; P:3057-3086)
  * async scheduling None -> True with the mp executor (T:vllm/config/vllm.py FACTS["async"]; P:vllm/config/vllm.py:1864-1891)
  * sm90 non-MLA attention priority FLASH_ATTN > FLASHINFER (T:vllm/platforms/cuda.py:_get_backend_priorities; P:cuda.py:74-84)
  * FA3 split rule (max_num_splits = flash_attn_max_num_splits_for_cuda_graph when full graphs and tokens <= max
    capture size; AOT off with two sliding-window configs) (T:vllm/v1/attention/backends/flash_attn.py:349-375,408-443
    at 0.20.2; P:flash_attn.py:871-905,975-1008)
  * FlashInfer AR+RMSNorm fusion limits sm90 {2:64, 4:2, 8:0.5} MB and enablement (TP>1, sm90, FlashInfer, DP1)
    (T:vllm/compilation/passes/fusion/allreduce_rms_fusion.py FACTS["fi_ar"]; T:vllm/config/vllm.py:119-139 at 0.20.2);
    custom-AR size table (T:vllm/distributed/device_communicators/all_reduce_utils.py:31-60)
  * Hopper block-fp8 MoE: EP>1 -> FLASHINFER_CUTLASS else TRITON (T:.../fused_moe/oracle/fp8.py FACTS["fp8moe"];
    P:oracle/fp8.py:128-138)
  * fp8 block linear priority FlashInfer-DeepGEMM(M<32 swapAB) > DeepGEMM > CUTLASS > Marlin > Triton
    (T:vllm/model_executor/kernels/linear/__init__.py FACTS["fp8lin"]; P:kernels/linear/__init__.py:528-540)
"""
from __future__ import annotations

import importlib.util
import math
import os
import sys

import numpy as np
import pandas as pd

HERE = os.path.dirname(os.path.abspath(__file__))
P = "vllm@3b3ffc977c2a:"

# ---------------------------------------------------------------------------------------------- per-tag facts
# line numbers read with `git show v<ver>:<path> | grep -n` (2026-12-18); vfa = the vllm-flash-attn GIT_TAG of
# T:cmake/external_projects/vllm_flash_attn.cmake:42
FACTS = {
    "0.20.2": dict(commit="bc150f5029", vfa="vllm-fa@f5bc33c", cg=(1423, 1592), asyn=(798, 838), disp=(165, 217), v2env=(1687, 1689),
                   fi_samp=(717, 721, False), gmr=(1602, 1776, 2087, 3329), samp=(68, 232), topk=(94, 115, 325, 349, 245),
                   mx_marlin=(384, 392), mx_round=(513, 518), mx_method=143, mx_env=(1203, 1205), gpt_cap=(159, 171),
                   fp8lin=188, cutlass=(177, 257), fp8moe=(60, 98), fwdqk=82, f32=(514, 123), fi_ar=59, mm2=(115, 139),
                   mm2qk=234, fi_tc=799, kimi_moe=(96, 125)),
    "0.21.0": dict(commit="ad7125a431", vfa="vllm-fa@f5bc33c", cg=(1476, 1645), asyn=(844, 884), disp=(165, 217), v2env=(1711, 1713),
                   fi_samp=(726, 730, True), gmr=(1641, 1815, 2126, 3397), samp=(68, 232), topk=(111, 132, 385, 409, 305),
                   mx_marlin=(421, 429), mx_round=(569, 574), mx_method=143, mx_env=(1212, 1214), gpt_cap=(159, 171),
                   fp8lin=189, cutlass=(215, 299), fp8moe=(61, 100), fwdqk=102, f32=(520, 124), fi_ar=66, mm2=(116, 140),
                   mm2qk=247, fi_tc=810, kimi_moe=(96, 125)),
    "0.22.0": dict(commit="0b3ba88f16", vfa="vllm-fa@bce2942", cg=(1597, 1766), asyn=(935, 975), disp=(170, 222), v2env=None,
                   fi_samp=(818, 822, True), gmr=(1691, 1863, 2183, 3481), samp=(67, 238), topk=(111, 132, 395, 419, 311),
                   mx_marlin=(525, 533), mx_round=(665, 670), mx_method=142, mx_env=(1328, 1333), gpt_cap=(158, 170),
                   fp8lin=293, cutlass=(257, 341), fp8moe=(58, 97), fwdqk=102, f32=(588, 127), fi_ar=70, mm2=(116, 140),
                   mm2qk=247, fi_tc=810, kimi_moe=(96, 125)),
    "0.25.1": dict(commit="752a3a5044", vfa="vllm-fa@2c839c3", cg=(1669, 1833), asyn=(992, 1040), disp=(166, 218), v2env=None,
                   fi_samp=(808, 812, True), gmr=(1738, 1914, 2238, 3596), samp=(72, 243), topk=(123, 147, 446, 471, 345),
                   mx_marlin=None, mx_round=None, mx_method=141, mx_env=None, gpt_cap=(366, 378),
                   fp8lin=352, cutlass=(265, 337), fp8moe=(69, 122), fwdqk=None, f32=(571, 144), fi_ar=90, mm2=None,
                   mm2qk=None, fi_tc=981, kimi_moe=None),
}

GUESSED_V = """
- MRV1 host op counts: the pin's MRV2 HOST_COUNTS are kept (MRV1 _prepare_inputs/_update_states numpy work not counted)
- MRV1 prepare_inputs H2D copies priced as 8 eager memcpy launches; block-table width from max_model_len (8192 if unset)
- 0.20.2 Triton top-k/top-p mask kernel (apply_top_k_top_p_triton) priced as 4 passes over the fp32 row
- FLASHINFER attention (MiniMax-M2.5 TP4 cells): priced with the FA3 lowering (no FlashInfer FA2/decode lowering), plus a
  host plan() term of 15 + 0.5/request framework ops
- gpt-oss Marlin MXFP4 MoE: Marlin lowering at the v0.24 structure (0.20-0.22 code not diffed kernel-for-kernel), hidden
  pad 2880->3072 and output slice priced as two elementwise copies
- MiniMax-M2.5 fp32 router (ReplicatedLinear, cuBLAS SGEMM / TF32): coarse tile model
- Kimi-K2.5 Marlin WNA16 MoE: Marlin lowering at the v0.24 structure
"""


def _f(ver, key):
    return FACTS[ver][key]


# ---------------------------------------------------------------------------------------------- loading
def load_base(ver):
    """Load the pin recipe as a fresh module registered under a version-specific name (its _arch_ plugins reach it
    through sys.modules[__name__])."""
    path = os.path.join(HERE, "vllm-0.35.0.py")
    name = "recipe_vllm_0_35_0_base_for_" + ver.replace(".", "_")
    spec = importlib.util.spec_from_file_location(name, path)
    mod = importlib.util.module_from_spec(spec)
    sys.modules[name] = mod
    spec.loader.exec_module(mod)
    return mod


def _env(serve):
    e = dict(serve.get("env") or {})
    return {str(k): str(v) for k, v in e.items()}


def _flag(env, name, default):
    v = env.get(name)
    if v is None:
        return default
    return v.strip().lower() in ("1", "true", "yes", "on")


def _pass_config(serve):
    pc = {}
    cc = serve.get("compilation_config") or {}
    if isinstance(cc, dict):
        pc.update(cc.get("pass_config") or {})
    pc.update(serve.get("pass_config") or {})
    for u in serve.get("unexpressed") or []:      # the cells' free-text 'compilation_config.pass_config={...}'
        if isinstance(u, str) and u.startswith("compilation_config.pass_config="):
            import json
            try:
                pc.update(json.loads(u.split("=", 1)[1]))
            except Exception:
                pass
    return pc


def _round_up(x, m):
    return int(math.ceil(x / m) * m)


# ---------------------------------------------------------------------------------------------- build
def build(G, ver):
    """Populate the version recipe's globals G: BASE, ENGINE, VERSION, COMMIT, resolve, geometry, ops, host_terms,
    compose, SELFTEST_MODELS, GUESSED."""
    BASE = load_base(ver)
    T = f"vllm@v{ver}:"
    F = FACTS[ver]
    LM, LS, LA, LG, launch = BASE.LM, BASE.LS, BASE.LA, BASE.LG, BASE.launch
    R0, ew, _cat = BASE.R0, BASE.ew, BASE._cat
    LM.FW_TAG.setdefault(ver, "v" + ver)            # Triton fused-MoE tuned configs read at the tag itself
    # GEMM kernel-config collection nearest the tag among those every fp8/bf16 linear lowering knows
    # (lowering/vllm_fp8_linear.py VERSIONS x lowering/deepgemm_fp8_block.py VERSION_TO_REF; ties to the older one)
    import deepgemm_fp8_block as _LD
    import vllm_fp8_linear as _LV
    _vt = lambda x: tuple(int(p) for p in x.split("."))
    _cands = [c for c in _LV.VERSIONS if "vllm/" + c in _LD.VERSION_TO_REF]
    BASE.GEMM_COLL = "vllm/" + min(_cands, key=lambda c: (abs(_vt(c)[1] - _vt(ver)[1]) * 100 + abs(_vt(c)[2] - _vt(ver)[2]),
                                                          _vt(c) > _vt(ver)))
    BASE.VFA_PIN = F["vfa"]
    if ver == "0.25.1":
        # FlashInfer-DeepGEMM dynamic fp8 block linear, M >= 32 branch: per_token_group_quant_fp8(column_major_scales=True)
        # without tma_aligned_scales (T:vllm/model_executor/kernels/linear/scaled_mm/flashinfer.py:277-298) -> DeepGEMM
        # copies the scales to the TMA-aligned layout when M % 4 != 0 (shared.sfa_copy)
        BASE.FP8_SFA_LAYOUT = "colmajor"
    LM.FAMILY.setdefault("vllm_gptossmxfp4moe_marlin_marlinexperts", "marlin_v")
    cg0, cg1 = F["cg"]
    a0, a1 = F["asyn"]
    d0, d1 = F["disp"]
    g_ids, g_prep, g_attn, g_samp = F["gmr"]
    GMR = T + "vllm/v1/worker/gpu_model_runner.py"
    TK = T + "vllm/v1/sample/ops/topk_topp_sampler.py"

    # ------------------------------------------------------------------ _moe_frame at the tag's version
    def _moe_frame(Tk, ks, dt, H, I, E, k, tp, ep, graph, cite, guessed=0):
        md = pd.DataFrame({"kernel_source": [ks], "version": ver, "moe_dtype": dt, "num_tokens": [int(max(Tk, 1))],
                           "hidden_size": int(H), "inter_size": int(I), "topk": int(k), "num_experts": int(E),
                           "moe_tp_size": int(tp), "moe_ep_size": int(ep), "distribution": "uniform_random",
                           "collection": "vllm/" + ver, "fw": "vllm"})
        L = LM.lower_moe_table(md)
        L["graph"] = graph
        L["cite"] = L["cite"].astype(str) + "; " + cite
        if guessed:
            L["guessed"] = 1
        return L
    _pin_moe_frame = BASE._moe_frame
    BASE._moe_frame = _moe_frame      # builders (pin and _arch_ plugins) call PIN._moe_frame at lowering time

    # ------------------------------------------------------------------ resolve
    _pin_resolve = BASE.resolve

    def resolve(graph, serve):
        serve = dict(serve or {})
        serve["version"] = ver       # _arch_deepseek_v4.py branches on serve["version"] (via its CAPTURE_OVERRIDE)
        env = _env(serve)
        cfg = _pin_resolve(graph, serve)
        arch, q = cfg["arch"], cfg["q"]
        mns, mnbt = cfg["max_num_seqs"], cfg["max_num_batched_tokens"]
        cites = cfg["cites"]
        cc = serve.get("compilation_config") if isinstance(serve.get("compilation_config"), dict) else {}
        cfg["version"] = ver
        # runner: MRV1 at every tag for these (MoE) models. 0.20.2/0.21.0: VLLM_USE_V2_MODEL_RUNNER default 0
        # (T:vllm/envs.py:v2env); 0.22.0: None -> V2 only for DEFAULT_V2_MODEL_RUNNER_ARCHITECTURES {Qwen3ForCausalLM}
        # and non-MoE non-quantized (T:vllm/config/vllm.py:69,493-532); 0.25.1: {DeepseekV2,Qwen2Moe,GraniteMoe} or
        # non-MoE (T:vllm/config/vllm.py:68-74,560-575). P: MRV2 only (P:vllm/v1/worker/gpu_worker.py:612-614).
        v2 = env.get("VLLM_USE_V2_MODEL_RUNNER")
        v2_arch = {"0.25.1": {"DeepseekV2ForCausalLM", "Qwen2MoeForCausalLM", "GraniteMoeForCausalLM"},
                   "0.22.0": {"Qwen3ForCausalLM"}}.get(ver, set())
        if v2 is not None and _flag(env, "VLLM_USE_V2_MODEL_RUNNER", False):
            raise SystemExit(f"recipe vllm-{ver}: MRV2 forced by env; not analysed at this tag")
        if arch in v2_arch:
            raise SystemExit(f"recipe vllm-{ver}: {arch} defaults to MRV2 at this tag; not analysed")
        cfg["runner"] = "MRV1"
        cites["runner"] = (T + (f"vllm/envs.py:{F['v2env'][0]}-{F['v2env'][1]} (default 0)" if F["v2env"] else
                                "vllm/config/vllm.py (use_v2_model_runner: MoE -> v1)") + "; P:vllm/v1/worker/gpu_worker.py:612-614 (MRV2)")
        # ---- capture rule (identical function at all four tags; T:vllm/config/vllm.py:_set_cudagraph_sizes), FULL decode
        # keys = capture sizes in [q, q*max_num_seqs] (T:vllm/v1/cudagraph_dispatcher.py:d0-d1). P differs: split token /
        # request lists, sm90 legacy cap 512 (P:vllm/config/vllm.py:2663-2766) and the gpt-oss override rewrites both lists
        # (P:vllm/model_executor/models/config.py:1130-1166); at the tags gpt-oss only sets max 1024 when the user set
        # neither cudagraph_capture_sizes nor max_cudagraph_capture_size (T:vllm/model_executor/models/config.py:gpt_cap).
        if serve.get("enforce_eager"):
            mode = "NONE"
        else:
            mode = str(serve.get("cudagraph_mode") or cc.get("cudagraph_mode") or "FULL_AND_PIECEWISE").upper()
        if mode not in ("NONE", "PIECEWISE", "FULL_AND_PIECEWISE", "FULL_DECODE_ONLY"):
            raise SystemExit(f"recipe vllm-{ver}: cudagraph_mode {mode} not analysed")
        user = serve.get("max_cudagraph_capture_size", cc.get("max_cudagraph_capture_size"))
        user_sizes = serve.get("cudagraph_capture_sizes", cc.get("cudagraph_capture_sizes"))
        if user is None and user_sizes is None and arch == "GptOssForCausalLM":
            user = 1024
        if mode == "NONE":
            sizes = []
        else:
            m = int(user) if user is not None else min(mns * q * 2, 512)
            m = min(mnbt, m)
            if user_sizes:
                sizes = sorted(x for x in set(int(s) for s in user_sizes) if x <= mnbt)
            else:
                sizes = [i for i in (1, 2, 4) if i <= m]
                if m >= 8:
                    sizes += list(range(8, min(m + 1, 256), 8))
                if m >= 256:
                    sizes += list(range(256, m + 1, 16))
                if mnbt <= m and mnbt not in sizes:
                    sizes.append(mnbt)
                sizes = sorted(set(sizes))
        cg_max = sizes[-1] if sizes else 0
        has_full = mode in ("FULL_AND_PIECEWISE", "FULL_DECODE_ONLY")
        has_pw = mode in ("PIECEWISE", "FULL_AND_PIECEWISE")
        dec_tok = [x for x in sizes if q <= x <= q * mns] if has_full else []
        dec_sizes = [x // q for x in dec_tok if x % q == 0]
        cfg.update(cudagraph_mode=mode, cg_max=cg_max, has_full=has_full, tok_sizes=sizes,
                   max_capture=cg_max if has_pw else 0, dec_sizes=dec_sizes,
                   dec_max_reqs=max(dec_sizes) if dec_sizes else 0)
        cites["capture"] = (T + f"vllm/config/vllm.py:{cg0}-{cg1}; vllm/v1/cudagraph_dispatcher.py:{d0}-{d1}; "
                            f"vllm/model_executor/models/config.py:{F['gpt_cap'][0]}-{F['gpt_cap'][1]} vs "
                            "P:vllm/config/vllm.py:2663-2766, models/config.py:1130-1166")
        cites["async"] = T + f"vllm/config/vllm.py:{a0}-{a1} (None -> True, mp executor; same as P:1864-1891)" \
            + ("" if cfg.get("async_sched", True) else "; stated async_scheduling false (serial step)")
        # ---- block size: DEFAULT_BLOCK_SIZE 16 kept by FLASH_ATTN / FLASHINFER / FLASH_ATTN_MLA (MultipleOf(16))
        # (T:vllm/config/cache.py:45,231 (0.25.1 :47); T:vllm/platforms/interface.py:470-495;
        # T:vllm/v1/attention/backends/flash_attn.py:86-100) vs P: 64 (P:vllm/config/cache.py:185)
        cfg["block"] = int(serve.get("block_size") or 16)
        cites["block"] = T + "vllm/config/cache.py:45,231; vllm/platforms/interface.py:470-495 (16) vs P:cache.py:185 (64)"
        # ---- attention backend (serve key honoured; FLASH_ATTN default on sm90 non-MLA)
        ab = str(serve.get("attention_backend") or (serve.get("attention_config") or {}).get("backend") or "FLASH_ATTN").upper()
        cfg["attn_backend"] = ab
        # ---- MoE backend (serve key honoured)
        cfg["moe_backend"] = str(serve.get("moe_backend") or "auto").lower()
        # ---- env-driven choices
        cfg["env"] = env
        cfg["use_deep_gemm"] = _flag(env, "VLLM_USE_DEEP_GEMM", True)
        cfg["fi_blockscale"] = _flag(env, "VLLM_BLOCKSCALE_FP8_GEMM_FLASHINFER", True)
        cfg["f32_prec"] = env.get("VLLM_FLOAT32_MATMUL_PRECISION", "highest").lower()
        cfg["pass_config"] = _pass_config(serve)
        cfg["max_model_len"] = int(serve.get("max_model_len") or 8192)
        # mxfp4 MoE for gpt-oss: explicit VLLM_MXFP4_USE_MARLIN=1 -> MARLIN (0.20.2/0.21.0/0.22.0); removed at 0.25.1
        # (env gone, auto list TRITON first on sm90). P: auto -> TRITON (P:.../oracle/mxfp4.py:460-498).
        mb = cfg["moe_backend"]
        if arch == "GptOssForCausalLM":
            if mb == "marlin" or (F["mx_marlin"] and _flag(env, "VLLM_MXFP4_USE_MARLIN", False)):
                cfg["mxfp4_moe"] = "MARLIN"
            elif mb in ("auto", "triton"):
                cfg["mxfp4_moe"] = "TRITON"
            else:
                raise SystemExit(f"recipe vllm-{ver}: gpt-oss moe_backend {mb} not analysed")
            mx = F["mx_marlin"]
            cites["moe"] = (T + "vllm/model_executor/layers/fused_moe/oracle/mxfp4.py:" +
                            (f"{mx[0]}-{mx[1]} (VLLM_MXFP4_USE_MARLIN set -> MARLIN)" if mx else "(env removed; auto TRITON)") +
                            f"; vllm/model_executor/layers/quantization/mxfp4.py:{F['mx_method']}")
        # sampler implementation: MRV1 Sampler (T:vllm/v1/sample/sampler.py); FlashInfer top-k/top-p sampler opt-in
        # (None) at 0.20.2, default True from 0.21.0 (T:vllm/envs.py:fi_samp)
        fs0, fs1, fdef = F["fi_samp"]
        cfg["fi_sampler"] = _flag(env, "VLLM_USE_FLASHINFER_SAMPLER", fdef)
        cites["sampler"] = (T + f"vllm/v1/sample/sampler.py:{F['samp'][0]}-{F['samp'][1] + 60}; "
                            f"vllm/v1/sample/ops/topk_topp_sampler.py:{F['topk'][0]}-{F['topk'][1] + 30},{F['topk'][2]}-{F['topk'][3] + 50}; "
                            f"vllm/envs.py:{fs0}-{fs1}; vs P:vllm/v1/worker/gpu/sample/sampler.py:93-95,225-355 (MRV2)")
        cfg["summary"].update(version=ver, runner="MRV1", cudagraph_mode=mode, max_capture=cg_max,
                              full_decode_max_reqs=cfg["dec_max_reqs"], block=cfg["block"], attn=ab,
                              moe_backend=cfg.get("mxfp4_moe", mb), fi_sampler=cfg["fi_sampler"])
        return cfg

    # ------------------------------------------------------------------ attention (page size, FA3 split cap, FlashInfer)
    _pin_fa3_ops = BASE._fa3_attention_ops

    def _fa3_attention_ops(cfg, Hq, Hk, D, elem, W, aot, cite, sinks=False):
        """P:_fa3_attention_ops with (a) page = cfg block (16 default at the tags -> the non-TMA paged-KV path whenever
        page % BN != 0), (b) the split cap = the final max_cudagraph_capture_size only when full graphs exist
        (T:flash_attn.py:349-375,430-443 at 0.20.2), (c) attention_backend FLASHINFER priced with the same FA3 lowering,
        guessed (no FlashInfer FA2/decode lowering; sm90 FlashInfer: tensor-core decode wrapper,
        T:vllm/v1/attention/backends/flashinfer.py:fi_tc), (d) at 0.25.1 the fp8 query quant (static per-tensor
        QuantFP8 in Attention.forward before the unified_attention_with_output split op, T:vllm/model_executor/layers/
        attention/attention.py:466-521) when the KV cache is fp8."""
        fi = cfg.get("attn_backend") == "FLASHINFER"
        if fi:
            cite = (T + f"vllm/v1/attention/backends/flashinfer.py:{F['fi_tc']} (FlashInfer decode/prefill wrappers; "
                    "priced with the FA3 lowering, guessed)")
            aot = True

        def mark(L):
            if fi and L is not None:
                L = L.copy()
                L["guessed"] = 1
                L["name"] = "fi_" + L["name"].astype(str)
            return L
        qq = (T + "vllm/model_executor/layers/attention/attention.py:466-521 (+quant_fp8 custom op)") if (ver == "0.25.1" and elem == 1) else None
        return _pin_fa3_ops(cfg, Hq, Hk, D, elem, W, aot, cite, sinks, cap=cfg["cg_max"] if cfg.get("has_full") else 0,
                            page=cfg["block"], mark=mark, q_quant=qq)
    BASE._fa3_attention_ops = _fa3_attention_ops

    # ------------------------------------------------------------------ gemm variants
    def gemm_fp8_block(M, N, K, cfg, cite, graph):
        """fp8 block linear at the tag: FlashInfer-DeepGEMM (M<32 swapAB) unless VLLM_BLOCKSCALE_FP8_GEMM_FLASHINFER=0;
        DeepGEMM unless VLLM_USE_DEEP_GEMM=0; else CutlassFp8BlockScaledMMKernel (sm90 blockwise CUTLASS)
        (T:vllm/model_executor/kernels/linear/__init__.py:fp8lin; scaled_mm/cutlass.py:cutlass)."""
        if cfg["fi_blockscale"] and cfg["use_deep_gemm"]:
            return BASE.gemm(M, N, K, "fp8_block", cite, graph)
        M = int(max(M, 1))
        if cfg["use_deep_gemm"]:
            ks = "DeepGemmFp8BlockScaledMMKernel"
        else:
            ks = "CutlassFp8BlockScaledMMKernel"
        d = pd.DataFrame({"m": [M], "n": [int(N)], "k": [int(K)], "gemm_dtype": "fp8_block", "kernel_source": ks,
                          "collection": BASE.GEMM_COLL, "fw": "vllm", "version": BASE.GEMM_COLL.split("/")[1]})
        L = LG.gemm(d)
        L["guessed"] = np.maximum(L["guessed"], BASE.LIBREF_GAP)
        L["cite"] = (L["cite"].astype(str) + "; " + cite + "; " + T +
                     f"vllm/model_executor/kernels/linear/__init__.py:{F['fp8lin']}-{F['fp8lin'] + 9}; "
                     f"scaled_mm/cutlass.py:{F['cutlass'][0]}-{F['cutlass'][1]} (env VLLM_USE_DEEP_GEMM / "
                     "VLLM_BLOCKSCALE_FP8_GEMM_FLASHINFER)")
        L["graph"] = graph
        return L

    def gemm_fp32(M, N, K, tf32, cite, graph):
        """fp32 x fp32 F.linear (cuBLAS): SIMT SGEMM at 'highest', TF32 tensor cores at 'high'/'medium'
        (torch.set_float32_matmul_precision from VLLM_FLOAT32_MATMUL_PRECISION, T:vllm/envs.py:f32, gpu_worker.py)."""
        L = LS.cat(LS.gemm(R0, int(max(M, 1)), N, K, False, graph, "cublas_fp32_router_" + ("tf32" if tf32 else "sgemm"), cite))
        fl = L["u_tc_bf16"].to_numpy(float)
        L["u_tc_bf16"] = 0.0
        if tf32:
            L["u_tc_tf32"] = fl
        else:
            L["u_cc"] = L["u_cc"].to_numpy(float) + fl
        L["hbm_bytes"] = L["hbm_bytes"] * 2.0
        L["l2_bytes"] = L["l2_bytes"] * 2.0
        L["guessed"] = 1
        return L

    # ------------------------------------------------------------------ per-architecture builder patches
    AL = BASE.ARCH_LAYERS

    if "GptOssForCausalLM" in AL:
        _pin_gpt = AL["GptOssForCausalLM"]

        def layers_gpt_oss(graph, cfg, kind):
            ops_ = _pin_gpt(graph, cfg, kind)
            if cfg.get("mxfp4_moe") != "MARLIN":
                return ops_
            H, tp = cfg["H"], cfg["tp"]
            ex = graph.node(kind, role="experts")
            E, K4, I = ex["experts"], ex["top_k"], ex["n"]
            mt = cfg["moe_tp"]
            Ip = _round_up(I / mt, 128)     # 2880/tp -> x128 (MARLIN) vs P x64
            Hp = _round_up(H, 256)          # 2880 -> 3072 (MARLIN, non-XPU) vs P unpadded
            mr = F["mx_round"]
            C = (T + f"vllm/model_executor/layers/fused_moe/oracle/mxfp4.py:{F['mx_marlin'][0]}-{F['mx_marlin'][1]},"
                 f"{mr[0]}-{mr[1]} (MARLIN, I->x128, H->x256); MarlinExperts (fused_moe/experts/marlin_moe.py; 0.20.2 "
                 "fused_marlin_moe.py) vs P:oracle/mxfp4.py:460-498 (OAI Triton)")

            def moe(k):
                Tk, gph = k
                parts = []
                if Hp != H:
                    parts.append(ew("moe_hidden_pad", Tk * Hp, Tk * H * 2, Tk * Hp * 2, C + " (forward padding, guessed)", cc=0, graph=gph, guessed=1))
                parts.append(_moe_frame(Tk, "vllm_gptossmxfp4moe_marlin_marlinexperts", "w4a16_mxfp4", Hp, Ip * mt, E, K4,
                                        mt, cfg["ep"], gph, C))
                if Hp != H:
                    parts.append(ew("moe_out_slice", Tk * H, Tk * Hp * 2, Tk * H * 2, C + " (output slice, guessed)", cc=0, graph=gph, guessed=1))
                return _cat(parts, gph)
            ops_["moe"] = (ops_["moe"][0], moe)
            return ops_
        AL["GptOssForCausalLM"] = layers_gpt_oss

    if "MiniMaxM2ForCausalLM" in AL and F["mm2"]:
        _pin_mm2 = AL["MiniMaxM2ForCausalLM"]
        MM = T + "vllm/model_executor/models/minimax_m2.py"

        def layers_minimax_m2(graph, cfg, kind):
            ops_ = _pin_mm2(graph, cfg, kind)
            H, tp = cfg["H"], cfg["tp"]
            att = graph.node(kind, op="Attention")
            HQ, HKV, D = att["n_q"], att["n_kv"], att["d_h"]
            Hq, Hk = HQ // tp, max(HKV // tp, 1)
            ex = graph.node(kind, role="experts")
            E, K8, I = ex["experts"], ex["top_k"], ex["n"]
            m0, m1 = F["mm2"]
            # linear projections: env-driven fp8 block kernel
            ops_["qkv_proj"] = (ops_["qkv_proj"][0], lambda k: gemm_fp8_block(k[0], (Hq + 2 * Hk) * D, H, cfg, MM, k[1]))
            ops_["o_proj"] = (ops_["o_proj"][0], lambda k: gemm_fp8_block(k[0], H, Hq * D, cfg, MM, k[1]))
            # router: ReplicatedLinear params fp32, input cast to fp32 (T:minimax_m2.py:m0-m1) vs P GateLinear
            # fp32_router_gemm / cute bf16x3 (P:.../router/gate_linear.py:54-61,121-144)
            tf32 = cfg["f32_prec"] in ("high", "medium")

            def router(k):
                Tk, gph = k
                C = MM + f":{m0}-{m1} (ReplicatedLinear fp32, hidden_states.to(float32))"
                return _cat([ew("router_input_fp32_cast", Tk * H, Tk * H * 2, Tk * H * 4, C, cc=1, graph=gph),
                             gemm_fp32(Tk, E, H, tf32, C, gph)], gph)
            ops_["router"] = (ops_["router"][0], router)
            # qk norm: forward_qk unfused (fp32 variance, tensor_model_parallel_all_reduce of [T,2] fp32, apply; Inductor)
            # (T:vllm/model_executor/layers/mamba/linear_attn.py:fwdqk); the Lamport minimax_allreduce_rms_qk only via
            # pass_config.fuse_minimax_qk_norm (default off), TP>1, T <= min(2048, max_num_batched_tokens)
            # (T:vllm/compilation/passes/fusion/minimax_qk_norm_fusion.py:49,236-322) vs P: model default for T <= 2048
            # (P:vllm/model_executor/layers/minimax_rms_norm/rms_norm_tp.py:153-252,393-420)
            fuse = bool(cfg["pass_config"].get("fuse_minimax_qk_norm"))
            lim = min(2048, cfg["max_num_batched_tokens"])
            w = (Hq + Hk) * D
            QK = T + f"vllm/model_executor/layers/mamba/linear_attn.py:{F['fwdqk']}-{F['fwdqk'] + 19}"

            def qknorm(k):
                Tk, gph = k
                rw = Tk * w * 2 * 2
                if tp > 1 and fuse and Tk <= lim:
                    C = T + "vllm/compilation/passes/fusion/minimax_qk_norm_fusion.py:49,236-322 (Lamport fused)"
                    return launch.frame(R0, name="minimax_allreduce_rms_qk", grid=max(1, math.ceil(Tk / 4)), occ=4, u_cc=6 * w * 4,
                                        hbm_bytes=rw + tp * Tk * 8, link_bytes=(tp - 1) * Tk * 8, link_steps=1, link_gpus=tp,
                                        comm_sms=min(BASE.SMS, max(1, math.ceil(Tk / 4))), graph=gph, guessed=1, cite=C)
                parts = [launch.frame(R0, name="qk_variance_inductor", grid=Tk, occ=8, u_cc=2 * w, hbm_bytes=rw / 2 + Tk * 8,
                                      graph=gph, guessed=1, cite=QK)]
                if tp > 1:
                    parts.append(BASE.allreduce(Tk * 8.0, tp, gph, QK + " (fp32 [T,2] AR)", "custom"))
                parts.append(launch.frame(R0, name="qk_apply_inductor", grid=Tk, occ=8, u_cc=3 * w, hbm_bytes=rw, graph=gph,
                                          guessed=1, cite=QK))
                return _cat(parts, gph)
            ops_["qk_norm"] = (ops_["qk_norm"][0], qknorm)
            # MoE: moe_backend honoured (T:.../oracle/fp8.py 'triton' / 'flashinfer_cutlass'); auto: EP>1 ->
            # FLASHINFER_CUTLASS else TRITON (T:oracle/fp8.py:fp8moe, same as P:128-138); Triton configs read at the tag
            mb = cfg["moe_backend"]
            if mb == "auto":
                fic = cfg["ep"] > 1
            elif mb == "triton":
                fic = False
            elif mb == "flashinfer_cutlass":
                fic = True
            else:
                raise SystemExit(f"recipe vllm-{ver}: MiniMax-M2.5 moe_backend {mb} not analysed")
            ks = "vllm_fp8moe_flashinfer_cutlass_flashinferexperts" if fic else "vllm_fp8moe_triton_tritonexperts"
            f0, f1 = F["fp8moe"]
            CM = T + f"vllm/model_executor/layers/fused_moe/oracle/fp8.py:{f0}-{f1} (moe_backend={mb})"
            ops_["moe"] = (ops_["moe"][0], lambda k: _moe_frame(k[0], ks, "fp8_block", H, I, E, K8, cfg["moe_tp"], cfg["ep"],
                                                                 k[1], CM, guessed=int(fic)))
            return ops_
        AL["MiniMaxM2ForCausalLM"] = layers_minimax_m2

    if "MiniMaxM2ForCausalLM" in AL and ver == "0.25.1":
        # MiniMax-M2.x at v0.25.1 (read for the FPM development cells, the lowerings in step/shared.py; step/compose.py
        # prices FPM rows through exactly these ops). Diffs vs the pin builder:
        #   router: GateLinear fp32 -> fp32_router_gemm M <= 32 else fp32 cuBLAS SGEMM (shared.lower_router) vs P
        #           CuTe-DSL bf16x3; q/k norm at tp 1: one Inductor kernel (shared.qknorm_tp, rms_norm_tp.py:391-395);
        #   eager (above the capture ceiling): each op's Python host work (shared.EAGER) on its launches;
        #   DP under the FPM harness: MoE on the gathered dp*T tokens + naive DP/EP dispatch/combine (shared.dp_comm).
        _pin_mm2_25 = AL["MiniMaxM2ForCausalLM"]
        import shared as SH

        def layers_minimax_m2_25(graph, cfg, kind):
            ops_ = _pin_mm2_25(graph, cfg, kind)
            H, tp, dp = cfg["H"], cfg["tp"], cfg.get("dp", 1)
            att = graph.node(kind, op="Attention")
            HQ, HKV, D = att["n_q"], att["n_kv"], att["d_h"]
            Hq, Hk = HQ // tp, max(HKV // tp, 1)
            ex = graph.node(kind, role="experts")
            E, K8, I = ex["experts"], ex["top_k"], ex["n"]
            MM = T + "vllm/model_executor/models/minimax_m2.py"
            T_ = lambda v: (v["Tg"], v["graph"])
            eg = lambda L, k, n: SH.add_pyops(L, n) if not k[1] else L

            def lin(N_, K_):
                return lambda k: eg(BASE.gemm(k[0], N_, K_, "fp8_block", MM + ":301-313", k[1]), k, SH.EAGER["lin"])
            ops_["qkv_proj"] = (T_, lin((Hq + 2 * Hk) * D, H))
            ops_["o_proj"] = (T_, lin(H, Hq * D))
            QK = T + "vllm/model_executor/layers/minimax_rms_norm/rms_norm_tp.py:24-40,175-237,391-395"
            ops_["qk_norm"] = (T_, lambda k: eg(SH.qknorm_tp(k[0], tp, (Hq + Hk) * D, k[1], QK, tp1_fused=True), k,
                                               SH.EAGER["qkn"] if tp > 1 else 0))
            ops_["router"] = (T_, lambda k: eg(SH.lower_router(k[0], E, H, k[1]), k, SH.EAGER["router"] if k[0] > 32 else 0))
            fic = cfg["ep"] > 1
            ks = "vllm_fp8moe_flashinfer_cutlass_flashinferexperts" if fic else "vllm_fp8moe_triton_tritonexperts"
            f0, f1 = F["fp8moe"]
            CM = T + f"vllm/model_executor/layers/fused_moe/oracle/fp8.py:{f0}-{f1} (EP>1 -> FLASHINFER_CUTLASS, else TRITON)"
            ops_["moe"] = (T_, lambda k: eg(_moe_frame(k[0] * dp, ks, "fp8_block", H, I, E, K8, cfg["moe_tp"], cfg["ep"], k[1],
                                                       CM, guessed=int(fic)), k, SH.EAGER["moe_fi" if fic else "moe_triton"]))
            ops_["ar_norm"] = (T_, lambda k: BASE._ar_norm_inductor(k, H, tp, 2, eager_pyops=True))
            if dp > 1:
                ops_["dp_comm"] = (T_, lambda k: eg(SH.dp_comm(k[0], dp, H, K8, k[1]), k, SH.EAGER["dp"]))
            return ops_
        AL["MiniMaxM2ForCausalLM"] = layers_minimax_m2_25

    if "KimiK25ForConditionalGeneration" in AL and F["kimi_moe"]:
        _pin_kimi = AL["KimiK25ForConditionalGeneration"]

        def layers_kimi(graph, cfg, kind):
            ops_ = _pin_kimi(graph, cfg, kind)
            if "moe" not in ops_:
                return ops_
            H = cfg["H"]
            ex = graph.node(kind, role="experts")
            E, K8, I = ex["experts"], ex["top_k"], ex["n"]
            k0, k1 = F["kimi_moe"]
            # compressed-tensors int4 g32 MoE -> CompressedTensorsWNA16MarlinMoEMethod (Marlin; no Humming at the tag)
            # (T:vllm/model_executor/layers/quantization/compressed_tensors/compressed_tensors_moe/compressed_tensors_moe.py:
            # k0-k1; T:.../fused_moe/oracle/int_wna16.py:62-72 MARLIN only) vs P: HUMMING ahead of MARLIN
            # (P:.../oracle/int_wna16.py:165-187; quantization/utils/humming/priority.py:11-49)
            C = (T + f"vllm/model_executor/layers/quantization/compressed_tensors/compressed_tensors_moe/compressed_tensors_moe.py:"
                 f"{k0}-{k1}; vllm/model_executor/layers/fused_moe/oracle/int_wna16.py:62-72 (MARLIN)")
            ops_["moe"] = (ops_["moe"][0], lambda k: _moe_frame(k[0], "vllm_compressedtensorswna16moe_marlin_marlinexperts",
                                                                 "int4_wo_g32", H, I, E, K8, cfg["moe_tp"], cfg["ep"], k[1], C))
            return ops_
        AL["KimiK25ForConditionalGeneration"] = layers_kimi

    # ------------------------------------------------------------------ head: MRV1 sampler and prepare_inputs
    _pin_head = BASE.head_ops

    def head_ops(graph, cfg, stage="head", view=lambda g: g, rows_fn=None, sampler=True):
        ops_ = _pin_head(graph, cfg, stage=stage, view=view, rows_fn=rows_fn, sampler=sampler)
        if not sampler or cfg["spec_k"]:
            return ops_           # drafter heads / rejection sampler: not re-analysed at the tag (P kept)
        Vv = cfg["V"]
        Hh, tph = cfg["H"], cfg["tp"]
        # MRV1: compute_logits runs after _model_forward, outside any CUDA graph (T:vllm/v1/worker/gpu_model_runner.py
        # execute_model, at 0.25.1 :4352-4388: sample_hidden_states = hidden_states[logits_indices];
        # self.model.compute_logits) -> lm_head and the logits all_gather are eager at every tag (P MRV2 keeps its own)
        LP = T + "vllm/model_executor/layers/logits_processor.py"
        for o in ops_:
            if o.name.endswith("/lm_head"):
                o.lower = lambda k: BASE.gemm(k[0], Vv // tph, Hh, "bf16", LP + " (bf16 head, eager after the forward)", 0)
            elif o.name.endswith("/logits_all_gather"):
                o.lower = lambda k: BASE.collective("all_gather", k[0] * Vv * 2.0, tph, 0, LP + " (tensor_model_parallel_all_gather, eager)")
        kind = cfg["sampler"]
        fi = cfg["fi_sampler"]
        S = T + f"vllm/v1/sample/sampler.py:{F['samp'][0]}-{F['samp'][1] + 60}"
        n0, c0, rs0, fs0, ap0 = F["topk"]

        def samp(k):
            r, B = k
            BV = r * Vv
            parts = [ew("logits_fp32_copy", BV, BV * 2, BV * 4, S + " (logits.to(float32))", cc=1, graph=0)]
            plain = kind in ("gumbel", "random")     # no top-k / top-p (random: the FPM harness' SamplingParams)
            if kind == "greedy":
                # all_greedy: greedy_sample = logits.argmax(-1), returned before temperature / top-k / top-p (T:sampler.py)
                parts.append(ew("argmax", BV, BV * 4, B * 8, S + " (greedy_sample, all_greedy)", cc=2, graph=0))
            else:
                parts.append(ew("temperature_div", BV, BV * 4, BV * 4, S + " (apply_temperature, all_random)", cc=1, graph=0))
            if kind == "greedy":
                pass
            elif not plain and fi:
                # forward_cuda -> flashinfer_sample (T:topk_topp_sampler.py:c0,fs0): top_k_top_p_sampling_from_logits, or
                # softmax + top_p_sampling_from_probs (same FlashInfer kernels as P)
                C = TK + f":{c0}-{c0 + 30},{fs0}-{fs0 + 50}"
                if kind == "topp":
                    parts.append(ew("softmax", BV, BV * 4, BV * 4, C, cc=5, sfu=1, graph=0, guessed=1))
                nm = "fi_top_k_top_p_sampling_from_logits" if kind == "topk_topp" else "fi_top_p_sampling_from_probs"
                parts.append(launch.frame(R0, name=nm, grid=max(B, 1), occ=1, u_cc=Vv * 4 * 4, hbm_bytes=BV * 4 * 4, dep=8,
                                          graph=0, guessed=1, cite=C + "; FI sampling.cuh (rounds guessed)"))
            else:
                if not plain:
                    # forward_native -> apply_top_k_top_p: Triton kernel for >= 8 rows, else torch sort path
                    # (T:topk_topp_sampler.py:ap0-ap0+10)
                    C = TK + f":{n0}-{n0 + 20},{ap0}-{ap0 + 60}"
                    if B >= 8:
                        parts.append(ew("apply_top_k_top_p_triton", BV, BV * 4 * 4, BV * 4, C + " (passes guessed 4)", cc=8, graph=0, guessed=1))
                    else:
                        parts.append(ew("sort_vocab", BV * 4, BV * 8 * 4, BV * 8 * 4, C + " (torch.sort, passes guessed)", cc=6, graph=0, guessed=1))
                        parts.append(ew("topk_gather_mask", BV, BV * 4, BV * 4, C, cc=2, graph=0, guessed=1))
                        if kind in ("topp", "topk_topp"):
                            parts.append(ew("softmax_cumsum_mask", BV, BV * 8, BV * 4, C, cc=8, sfu=1, graph=0, guessed=1))
                        parts.append(ew("scatter_back", BV, BV * 8, BV * 4, C, cc=1, graph=0, guessed=1))
                # random_sample: softmax, q.exponential_(), probs.div_(q).argmax() (T:topk_topp_sampler.py:rs0-rs0+22)
                C = TK + f":{n0}-{n0 + 20},{rs0}-{rs0 + 22}"
                parts.append(ew("softmax", BV, BV * 4, BV * 4, C, cc=5, sfu=1, graph=0))
                parts.append(ew("exponential_", BV, 0, BV * 4, C + " (Philox)", cc=12, sfu=1, graph=0))
                parts.append(ew("probs_div_q", BV, BV * 8, BV * 4, C, cc=1, graph=0))
                parts.append(ew("argmax", BV, BV * 4, B * 8, C, cc=2, graph=0))
            parts.append(launch.frame(R0, name="sampled_ids_d2h_async", grid=1, occ=1, pcie_bytes=B * 8.0, pcie_steps=1,
                                      hbm_bytes=B * 8.0, graph=0, guessed=1, cite=GMR + f":{g_samp} (_sample; async output copy)"))
            return _cat(parts, 0)

        mml = cfg["max_model_len"]
        blk = cfg["block"]

        def prep(k):
            B, Tk = k
            C = GMR + f":{g_ids}-{g_ids + 130},{g_prep}-{g_prep + 230}"
            nb = -(-mml // blk)
            parts = []
            for nm, by in (("h2d_block_table", B * nb * 4.0), ("h2d_query_start_loc", (B + 1) * 4.0), ("h2d_discard_mask", B * 1.0),
                           ("h2d_req_indices", Tk * 4.0), ("h2d_query_pos", Tk * 4.0), ("h2d_num_scheduled", B * 4.0),
                           ("h2d_input_ids", Tk * 4.0), ("h2d_prev_positions", B * 4.0)):
                parts.append(launch.frame(R0, name=nm, grid=1, occ=1, pcie_bytes=by, pcie_steps=1, hbm_bytes=by, graph=0,
                                          guessed=1, cite=C + " (CpuGpuBuffer.copy_to_gpu / commit_block_table)"))
            parts += [ew("seq_lens_add", B, B * 8, B * 4, C, cc=1, graph=0),
                      ew("positions_gather_add", Tk, Tk * 12, Tk * 8, C, cc=2, graph=0),
                      ew("compute_slot_mapping", Tk, Tk * 16 + B * 4, Tk * 8, C + " (block_table.compute_slot_mapping)", cc=4, graph=0),
                      ew("input_ids_scatter_prev_sampled", B, B * 16, B * 4, C + " (async: scatter_ previous sampled ids)", cc=1, graph=0)]
            return _cat(parts, 0)
        for o in ops_:
            if o.name.endswith("/sampler"):
                o.lower = samp
            elif o.name.endswith("/prepare_inputs"):
                o.lower = prep
        return ops_
    BASE.head_ops = head_ops

    # ------------------------------------------------------------------ host terms: FlashInfer plan() on the chain
    _pin_host = BASE.host_terms

    def host_terms(g, cfg, theta):
        h = _pin_host(g, cfg, theta)
        if cfg.get("attn_backend") == "FLASHINFER":
            import stepmodel as SM
            h["chain"] += (15.0 + 0.5 * g["B"]) * SM.coef(theta, "t_pyop")   # GUESSED_V
        return h

    BASE.host_terms = host_terms

    G.update(BASE=BASE, ENGINE=BASE.ENGINE, VERSION=ver, COMMIT=F["commit"], resolve=resolve, geometry=BASE.geometry,
             ops=BASE.ops, host_terms=host_terms, compose=BASE.compose, GUESSED=BASE.GUESSED + GUESSED_V, Op=BASE.Op)
    return BASE
