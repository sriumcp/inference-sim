"""Recipe: vLLM at BLIS's pin, 0.35.0+3b3ffc977c2a (vllm-project/vllm@3b3ffc977c2acdaebfd3b02ac61ad88584266408,
v0.35.0rc0+438, 2026-12-07; stack.json), H200 (sm90), `vllm serve` with the mp executor, DP 1.

Structure only. Every choice below was read from the vLLM source at the pin (code analysis 2026-12-18, four
reads: engine/host, GLM-5.x DSA + MTP, MiniMax-M2.5/M3, gpt-oss) and cites V:<path>:<lines> where
  V   = vllm@3b3ffc977c2a
  FI  = flashinfer@v0.7.6.post1 (V:requirements/cuda.txt:13)
  VFA = vllm-flash-attn@8bfb5666d315 (V:cmake/external_projects/vllm_flash_attn.cmake:41-42)
  DG  = vllm-project/DeepGEMM@e9ba7349966c (V:cmake/external_projects/deepgemm.cmake:30,57)
  FMLA= vllm-project/FlashMLA@b18ed7442d7d (V:cmake/external_projects/flashmla.cmake:21-22)
  TK  = triton_kernels@v3.5.1 (V:cmake/external_projects/triton_kernels.cmake:19); CUTLASS v4.7.1 (V:CMakeLists.txt:540)
Choices not read from code carry guessed=1 on the launches they produce (and are listed in GUESSED below).

Kernel-config lowerings reused from ../breadth (lower_gemm, lower_moe, lower_attention, lower_sparse,
lower_comm_misc) are labelled with the nearest lowered library ref; where the pin's library ref differs
(DG e9ba7349 vs the lowered vllm-project/DeepGEMM@e1f418c2; FI 0.7.6.post1 with autotune on vs the lowered
0.6.x default tactic; VFA 8bfb566 vs 506341a), the launch carries guessed=1 (LIBREF_GAP).

Nightly window (CI perf commits f8d351340508..2ef14f90f01f; the pin is inside it), changes to cited paths that
change a choice here: 066f907cfc (12-07, after the pin) MiniMax-M2.5 256-expert top-8 biased sigmoid ->
muse_spark_routing (router kernel only); f038c5c4d9 (12-08) DeepGEMM -> 11deefd99297 (same dispatch, new kernel
configs); 2d281d1116 (12-08) drafter FULL-replay metadata max_seq_len = max_model_len; 70d00f8b31 fp8 linear
kernels moved to fp8/ (behaviour not checked). Nothing in the window changes batch defaults, async scheduling,
O-level, capture rule or block size.

THE HOOK BOUNDARY (step/HOST_BOUNDARY.md): the returned time replaces BLIS's whole StepTime (device + launch +
host_step terms); admission, per-output-token and completion host work stay BLIS's and are NOT priced here.
"""
from __future__ import annotations

import functools
import json
import math
import os
import sys
import zlib

import numpy as np
import pandas as pd

HERE = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))
EXP = os.path.dirname(HERE)
for p in (os.path.join(EXP, "breadth"), EXP, os.path.join(EXP, "lowering"), HERE):
    if p not in sys.path:
        sys.path.insert(0, p)

import launch  # noqa: E402
import lower_attention as LA  # noqa: E402
import lower_comm_misc as LC  # noqa: E402
import lower_gemm as LG  # noqa: E402
import lower_moe as LM  # noqa: E402
import lower_sparse as LS  # noqa: E402
import compose as _c05  # noqa: E402,F401  (installs uniform_random routing in lower_moe + cold-L2 GEMM copies)
import shared as SH  # noqa: E402  (lowerings and host counts shared with step/compose.py, one copy)

ENGINE = "vllm"
VERSION = "0.35.0+3b3ffc977c2a"
COMMIT = "3b3ffc977c2acdaebfd3b02ac61ad88584266408"
V = "vllm@3b3ffc977c2a:"
SMS = 132
LIBREF_GAP = 1      # guessed flag for kernel configs lowered at a neighbouring library ref

# ---------------------------------------------------------------- library-ref mapping for reused lowerings
# Triton fused-MoE tuned configs are read from the pin itself (E=..,N=..,device_name=NVIDIA_H200*.json at
# V:vllm/model_executor/layers/fused_moe/configs/); lower_moe reads them through git, so its tag maps to COMMIT.
_PIN_TAG = "v0.35.0pin"
LM.FW_TAG["0.35.0"] = _PIN_TAG
_gs, _gl = LM._git_show, LM._git_ls.__wrapped__
LM._git_show = lambda repo, tag, path: _gs(repo, COMMIT if tag == _PIN_TAG else tag, path)
LM._git_ls = functools.lru_cache(maxsize=None)(lambda repo, tag, path: _gl(repo, COMMIT if tag == _PIN_TAG else tag, path))
GEMM_COLL = "vllm/0.31.0"      # nearest lowered DeepGEMM / FlashInfer fp8-block configs (LIBREF_GAP)
VFA_PIN = "vllm-fa@8bfb566"

# ---------------------------------------------------------------- the five CI perf configurations
# perf-eval@a685abb5 workloads/*_h200.yaml serve_args (e2e/DATA_SURVEY.md); everything else at pin defaults.
SELFTEST_MODELS = {
    "minimax-m2.5": {"tp": 4, "enable_expert_parallel": True},
    "minimax-m3": {"tp": 8, "block_size": 128, "max_model_len": 65536},
    "glm-5.3": {"tp": 8, "kv_cache_dtype": "fp8", "max_model_len": 65536,
                "speculative_config": {"method": "mtp", "num_speculative_tokens": 5}},
    "glm-5.1-fp8": {"tp": 8, "speculative_config": {"method": "mtp", "num_speculative_tokens": 3}},
    "gpt-oss-120b": {"tp": 4, "max_model_len": 32768, "max_num_seqs": 512},
}

# Checkpoint generation_config.json sampling defaults (merged by generation_config 'auto', V:vllm/config/
# model.py:2132-2180; vllm bench serve sends no temperature/top_p, V:vllm/benchmarks/serve.py:2314-2349).
# Read from huggingface.co/<repo>/resolve/main/generation_config.json on 2026-12-18 (sha256 prefix).
GEN_CONFIG = {
    "MiniMaxM2ForCausalLM": ({"temperature": 1.0, "top_p": 0.95, "top_k": 40}, "MiniMaxAI/MiniMax-M2.5 2c24fe5507e2"),
    "MiniMaxM3SparseForConditionalGeneration": ({"temperature": 1.0, "top_p": 0.95}, "MiniMaxAI/MiniMax-M3 272d19efac50"),
    "GlmMoeDsaForCausalLM": ({"temperature": 1.0, "top_p": 0.95}, "zai-org/GLM-5.3 ac76b43d8683 / GLM-5.1-FP8 3e1b16d3170d"),
    "GptOssForCausalLM": ({}, "openai/gpt-oss-120b f9970ada892d"),
}


# ============================================================================ resolve
def capture_tokens(max_tok):
    """sm90 capture list: [1,2,4] + 8..248/8 + 256..max/16 (V:vllm/config/vllm.py:2732-2766)."""
    s = [1, 2, 4] + list(range(8, 256, 8)) + list(range(256, max_tok + 1, 16))
    return sorted(set(x for x in s if x <= max_tok))


def _user_capture(serve):
    cc = serve.get("compilation_config") if isinstance(serve.get("compilation_config"), dict) else {}
    return (serve.get("max_cudagraph_capture_size", cc.get("max_cudagraph_capture_size")),
            serve.get("cudagraph_capture_sizes", cc.get("cudagraph_capture_sizes")))


def resolve(graph, serve):
    arch = graph.glob["architecture"]
    if arch not in ARCH_LAYERS:
        raise SystemExit(f"recipe {ENGINE}-{VERSION}: architecture {arch} has no code analysis yet")
    tp = int(serve.get("tp") or 1)
    # harness: "fpm" = the FPM collector's measurement (step/shared.py FPM_* : per-rank uniform DP points, isolated
    # prefill window, harness host counts, default SamplingParams). Not a vLLM setting: callers pass it in serve.
    harness = str(serve.get("harness") or "serve")
    if harness not in ("serve", "fpm"):
        raise SystemExit(f"recipe vllm-0.35.0: harness {harness} unknown")
    dp = int(serve.get("dp") or 1)
    if dp > 1 and harness != "fpm":
        raise SystemExit("recipe vllm-0.35.0: DP > 1 not modelled (the BLIS hook refuses it too)")
    ep_on = bool(serve.get("enable_expert_parallel") or serve.get("ep", 1) > 1 or
                 (isinstance(serve.get("moe"), dict) and serve["moe"].get("ep", 1) > 1))
    spec = serve.get("speculative_config") or serve.get("speculative") or {}
    if isinstance(spec, str):
        spec = json.loads(spec)
    k = int(serve.get("spec_k") if serve.get("spec_k") is not None else spec.get("num_speculative_tokens", spec.get("num_spec_tokens", 0)) or 0)
    if k and spec.get("method", "mtp") != "mtp":
        raise SystemExit(f"recipe vllm-0.35.0: speculative method {spec.get('method')} not analysed")
    if k and not graph.speculator:
        raise SystemExit("recipe vllm-0.35.0: speculative decoding asked but the catalog graph has no speculator")
    kv = str(serve.get("kv_cache_dtype") or serve.get("cache_dtype") or "auto").lower()
    kv8 = kv.startswith("fp8")
    q = 1 + k
    cites = {}
    # batch defaults: H200 141 GB is in the >=70 GiB, <160 GiB, non-A100 tier: 8192 / 1024 (V:vllm/engine/arg_utils.py:3057-3086)
    mnbt = int(serve.get("max_num_batched_tokens") or 8192)
    mns = int(serve.get("max_num_seqs") or 1024)
    cites["batch"] = V + "vllm/engine/arg_utils.py:3057-3086,3250-3320"
    # capture: sm90 legacy_max_tokens 512 (V:vllm/config/compilation.py:128-138; vllm/platforms/cuda.py:640-652),
    # max = min(max_num_seqs*q*2, 512) (V:vllm/config/vllm.py:2663-2669). gpt-oss model override: token sizes to
    # 1024, decode requests to min(1024, max_num_seqs) (V:vllm/model_executor/models/config.py:1130-1166).
    if arch in CAPTURE_OVERRIDE:
        max_tok, tok_sizes, dec_sizes = CAPTURE_OVERRIDE[arch](dict(q=q, mns=mns, mnbt=mnbt), serve)
        dec_max_reqs = max(dec_sizes) if dec_sizes else 0
        cites["capture"] = "CAPTURE_OVERRIDE[" + arch + "]"
    elif arch == "GptOssForCausalLM":
        max_tok = 1024
        tok_sizes = sorted(set([1, 2, 4] + list(range(8, 256, 8)) + list(range(256, 1009, 16)) + [1024]))
        dec_max_reqs = min(1024, mns)
        dec_sizes = capture_tokens(dec_max_reqs)
        cites["capture"] = V + "vllm/model_executor/models/config.py:1130-1166; vllm/config/vllm.py:2894-2999"
    elif _user_capture(serve) != (None, None):
        # stated max_cudagraph_capture_size / cudagraph_capture_sizes (V:vllm/config/vllm.py:2641-2792): a stated max
        # skips the platform default and the uniform-decode extras; max = min(max_num_batched_tokens, stated);
        # sizes [1,2,4] + 8..248/8 + 256../16 up to it, plus max_num_batched_tokens if within; stated sizes are
        # taken as given (<= max_num_batched_tokens); the final max is the largest size (valid_max_size, :2769-2792).
        # Steps above it run eager; FULL decode keys are the sizes that are exact multiples of q.
        user, user_sizes = _user_capture(serve)
        if user_sizes:
            tok_sizes = sorted(x for x in set(int(v) for v in user_sizes) if x <= mnbt)
        else:
            m = min(mnbt, int(user))
            tok_sizes = [i for i in (1, 2, 4) if i <= m]
            if m >= 8:
                tok_sizes += list(range(8, min(m + 1, 256), 8))
            if m >= 256:
                tok_sizes += list(range(256, m + 1, 16))
            if mnbt <= m and mnbt not in tok_sizes:
                tok_sizes.append(mnbt)
            tok_sizes = sorted(set(tok_sizes))
        max_tok = tok_sizes[-1] if tok_sizes else 0
        dec_sizes = [x // q for x in tok_sizes if x % q == 0 and x // q <= mns]
        dec_max_reqs = max(dec_sizes) if dec_sizes else 0
        cites["capture"] = V + "vllm/config/vllm.py:2641-2792 (stated capture size)"
    else:
        max_tok = min(mns * q * 2, 512)
        tok_sizes = capture_tokens(max_tok)
        # uniform decode (q > 1): request counts [1,2,4,8..248/8,256../16] with n*q <= the capture ceiling
        # (V:vllm/config/vllm.py:2670-2707); q == 1: the token grid itself
        dec_sizes = [n for n in capture_tokens(min(mns, 512)) if n * q <= max_tok] if q > 1 else list(tok_sizes)
        dec_max_reqs = max(dec_sizes)
        cites["capture"] = V + "vllm/config/vllm.py:2663-2766,2928-2936; vllm/config/compilation.py:128-138"
    # compile: breakable-cudagraph architectures run compile mode NONE (V:vllm/config/vllm.py:99-141,936-960). The run's
    # own statement (settings.env VLLM_USE_BREAKABLE_CUDAGRAPH, settings.compilation_config.mode; e2e/CONFIG_AUDIT.md
    # section 3a) must agree with the builder: BREAKABLE builders lower the eager, unfused path (no Inductor fusion,
    # eager split ops, NL+1 graph segments), the others the Inductor-fused one. A disagreement is refused, not priced.
    breakable = arch in BREAKABLE
    env = {str(a): str(b) for a, b in dict(serve.get("env") or {}).items()}
    ccfg = serve.get("compilation_config") if isinstance(serve.get("compilation_config"), dict) else {}
    st_b = env.get("VLLM_USE_BREAKABLE_CUDAGRAPH")
    st_off = str(ccfg.get("mode", serve.get("compilation_mode", ""))).upper() in ("0", "NONE")
    if st_b is not None and (st_b.strip().lower() in ("1", "true", "yes", "on")) != breakable:
        raise SystemExit(f"recipe {ENGINE}-{VERSION}: {arch}: VLLM_USE_BREAKABLE_CUDAGRAPH={st_b} but the builder lowers "
                         f"{'breakable graphs' if breakable else 'the Inductor-compiled path'}")
    if st_off and not breakable:
        raise SystemExit(f"recipe {ENGINE}-{VERSION}: {arch}: compilation mode NONE stated; the builder lowers Inductor fusions only")
    # MoE kernel: the backend the run dispatched (settings.moe_backend; CONFIG_AUDIT.md section 3b). Builders that have
    # one lowering per backend read cfg["moe_backend"] and refuse a backend they have no lowering for.
    moe_backend = str(serve.get("moe_backend") or "auto").lower()
    cfg = dict(arch=arch, tp=tp, dp=dp, harness=harness, ep=tp * dp if ep_on else 1, moe_tp=1 if ep_on else tp, kv8=kv8, spec_k=k, q=q,
               acceptance=serve.get("acceptance"), max_num_batched_tokens=mnbt, max_num_seqs=mns,
               max_capture=max_tok, tok_sizes=tok_sizes, dec_sizes=dec_sizes, dec_max_reqs=dec_max_reqs, breakable=breakable,
               env=env, moe_backend=moe_backend, compile_off=breakable or st_off,
               async_sched=_async_of(serve), block=int(serve.get("block_size") or (128 if arch.startswith("MiniMaxM3") else 64)),
               H=graph.hidden, V=graph.vocab, cites=cites, _nl=graph.n_layers)
    cites["async"] = V + "vllm/config/vllm.py:1864-1891 (None -> True, mp executor; no spec-decode exclusion); vllm/config/scheduler.py:304" \
        + ("" if cfg["async_sched"] else "; stated async_scheduling false: EngineCore.step, schedule -> execute -> update in series")
    cites["block"] = V + "vllm/config/cache.py:185,481-490"
    gen, gsrc = GEN_CONFIG.get(arch, ({}, "no generation_config read: greedy-free gumbel default (guessed)"))
    cfg["sampler"] = ("topk_topp" if gen.get("top_k") else "topp" if gen.get("top_p", 1.0) < 1.0 else "gumbel")
    # the request's sampling (settings.sampling: "greedy", or {temperature, top_k, top_p}; CONFIG_AUDIT.md section 3g):
    # unstated = the client sends none, so generation_config applies (vllm bench serve, V:vllm/benchmarks/serve.py:
    # 2314-2349). temperature 0 is greedy: argmax only (all_greedy).
    smp = serve.get("sampling")
    if isinstance(smp, str):
        smp = {"temperature": 0.0} if smp.lower() == "greedy" else json.loads(smp) if smp.strip().startswith("{") else {}
    if isinstance(smp, dict) and smp:
        if float(smp.get("temperature", gen.get("temperature", 1.0))) == 0.0:
            cfg["sampler"] = "greedy"
        else:
            g2 = {**gen, **smp}
            cfg["sampler"] = ("topk_topp" if g2.get("top_k") and int(g2["top_k"]) > 0 else
                              "topp" if float(g2.get("top_p", 1.0)) < 1.0 else "gumbel")
        gsrc = "stated sampling " + json.dumps(smp, sort_keys=True)
    if harness == "fpm":
        cfg["sampler"] = "random"     # SamplingParams(max_tokens=...) built by the harness: no top-k/top-p (shared.py)
        gsrc = "FPM harness SamplingParams defaults (step/shared.py)"
    cites["sampler"] = (V + "vllm/v1/worker/gpu/sample/sampler.py:93-95,225-355; vllm/v1/sample/ops/topk_topp_sampler.py:"
                        "341-375; generation_config " + gsrc)
    cfg["config"] = graph.config if "text_config" not in graph.config else {**graph.config, **graph.config["text_config"]}
    cfg["host_cpu"] = serve.get("host_cpu")      # BLIS_EXP_STEPCOST_CMD_HOST_CPU; keys future host coefficients
    cfg["summary"] = dict(host_cpu=cfg["host_cpu"], model=graph.name, arch=arch, tp=tp, dp=dp, harness=harness, ep=cfg["ep"], kv="fp8" if kv8 else "bf16", spec_k=k,
                          acceptance=cfg["acceptance"], mnbt=mnbt, mns=mns, max_capture=max_tok,
                          full_decode_max_reqs=dec_max_reqs, compile="NONE (breakable graphs)" if breakable else "inductor O2",
                          sampler=cfg["sampler"])
    return cfg


# ============================================================================ geometry
def _pad(t, sizes):
    for s in sizes:
        if s >= t:
            return s
    return t


def geometry(batch, cfg):
    """[[new, ctx], ...] -> step facts. A request is a decode (vLLM's reorder threshold, query len <= 1 + k,
    V:vllm/v1/attention/backends/utils.py reorder_batch_threshold; MLA/sparse backends split decode/prefill by
    it) iff new <= q and ctx > 0; otherwise a prefill chunk. The hook carries no Drafts/PromptLen, so a final
    prefill chunk of <= q tokens is priced as a decode (protocol limit, noted in HOST_BOUNDARY.md)."""
    q = cfg["q"]
    new = np.array([r[0] for r in batch], float)
    ctx = np.array([r[1] for r in batch], float)
    dec = (new <= q) & (ctx > 0)
    B, T = len(batch), float(new.sum())
    g = dict(B=B, T=T, q=q)
    g["Bd"] = int(dec.sum())
    g["Td"] = float(new[dec].sum())
    g["qd"] = int(round(new[dec].mean())) if dec.any() else 0
    g["ctxd"] = int(round((ctx[dec] + new[dec]).mean())) if dec.any() else 0   # keys a decode query block sees
    p = ~dec
    g["Bp"] = int(p.sum())
    g["Pp"] = float(new[p].sum())
    g["sqp"] = int(round(new[p].mean())) if p.any() else 0
    g["skp"] = int(round((ctx[p] + new[p]).mean())) if p.any() else 0
    g["skp_max"] = int((ctx[p] + new[p]).max()) if p.any() else 0
    g["pfx"] = int(round(ctx[p].mean())) if p.any() else 0
    uniform = dec.all() and np.all(new == q)
    if uniform and B <= cfg["dec_max_reqs"]:
        mode = "FULL"
        Tg = _pad(B, cfg["dec_sizes"]) * q
    elif T <= cfg["max_capture"]:
        mode = "PIECEWISE"
        Tg = _pad(int(T), cfg["tok_sizes"])
    else:
        mode = "EAGER"
        Tg = int(T)
    g.update(mode=mode, Tg=int(Tg), graph=int(mode != "EAGER"), agraph=int(mode == "FULL"))
    return g


def draft_view(g, cfg, j):
    """MTP drafter pass j (V:vllm/v1/worker/gpu/spec_decode/target_dependent_ar/speculator.py:142-246,350-492;
    autoregressive/speculator.py:36-52,214-274): pass 0 runs over the target's padded tokens with the target's
    metadata and mode; passes 1..k-1 run one token per request, FULL_DECODE_ONLY graphs up to max_num_seqs."""
    if j == 0:
        return dict(g, draft=0)
    B = g["B"]
    ctx = int(round((g["ctxd"] * g["Bd"] + g["skp"] * g["Bp"]) / max(B, 1))) + j
    full = B <= cfg["max_num_seqs"]
    return dict(B=B, T=float(B), q=1, Bd=B, Td=float(B), qd=1, ctxd=ctx, Bp=0, Pp=0.0, sqp=0, skp=0, skp_max=0, pfx=0,
                mode="FULL" if full else "EAGER", Tg=_pad(B, cfg["tok_sizes"]) if full else B,
                graph=int(full), agraph=int(full), draft=j)


# ============================================================================ launch helpers (one key -> row 0)
R0 = np.zeros(1, np.int64)
THETA = None      # set by stepmodel.StepModel (the theta every price uses); _cat resolves runtime choices with it


def _cat(parts, graph=None):
    """Launch sequences of one op in series. A part with several alts (a runtime choice we cannot resolve, e.g.
    cuBLAS candidates) is resolved to its cheapest alt here, at the theta the StepModel prices with (THETA):
    parts run in series and their choices are independent, so the min of the sum is the sum of the per-part mins.
    (A plain concat would let an alt holding only one GEMM's candidate win the whole op's min.)"""
    parts = [p for p in parts if p is not None and len(p)]
    if not parts:
        return None
    out = []
    for p in parts:
        if p["alt"].nunique() > 1:
            import stepmodel as _SM
            if THETA is None:
                raise RuntimeError("_cat: THETA unset (StepModel sets it before lowering)")
            # every alt priced in one evaluation, each as price_launches prices it alone (stepmodel.price_alts)
            alts, G, Hh = _SM.price_alts(p, THETA)
            best = None
            for a, g, hh in zip(alts, G, Hh):
                if best is None or g + hh < best[0]:
                    best = (g + hh, a)
            p = p[p["alt"] == best[1]].copy()
        out.append(p)
    L = pd.concat(out, ignore_index=True)
    L["alt"] = 0
    L["row"] = 0
    if graph is not None:
        L["graph"] = int(graph)
    return L


def ew(name, elems, rbytes, wbytes, cite, cc=2.0, sfu=0.0, guessed=0, graph=1, threads=256, vec=8):
    elems = max(float(elems), 1.0)
    grid = max(1.0, math.ceil(elems / (threads * vec)))
    return launch.frame(R0, name=name, grid=grid, occ=min(32, 2048 // threads), u_cc=cc * elems / grid,
                        u_sfu=sfu * elems / grid, hbm_bytes=float(rbytes) + float(wbytes), graph=graph,
                        guessed=guessed, cite=cite)


_GEMM_FRAMES = {}


def _gemm_ks(M, kind):
    if kind == "fp8_block":
        return "FlashInferFp8BlockScaledMMKernel" if M < 32 else "DeepGemmFp8BlockScaledMMKernel"
    return "torch.nn.functional.linear"


def _gemm_frame(M, N, K, kind):
    """LG.gemm's launches for one (M, N, K) (row 0). lower_gemm lowers rows independently and its cost is mostly
    per call, so a miss lowers a window of M values with the same kernel source in one call (speed only; the
    frames are the ones a one-row call returns, step/verify_fastpath.py)."""
    k = (M, N, K, kind)
    hit = _GEMM_FRAMES.get(k)
    if hit is not None:
        return hit
    import fastpath
    ks = _gemm_ks(M, kind)
    win = fastpath.PRIME["T"] if fastpath.PRIME["T"] is not None else range(max(1, M - 32), M + 224)
    Ms = [M] + [m for m in win if m != M and _gemm_ks(m, kind) == ks and (m, N, K, kind) not in _GEMM_FRAMES]
    for c0 in range(0, len(Ms), 256):
        Mc = Ms[c0:c0 + 256]
        d = pd.DataFrame({"m": Mc, "n": N, "k": K, "gemm_dtype": "fp8_block" if kind == "fp8_block" else "bfloat16",
                          "kernel_source": ks, "collection": GEMM_COLL, "fw": "vllm", "version": GEMM_COLL.split("/")[1]})
        L = LG.gemm(d)
        rows = L["row"].to_numpy(np.int64)
        order = np.argsort(rows, kind="stable")
        L = L.iloc[order].reset_index(drop=True)
        rows = rows[order]
        cuts = np.searchsorted(rows, np.arange(len(Mc) + 1))
        for i, m in enumerate(Mc):
            f = L.iloc[cuts[i]:cuts[i + 1]].reset_index(drop=True)
            f["row"] = 0
            _GEMM_FRAMES[(m, N, K, kind)] = f
    return _GEMM_FRAMES[k]


def gemm(M, N, K, kind, cite, graph=1):
    """kind: 'fp8_block' (FlashInferFp8DeepGEMMDynamicBlockScaledKernel: M<32 FlashInfer fp8_blockscale_gemm_sm90
    swapAB with internal quant, else per_token_group_quant + DeepGEMM fp8_gemm_nt;
    V:vllm/model_executor/kernels/linear/__init__.py:528-539, scaled_mm/flashinfer.py:88-176,282-309) or
    'bf16' (F.linear -> cuBLAS; candidates are alternatives, lowering/cublas_bf16.md). Cold weights (each layer
    its own), as step/compose.py sets."""
    M = int(max(M, 1))
    L = _gemm_frame(M, int(N), int(K), kind).copy()
    if kind == "fp8_block":
        L["guessed"] = np.maximum(L["guessed"], LIBREF_GAP)
    L["cite"] = L["cite"].astype(str) + "; " + cite
    L["graph"] = graph
    if kind == "fp8_block" and FP8_SFA_LAYOUT == "colmajor" and _gemm_ks(M, kind).startswith("DeepGemm"):
        f = SH.sfa_copy(M, K, graph)
        if f is not None:     # the same copy in every alt of the GEMM
            L = pd.concat([L] + [f.assign(alt=a, cite=f["cite"].astype(str) + "; " + cite) for a in sorted(pd.unique(L["alt"]))],
                          ignore_index=True)
    return L


# activation-scale layout of the fp8 block linear's DeepGEMM branch: 'tma_aligned' at the pin (no copy kernel);
# version recipes set 'colmajor' where the code reads so (shared.sfa_copy)
FP8_SFA_LAYOUT = "tma_aligned"


def bmm_bf16(Bh, M, N, K, name, cite, graph=1):
    """Batched bf16 GEMM (torch.bmm over heads, cuBLAS): coarse tile model, guessed (lower_sparse.gemm)."""
    return LS.cat(LS.gemm(R0, M, N, K, False, graph, name, cite, batch=Bh))


def _b():
    return LC._B()


def allreduce(S, n, graph, cite, choice=None):
    """One standalone all-reduce of S bytes over n ranks. choice in 'custom' | 'symm' | 'nccl' (callers pick
    by the pin's size thresholds; V:vllm/distributed/device_communicators/cuda_communicator.py:399-483)."""
    # shared.allreduce: custom (eager: copy into the IPC buffer first), torch symm-mem (copy in, multimem n in 4,6,8 /
    # two_shot, copy out; V:vllm/distributed/device_communicators/symm_mem.py:30-33,128-160), or pynccl; same at the pin
    return SH.allreduce(S, n, graph, cite, choice)


def fused_ar_norm(T, H, n, graph, cite, guessed=1):
    """FlashInfer trtllm_fused_allreduce_norm, one-shot Lamport (kernel internals not read: priced like the
    TRT-LLM one-shot it ports, as step/compose.py does)."""
    return SH.fused_ar_norm(T, H, n, graph, cite, guessed)


def collective(op, S, n, graph, cite):
    b = _b()
    LC.nccl_launch(b, 0, op, n, S, graph, cite_extra=";" + cite, ver=SH.NCCL_VER)
    return b.frame()


# ============================================================================ FA3 (dense attention)
def _fa3_decide(b, sq, sk, Hq, Hkv, d, elem, W, static_cap, page=64):
    """The FA3 per-call decision (tile, split, pack, causal/window) for one varlen call; static_cap is
    vLLM's max_num_splits (32 when the step's tokens <= the max capture size, else 0 = FA3 heuristic)."""
    dr = int(LA.round_hd(d))
    g = Hq // Hkv
    causal = True
    wl = -1
    if W > 0:
        wl = W - 1
        if wl >= sk - 1:
            wl = -1
    if sq == 1 and wl < 0 and not (64 < dr <= 128):
        causal = False
    local = wl >= 0
    if local:
        causal = False
    one_wg = (dr in (64, 128)) and sq * g <= 64 and not local
    BM0, BN0 = LA.fa3_tile("vllm", dr, dr, causal, local, elem, False, one_wg)
    nontma = not ((page % BN0 == 0) and sq * g > BM0 and not local)
    BM, BN = LA.fa3_tile("vllm", dr, dr, causal, local, elem, nontma, one_wg)
    static = static_cap
    kl = sk if not local else max(0, min(sk, wl + 1 + BM))
    nb = -(-kl // BN)
    mb = -(-(sq * g) // BM)
    if static == 0:
        static = LA.splits_heuristic(Hkv * mb, nb, mb, sk * 2 * d * elem, causal or local)
    pack = bool(nontma or static > 1 or g > 1)
    splits = 1
    if static > 1 and b <= 992:
        mbp = -(-(sq * (g if pack else 1)) // BM)
        nh = Hkv if pack else Hq
        bps = math.ceil(b * mbp * (-(-sk // BN)) * 1.1 * nh / SMS)
        splits = max(min(-(-(-(-sk // BN)) // bps), static), 1)
    ovl = LA.fa3_overlap("vllm", dr, dr, local, elem, nontma, one_wg)
    return dict(BM=BM, BN=BN, splits=splits, pack=pack, causal=causal, wl=wl, nontma=nontma, ovl=ovl, b=b, sq=sq,
                sk=sk, H=Hq, Hkv=Hkv, d=d, dv=d, elem=elem, W=W, tokens=b * sq)


def fa3_rows_launches(calls, Hq, Hkv, d, elem, W, aot, cite, graphs, page=64):
    """FA3 launches for many calls at once: calls = [(b, sq, sk, static_cap), ...], graphs = per-call graph flag;
    row i of the result is call i. Row-wise identical to fa3_launches of that call (same decisions, same
    elementwise lowering)."""
    rows = [_fa3_decide(b, sq, sk, Hq, Hkv, d, elem, W, sc, page) for (b, sq, sk, sc) in calls]
    n = len(rows)
    idx = np.arange(n)
    o = {f: np.array([r[f] for r in rows]) for f in rows[0]}
    out = LA.fa3_main_and_tail(idx, o, VFA_PIN, tail_zero=np.full(n, bool(aot)), two_level=True)
    if not aot:
        out.append(LA.tiny(idx, "prepare_varlen_num_blocks", VFA_PIN + ":hopper/flash_api.cpp:685-710", dep=3.0))
    graphs = np.asarray(graphs)
    for f in out:
        f["guessed"] = np.maximum(f["guessed"], LIBREF_GAP)
        f["cite"] = f["cite"].astype(str) + "; " + cite
        f["graph"] = graphs[f["row"].to_numpy(np.int64)]
    return out


def fa3_launches(b, sq, sk, Hq, Hkv, d, elem, W, total_tokens, cap_tokens, aot, cite, graph):
    """vLLM FLASH_ATTN = FA3 on sm90 (V:vllm/platforms/cuda.py:167-179; V:vllm/v1/attention/backends/fa_utils.py:
    95-101). Split rule: max_num_splits 32 when tokens <= max capture size, else 0 = FA3 heuristic
    (V:vllm/v1/attention/backends/flash_attn.py:893-905,995-1005; V:vllm/config/attention.py:64). Window
    (W-1, 0) (V:flash_attn.py:563-566). Tiles/splits/overlap: lower_attention (VFA rules, LIBREF_GAP)."""
    if b <= 0:
        return []
    return fa3_rows_launches([(b, sq, sk, 32 if total_tokens <= cap_tokens else 0)], Hq, Hkv, d, elem, W, aot,
                             cite, [graph])


# ============================================================================ op container
class Op:
    """lower(key) -> launches. Optional (attached to the lower function as .many / .neighbors): many(keys) ->
    launches with row i for keys[i], row-wise identical to lower(keys[i]); neighbors(key) -> keys a later step
    is likely to ask for (prefetched in the same vectorised lowering). Neither changes any price."""
    __slots__ = ("name", "stage", "key", "lower", "rep", "lower_many", "neighbors")

    def __init__(self, name, stage, key, lower, rep=1):
        self.name, self.stage, self.key, self.lower = name, stage, key, lower
        self.rep = rep if callable(rep) else (lambda g, r=rep: r)
        self.lower_many = getattr(lower, "many", None)
        self.neighbors = getattr(lower, "neighbors", None)


def _view_key(view, f):
    """Op key on a view of the step geometry (target or a drafter pass)."""
    def key(g):
        v = view(g)
        return None if v is None else f(v)
    return key


# ============================================================================ per-architecture layer lowerings
# Every builder returns {op_suffix: (key_fn(view_geo) -> tuple|None, lower_fn(key) -> launches)} for one
# layer kind; the caller multiplies by the layer count.

def _moe_frame(T, ks, dt, H, I, E, k, tp, ep, graph, cite, guessed=0):
    md = pd.DataFrame({"kernel_source": [ks], "version": "0.35.0", "moe_dtype": dt, "num_tokens": [int(max(T, 1))],
                       "hidden_size": int(H), "inter_size": int(I), "topk": int(k), "num_experts": int(E),
                       "moe_tp_size": int(tp), "moe_ep_size": int(ep), "distribution": "uniform_random",
                       "collection": "vllm/0.35.0", "fw": "vllm"})
    L = LM.lower_moe_table(md)
    L["graph"] = graph
    L["cite"] = L["cite"].astype(str) + "; " + cite
    if guessed:
        L["guessed"] = 1
    return L


def _router_fp32w(M, E, H, graph):
    """GateLinear fp32 weight (MiniMax): M <= 24 ops.fp32_router_gemm, else CuTe-DSL bf16x3 wgmma
    (V:vllm/model_executor/layers/fused_moe/router/gate_linear.py:54-61,121-144,336-346,445,572-590).
    bf16x3 = three bf16 MMAs per fp32 product: priced as a bf16 GEMM with 3x the FLOPs (tile guessed)."""
    if M <= 24:
        fl = 2.0 * M * E * H
        return launch.frame(R0, name="fp32_router_gemm", grid=E, occ=8, u_cc=fl / E,
                            hbm_bytes=E * H * 4 + M * H * 2 + M * E * 4, l2_bytes=E * H * 4 + E * M * H * 2 + M * E * 4,
                            graph=graph, guessed=1, cite=V + "vllm/model_executor/layers/fused_moe/router/gate_linear.py:121-144")
    L = LS.cat(LS.gemm(R0, M, E, H, False, graph, "cute_router_bf16x3", V + "gate_linear.py:572-590 (bf16x3, guessed tile)"))
    for c in ("u_tc_bf16",):
        L[c] = L[c] * 3
    L["hbm_bytes"] = L["hbm_bytes"] + E * H * 2   # fp32 weight split hi/lo bf16
    L["guessed"] = 1
    return L


# ---------------------------------------------------------------- MiniMax-M2 (M2.5): torch.compile O2
def layers_minimax_m2(graph, cfg, kind):
    H, tp = cfg["H"], cfg["tp"]
    att = graph.node(kind, op="Attention")
    HQ, HKV, D = att["n_q"], att["n_kv"], att["d_h"]
    Hq, Hk = HQ // tp, max(HKV // tp, 1)
    ex = graph.node(kind, role="experts")
    E, K8, I = ex["experts"], ex["top_k"], ex["n"]
    rot = int(SH.model_fact(graph, "rotary_dim", D))    # catalog graph / its source config.json (shared.CONFIG_FACTS)
    M = "vllm/model_executor/models/minimax_m2.py"
    elem = 1 if cfg["kv8"] else 2
    ops = {}
    ops["qkv_proj"] = (lambda v: (v["Tg"], v["graph"]),
                       lambda k: gemm(k[0], (Hq + 2 * Hk) * D, H, "fp8_block", V + M + ":301-313", k[1]))
    ops["o_proj"] = (lambda v: (v["Tg"], v["graph"]),
                     lambda k: gemm(k[0], H, Hq * D, "fp8_block", V + M + ":301-313", k[1]))

    def qknorm(k):
        T, gph = k
        # shared.qknorm_tp (as read at v0.25.1; at the pin the same rms_norm_tp.py structure, :23-27,153-252,393-420;
        # tp == 1 runs variance + apply here)
        return SH.qknorm_tp(T, tp, (Hq + Hk) * D, gph, V + "vllm/model_executor/layers/minimax_rms_norm/rms_norm_tp.py:23-27,153-252,393-420",
                            tp1_fused=False)
    ops["qk_norm"] = (lambda v: (v["Tg"], v["graph"]), qknorm)
    ops["rope"] = (lambda v: (v["Tg"], v["graph"]),
                   lambda k: ew("rope_neox_inductor", k[0] * (Hq + Hk) * rot, k[0] * (Hq + Hk) * rot * 2 + k[0] * rot * 4,
                                k[0] * (Hq + Hk) * rot * 2, V + M + ":194-203,243 (native -> Inductor)", cc=4, guessed=1, graph=k[1]))
    ops.update(_fa3_attention_ops(cfg, Hq, Hk, D, elem, W=0, aot=True, cite=V + "vllm/v1/attention/backends/flash_attn.py:482,737-741,995-1005"))
    ops["router"] = (lambda v: (v["Tg"], v["graph"]), lambda k: _router_fp32w(k[0], E, H, k[1]))
    ks = "vllm_fp8moe_flashinfer_cutlass_flashinferexperts" if cfg["ep"] > 1 else "vllm_fp8moe_triton_tritonexperts"
    # EP with DP 1: no dispatch/combine; each rank runs its E/ep local experts on all tokens, then a TP all-reduce
    # outside moe_forward (V:vllm/model_executor/layers/fused_moe/config.py:1093-1096; runner/moe_runner.py:533-539).
    # Backend: Hopper block-fp8, EP>1 -> FLASHINFER_CUTLASS, else TRITON (V:.../fused_moe/oracle/fp8.py:128-138,543-547);
    # FlashInfer autotuned at warm-up (V:vllm/model_executor/warmup/kernel_warmup.py:407-415) vs lowered default tactic.
    ops["moe"] = (lambda v: (v["Tg"], v["graph"]),
                  lambda k: _moe_frame(k[0], ks, "fp8_block", H, I, E, K8, cfg["moe_tp"], cfg["ep"], k[1],
                                       V + "vllm/model_executor/layers/fused_moe/oracle/fp8.py:128-138,543-547",
                                       guessed=int(cfg["ep"] > 1)))
    ops["ar_norm"] = (lambda v: (v["Tg"], v["graph"]), lambda k: _ar_norm_inductor(k, H, tp, 2))
    return ops


def _ar_norm_inductor(k, H, tp, n_per_layer, eager_pyops=False):
    """n_per_layer hidden-state all-reduces with the next add+RMSNorm, torch.compile path (shared.ar_norm): the
    FlashInfer AR+RMSNorm fusion applies for S <= {TP2 64, TP4 2, TP8 0.5} MiB on sm90 (V:vllm/config/vllm.py:
    232-255,3017-3037; vllm/compilation/passes/fusion/allreduce_rms_fusion.py:996-1001,1093-1105); else custom AR below
    min(table, 8 MiB) (TP8 256 KiB), torch symm-mem to 32 MiB (TP4) / 64 MiB (TP8), NCCL above
    (V:vllm/distributed/device_communicators/cuda_communicator.py:399-483, custom_all_reduce.py:141,249-263,
    all_reduce_utils.py:31-37,58-64), then the Inductor add+RMSNorm (V:vllm/platforms/cuda.py:773-801).
    eager_pyops: add the eager Python host work of each call (shared.EAGER) on eager keys."""
    T, gph = k
    L, kind = SH.ar_norm(T, H, tp, gph, V + "vllm/platforms/cuda.py:773-801")
    if eager_pyops and not gph and kind:
        L = SH.add_pyops(L, SH.EAGER[kind])
    L = pd.concat([L] * n_per_layer, ignore_index=True)
    L["alt"] = 0
    return L


def _fa3_attention_ops(cfg, Hq, Hk, D, elem, W, aot, cite, sinks=False, cap=None, page=64, mark=None, q_quant=None):
    """FA3 varlen: one call over decode and prefill rows in reality; priced as a decode group + a prefill group
    at their mean shapes (mixed-batch split: guessed). Plus reshape_and_cache_flash (separate split op,
    V:vllm/config/compilation.py:971-995,1357-1386). Attention runs outside PIECEWISE graphs.
    Version recipes pass: cap (the token count up to which FA3 gets the static split cap 32), page (KV block),
    mark (relabel, e.g. FLASHINFER priced with this lowering), q_quant (cite: the fp8 query quant that runs inside
    the piece before the split op, Tg x Hq x D elements)."""
    cap = cfg["max_capture"] if cap is None else cap
    mark = mark or (lambda L: L)

    # the two attention split ops (unified_kv_cache_update, unified_attention_with_output) run outside the graph
    # unless FULL: their Python host work (shared.EAGER['attn']) rides on the kv write's launch (one per layer)
    def kvw(k):
        T, gph = k
        L = LA.kv_store(R0, tokens=np.array([T]), Hkv=Hk, d=D, dv=D, elem_kv=elem, name="reshape_and_cache_flash",
                        cite=V + "csrc/cache_kernels.cu (reshape_and_cache_flash)").assign(graph=gph)
        if not gph:
            L["host_ops"] = L["host_ops"].to_numpy(float) + SH.EAGER["attn"]
        return mark(L)

    def kvw_many(keys):
        T = np.array([k[0] for k in keys])
        L = LA.kv_store(np.arange(len(keys)), tokens=T, Hkv=Hk, d=D, dv=D, elem_kv=elem, name="reshape_and_cache_flash",
                        cite=V + "csrc/cache_kernels.cu (reshape_and_cache_flash)")
        g = np.array([k[1] for k in keys])[L["row"].to_numpy(np.int64)]
        L["graph"] = g
        L["host_ops"] = L["host_ops"].to_numpy(float) + np.where(g == 0, SH.EAGER["attn"], 0.0)
        return mark(L)
    kvw.many = kvw_many
    kvw.neighbors = lambda k: [(T, k[1]) for T in range(max(1, k[0] - 16), k[0] + 112)]

    # key (b, q, sk, cap flag, graph): the step's token count enters FA3 only through the split cap
    def att(k):
        b, q, sk, small, gph = k
        return mark(_cat(fa3_rows_launches([(b, q, sk, 32 if small else 0)], Hq, Hk, D, elem, W, aot, cite, [gph], page), gph))

    def att_many(keys):
        out = fa3_rows_launches([(b, q, sk, 32 if small else 0) for (b, q, sk, small, g) in keys], Hq, Hk, D,
                                elem, W, aot, cite, [k[4] for k in keys], page)
        L = pd.concat(out, ignore_index=True)
        L["alt"] = 0
        return mark(L)
    att.many = att_many
    # decode: the mean context grows ~q per step and the decode count drifts; prefetch the box around it
    att.neighbors = lambda k: [(b, k[1], sk, k[3], k[4]) for b in range(max(1, k[0] - 3), k[0] + 4)
                               for sk in range(max(1, k[2] - 8), k[2] + 56)]
    out = {"kv_write": (lambda v: (int(v["T"]), v["agraph"]), kvw),
           "attn_decode": (lambda v: (v["Bd"], v["qd"], v["ctxd"], int(v["T"] <= cap), v["agraph"]) if v["Bd"] else None, att),
           "attn_prefill": (lambda v: (v["Bp"], v["sqp"], v["skp"], int(v["T"] <= cap), v["agraph"]) if v["Bp"] else None, att)}
    if q_quant:
        # static per-tensor QuantFP8 of q for the fp8 KV cache, traced into the piece (captured under PIECEWISE)
        def qq(k):
            Tg, gph = k
            n = Tg * Hq * D
            return mark(LA.elementwise(R0, "q_scaled_fp8_quant", n, n * 3.0, q_quant, ops_per_elem=3).assign(graph=gph))
        out["q_quant"] = (lambda v: (v["Tg"], v["graph"]), qq)
    return out


# ---------------------------------------------------------------- gpt-oss: torch.compile O2
def layers_gpt_oss(graph, cfg, kind):
    H, tp = cfg["H"], cfg["tp"]
    att = graph.node(kind, op="Attention")
    HQ, HKV, D = att["n_q"], att["n_kv"], att["d_h"]
    W = int(att.get("window", 0) or 0)
    Hq, Hk = HQ // tp, max(HKV // tp, 1)
    ex = graph.node(kind, role="experts")
    E, K4, I = ex["experts"], ex["top_k"], ex["n"]
    I_rank = int(math.ceil(I / tp / 64) * 64)   # 720 -> 768 (V:vllm/model_executor/layers/quantization/mxfp4.py:1054-1060)
    G = "vllm/model_executor/models/gpt_oss.py"
    ops = {}
    ops["qkv_proj"] = (lambda v: (v["Tg"], v["graph"]),
                       lambda k: gemm(k[0], (Hq + 2 * Hk) * D, H, "bf16", V + G + ":142-156 (bf16 F.linear + bias; bias fusion guessed)", k[1]))
    ops["o_proj"] = (lambda v: (v["Tg"], v["graph"]),
                     lambda k: gemm(k[0], H, Hq * D, "bf16", V + G + ":142-156", k[1]))
    ops["rope"] = (lambda v: (v["Tg"], v["graph"]),
                   lambda k: ew("rope_yarn_inductor", k[0] * (Hq + Hk) * D, k[0] * (Hq + Hk) * D * 2 + k[0] * D * 4,
                                k[0] * (Hq + Hk) * D * 2, V + G + ":116-131; vllm/config/compilation.py:1549-1562", cc=4, guessed=1, graph=k[1]))
    # FA3 with s_aux sinks (sink term in the softmax epilogue not priced: guessed small); two window configs ->
    # no AOT scheduling (V:vllm/v1/attention/backends/flash_attn.py:871-891)
    ops.update(_fa3_attention_ops(cfg, Hq, Hk, D, 2, W=W, aot=False,
                                  cite=V + "vllm/v1/attention/backends/flash_attn.py:563-566,595,871-905,1226-1228,1531-1566 (s_aux sinks, guessed cost 0)"))
    ops["router"] = (lambda v: (v["Tg"], v["graph"]),
                     lambda k: gemm(k[0], E, H, "bf16", V + "vllm/model_executor/layers/fused_moe/router/gate_linear.py:87-92,386-401 (bias -> plain F.linear)", k[1]))
    ops["moe"] = (lambda v: (v["Tg"], v["graph"]),
                  lambda k: _moe_frame(k[0], "vllm_gptossmxfp4moe_triton_oaitritonmxfp4expertsmonolithic", "w4a16_mxfp4",
                                       H, I_rank * cfg["moe_tp"], E, K4, cfg["moe_tp"], cfg["ep"], k[1],
                                       V + "vllm/model_executor/layers/fused_moe/oracle/mxfp4.py:460-498,846-866; "
                                       "experts/gpt_oss_triton_kernels_moe.py:665-675,762-856 (TK v3.5.1 routing 5 launches + 2 matmul_ogs + _reduce_grouped)"))
    ops["ar_norm"] = (lambda v: (v["Tg"], v["graph"]), lambda k: _ar_norm_inductor(k, H, tp, 2))
    return ops


# ---------------------------------------------------------------- GLM-5.x (GlmMoeDsa): breakable graphs, no compile
def layers_glm_dsa(graph, cfg, kind, stage="fwd"):
    """vllm/models/deepseek_v32/nvidia/ (V:vllm/models/deepseek_v32/__init__.py:17-23). Compile mode NONE, all
    fusion hand-written; mixed batches run the indexer + sparse attention + W_UV eagerly between breakable-graph
    segments (V:vllm/compilation/breakable_cudagraph.py:75-125; vllm/models/deepseek_v32/attention.py:534-750)."""
    H, tp, c = cfg["H"], cfg["tp"], cfg["config"]
    A = "vllm/models/deepseek_v32/attention.py"
    mla = next(n for n in graph.nodes(kind) if n.get("op") == "Attention" and n.get("kind") == "sparse_mla")
    HQ = mla["n_q"]
    Hl = HQ // tp
    lat, rope = mla["kv_lora_rank"], mla["qk_rope_head_dim"]
    nope, vd, ql = int(c["qk_nope_head_dim"]), int(c["v_head_dim"]), int(c["q_lora_rank"])
    topk = mla["index_topk"]
    indexed = graph.node(kind, role="block_index_scores") is not None
    ih, idd = int(c["index_n_heads"]), int(c["index_head_dim"])
    kv8 = cfg["kv8"]
    kv_tok = 656 if kv8 else (lat + rope) * 2   # fp8_ds_mla record vs bf16 576 (V:.../mla_attention.py:381-391)
    moe = graph.node(kind, role="experts") is not None
    shard_min = 1024       # ShardQ minimum prefill tokens (V:vllm/config/attention.py:151-187); off for MTP layers
    is_draft = stage == "draft"
    skip_idx = lambda v: is_draft and v.get("draft", 0) >= 1 and graph.name.startswith("glm-5.3")  # index_share_for_mtp_iteration
    ops = {}
    T_ = lambda v: (v["Tg"], v["graph"])

    # AR + norm (x2 per layer): FlashInfer fused AR+RMSNorm <= 0.5 MiB (<= 42 tokens), else torch symm-mem AR then
    # RMSNorm; >= 1024 tokens residual sequence parallel: reduce-scatter -> norm on the shard -> all-gather
    # (V:vllm/model_executor/layers/fused_allreduce_rms_norm.py:40-104; vllm/models/deepseek_v32/nvidia/model.py:
    # 141-169,228-243; attention.py:348-360)
    def ar_norm(k):
        T, gph = k
        S = T * H * 2.0
        parts = []
        if S <= 0.5 * 2**20:
            parts.append(fused_ar_norm(T, H, tp, gph, V + "vllm/model_executor/layers/fused_allreduce_rms_norm.py:40-104"))
        elif T >= 1024:
            C = V + "vllm/models/deepseek_v32/nvidia/model.py:141-169,228-243 (residual SP)"
            parts.append(collective("reduce_scatter", S, tp, gph, C))
            parts.append(ew("rmsnorm_shard", T * H / tp, T * H * 4 / tp, T * H * 2 / tp, C, cc=5, graph=gph))
            parts.append(collective("all_gather", S, tp, gph, C + " (guessed payload: full hidden)"))
        else:
            parts.append(allreduce(S, tp, gph, V + "vllm/distributed/device_communicators/cuda_communicator.py:399-470", "symm"))
            parts.append(ew("rmsnorm", T * H, T * H * 4, T * H * 2, V + "vllm/model_executor/layers/fused_allreduce_rms_norm.py", cc=5, graph=gph))
        L = _cat(parts, gph)
        return pd.concat([L, L], ignore_index=True)
    ops["ar_norm"] = (T_, ar_norm)
    ops["qkv_a_proj"] = (T_, lambda k: gemm(k[0], ql + lat + rope, H, "fp8_block", V + A + ":259,342", k[1]))
    if indexed:
        ops["index_wk_weights"] = (lambda v: None if skip_idx(v) else T_(v),
                                   lambda k: gemm(k[0], idd + ih, H, "bf16", V + A + ":86-87,343-344; vllm/model_executor/layers/sparse_attn_indexer.py:1832-1903", k[1]))
    # fused_norm_rope: q/kv RMSNorm + k_pe RoPE + index-K norm/RoPE/fp8 quant + index cache write + MLA KV write
    # (V:vllm/models/deepseek_v32/attention.py:441-472; common/kernels.py:122,522), one Triton kernel
    ops["fused_norm_rope"] = (T_, lambda k: ew("fused_norm_rope", k[0] * (ql + lat + rope + (idd if indexed else 0)),
                                               k[0] * (ql + lat + rope + idd) * 2, k[0] * (ql + lat) * 2 + k[0] * kv_tok + k[0] * (idd + 4),
                                               V + A + ":441-472", cc=8, sfu=0.05, graph=k[1]))
    ops["q_b_proj"] = (T_, lambda k: gemm(k[0], Hl * (nope + rope), ql, "fp8_block", V + A + ":485", k[1]))
    # W_UK_T absorbed BMM: decode and sparse-MQA prefill (V:attention.py:306-316,490-494)
    ops["bmm_uk"] = (T_, lambda k: bmm_bf16(Hl, k[0], lat, nope, "bmm_w_uk_t", V + A + ":306-316,490-494", k[1]))
    if indexed:
        ops["index_wq_b"] = (lambda v: None if skip_idx(v) else T_(v),
                             lambda k: gemm(k[0], ih * idd, ql, "fp8_block", V + A + ":496-498", k[1]))
    ops["fused_q"] = (T_, lambda k: ew("fused_q", k[0] * (Hl * rope + (ih * idd if indexed else 0)),
                                       k[0] * (Hl * rope + ih * idd) * 2, k[0] * (Hl * rope * 2 + ih * (idd + 4)),
                                       V + A + ":502-516; common/kernels.py:976-1060", cc=6, graph=k[1]))
    SI = "vllm/model_executor/layers/sparse_attn_indexer.py"

    def shard(v):
        return (not is_draft) and v["Pp"] >= shard_min

    if indexed:
        # indexer, prefill rows: cp_gather_indexer_k_quant_cache -> DeepGEMM fp8 MQA logits -> top_k_per_row_prefill
        # (V:SI:843-1095; vllm/model_executor/layers/indexer_topk.py:408-430); ShardQ: each rank scores Pp/tp tokens
        def idx_pre_key(v):
            if not v["Bp"] or skip_idx(v):
                return None
            sh = shard(v)
            return (int(v["Pp"] / tp) if sh else int(v["Pp"]), v["sqp"], v["skp"], v["Bp"], int(sh))

        def idx_pre(k):
            Tq, sq, sk, bp, sh = k
            if sk <= topk:
                return None
            vis = max(sk - sq / 2.0, 1.0)
            parts = [ew("cp_gather_indexer_k_quant_cache", bp * sk * (idd + 4), bp * sk * (idd + 4), bp * sk * (idd + 4),
                        V + SI + ":843-900", cc=1, graph=0)]
            parts += LS.mqa_logits_ragged(R0, Tq, ih, idd, Tq * vis, Tq * vis, 0, V + SI + ":900-1000 (DG fp8_fp4_mqa_logits)",
                                          kv_unique_tok=bp * sk / (tp if sh else 1))
            parts += LS.topk_per_row(R0, Tq, vis, topk, 0, V + "vllm/model_executor/layers/indexer_topk.py:408-430", "top_k_per_row_prefill")
            return _cat(parts, 0)
        ops["indexer_prefill"] = (idx_pre_key, idx_pre)

        # decode rows: DeepGEMM fp8_fp4_paged_mqa_logits on [Bd, q] -> cooperative_topk (rows <= 64) / persistent_topk
        def idx_dec_key(v):
            if not v["Bd"] or skip_idx(v):
                return None
            return (v["Bd"], v["qd"], v["ctxd"], v["agraph"])

        def idx_dec(k):
            b, q, ctx, gph = k
            if ctx <= topk:
                return None
            parts = LS.mqa_logits_paged(R0, b, q, ih, idd, ctx, b * ctx, gph, V + SI + ":1101-1300 (DG paged mqa logits)")
            rows = b * q
            if rows <= 64:
                parts += LS.topk_cooperative(R0, rows, ctx, topk, gph, V + "vllm/model_executor/layers/indexer_topk.py:30,325-342", 4)
            else:
                parts += LS.topk_per_row(R0, rows, ctx, topk, gph, V + "indexer_topk.py:325-342 (persistent_topk priced as per-row radix, guessed)",
                                         "persistent_topk", guessed=1)
            return _cat(parts, gph)
        ops["indexer_decode"] = (idx_dec_key, idx_dec)

    # sparse attention (V:vllm/platforms/cuda.py:137-153): bf16 KV -> FLASH_ATTN_MLA_SPARSE (FA3 with q_v, page 1
    # top-k table, V:vllm/v1/attention/backends/mla/flashattn_mla_sparse.py:86-120,219-266); fp8 KV ->
    # FLASHMLA_SPARSE mixed-batch mode, every token through flash_mla_with_kvcache(fp8, indices), heads padded to 64,
    # chunks of 8192 tokens, after Triton convert_req_index_to_global (V:.../mla/flashmla_sparse.py:65-104,1378-1555).
    FS = "vllm/v1/attention/backends/mla/" + ("flashmla_sparse.py:65-104,1378-1555,1703-1725" if kv8 else "flashattn_mla_sparse.py:86-120,219-266")

    def att_key(v):
        sh = shard(v)
        # tokens and heads per rank: ShardQ -> Pp/tp prefill tokens with all heads; decode tokens head-sharded
        return (v["Bd"], v["qd"], v["ctxd"], int(v["Pp"] / tp) if sh else int(v["Pp"]), v["skp"], v["sqp"], int(sh),
                v["agraph"])

    def att(k):
        bd, qd, ctxd, tp_tok, skp, sqp, sh, gph = k
        parts = []
        for (Tt, Hh, valid, uniq, b_, sq_) in ((bd * qd, Hl, min(ctxd, topk), bd * ctxd, bd, qd),
                                               (tp_tok, HQ if sh else Hl, min(max(skp - sqp / 2, 1), topk), tp_tok * 0 + skp * max(1, tp_tok // max(sqp, 1)), tp_tok, 1)):
            if Tt <= 0:
                continue
            g_ = gph if b_ == bd and sq_ == qd else 0
            parts += LS.convert_index(R0, Tt, topk, g_, V + "vllm/v1/attention/backends/mla/sparse_utils.py")
            if kv8:
                parts += LS.fmla_sparse_decode(R0, b_, sq_, 64 if Hh <= 64 else 128, topk, lat + rope, kv_tok, g_,
                                               "FMLA@b18ed744 via " + V + FS, guessed=LIBREF_GAP, kv_unique_tok=uniq)
            else:
                parts += LS.fa3_sparse_mla(R0, Tt, Hh, valid, topk, uniq, g_, V + FS, guessed=LIBREF_GAP)
        if sh:
            C = V + "vllm/v1/attention/ops/shardq.py:1-17; attention.py:678-695 (ShardQ Q/out all-to-all)"
            ploc = tp_tok * tp
            parts.append(collective("alltoall", ploc * Hl * (lat + rope) * 2.0, tp, 0, C))
            parts.append(collective("alltoall", ploc * Hl * lat * 2.0, tp, 0, C))
        return _cat(parts)
    ops["sparse_attn"] = (att_key, att)
    ops["bmm_uv"] = (lambda v: (v["Tg"], v["agraph"]), lambda k: bmm_bf16(Hl, k[0], vd, lat, "bmm_w_uv", V + A + ":742-750 (eager in mixed steps)", k[1]))
    ops["o_proj"] = (T_, lambda k: gemm(k[0], H, Hl * vd, "fp8_block", V + A + ":276-283", k[1]))
    if moe:
        ex = graph.node(kind, role="experts")
        E, K8, I = ex["experts"], ex["top_k"], ex["n"]
        sg = graph.node(kind, role="shared_gate_up")
        Is = sg["n"] // 2

        # router: bf16 weight, fp32 out; cuteDSL M <= 16 else cuBLAS (V:vllm/model_executor/models/deepseek_v2.py:138-148;
        # router/gate_linear.py:302-383); top-k via ops.grouped_topk in the MoE lowering's router (grouped)
        ops["router"] = (T_, lambda k: gemm(k[0], E, H, "bf16", V + "vllm/model_executor/layers/fused_moe/router/gate_linear.py:302-383", k[1]))
        ops["moe"] = (T_, lambda k: _moe_frame(k[0], "vllm_fp8moe_triton_tritonexperts", "fp8_block", H, I, E, K8, cfg["moe_tp"],
                                               cfg["ep"], k[1], V + "vllm/model_executor/layers/fused_moe/oracle/fp8.py:85-151,505-522; experts/triton_moe.py:377-501"))

        # shared expert: separate MLP, aux stream when tokens <= 256 (V:deepseek_v2.py:344-372; runner/shared_experts.py:74-139)
        def shared(k):
            T, gph = k
            st = 1 if T <= 256 else 0
            parts = [gemm(T, 2 * Is // tp, H, "fp8_block", V + "vllm/model_executor/models/deepseek_v2.py:344-372", gph),
                     ew("silu_and_mul", T * Is / tp, T * 2 * Is / tp * 2, T * Is / tp * 2, V + "deepseek_v2.py:344-372", cc=4, sfu=1, graph=gph),
                     gemm(T, H, Is // tp, "fp8_block", V + "deepseek_v2.py:344-372", gph)]
            L = _cat(parts, gph)
            L["stream"] = st
            return L
        ops["shared_expert"] = (T_, shared)
    else:
        gu = graph.node(kind, role="mlp_gate_up")
        Id = gu["n"] // 2
        ops["mlp"] = (T_, lambda k: _cat([gemm(k[0], 2 * Id // tp, H, "fp8_block", V + "vllm/models/deepseek_v32/nvidia/model.py", k[1]),
                                          ew("silu_and_mul", k[0] * Id / tp, k[0] * 2 * Id / tp * 2, k[0] * Id / tp * 2, V + "model.py", cc=4, sfu=1, graph=k[1]),
                                          gemm(k[0], H, Id // tp, "fp8_block", V + "vllm/models/deepseek_v32/nvidia/model.py", k[1])], k[1]))
    return ops


# ---------------------------------------------------------------- MiniMax-M3 (MSA): breakable graphs, no compile
def layers_minimax_m3(graph, cfg, kind):
    """V:vllm/models/minimax_m3/nvidia/model.py (MiniMaxM3SparseForCausalLM, V:vllm/models/minimax_m3/__init__.py:16-22).
    Compile mode NONE (breakable set, V:vllm/config/vllm.py:99-141,936-960); uniform decode FULL graph, mixed steps
    run indexer + sparse attention eagerly (V:.../nvidia/model.py:1215-1226)."""
    H, tp, c = cfg["H"], cfg["tp"], cfg["config"]
    M = "vllm/models/minimax_m3/nvidia/model.py"
    att = graph.node(kind, op="Attention", holds_engine_kv=True)
    HQ, HKV, D = att["n_q"], att["n_kv"], att["d_h"]
    Hq, Hk = HQ // tp, max(HKV // tp, 1)
    sparse = graph.node(kind, role="block_index_scores") is not None
    sac = c.get("sparse_attention_config", {})
    idd = int(sac.get("sparse_index_dim", 128))
    nidx = Hk   # vLLM sets sparse_num_index_heads = num_kv_heads per rank (lower_sparse _geom_msa note)
    T_ = lambda v: (v["Tg"], v["graph"])
    ops = {}
    # AR + gemma norm: fused only for T <= 0.5 MiB/(H*2) = 42 tokens; FFN AR deferred into the next norm; else the
    # standalone order (FlashInfer AR same limit, custom AR < 256 KiB at TP8, symm-mem <= 64 MiB, NCCL)
    def ar_norm(k):
        T, gph = k
        S = T * H * 2.0
        if S <= 0.5 * 2**20:
            L = _cat([fused_ar_norm(T, H, tp, gph, V + M + " (fused AR + gemma norm)")], gph)
        else:
            ch = "custom" if S < 256 * 2**10 else "symm" if S <= 64 * 2**20 else "nccl"
            L = _cat([allreduce(S, tp, gph, V + "vllm/distributed/device_communicators/cuda_communicator.py:399-475", ch),
                      ew("gemma_rmsnorm", T * H, T * H * 4, T * H * 2, V + M, cc=6, graph=gph)], gph)
        return pd.concat([L, L], ignore_index=True)
    ops["ar_norm"] = (T_, ar_norm)
    Nqkv = (Hq + 2 * Hk) * D + ((nidx + 1) * idd if sparse else 0)   # one bf16 GEMM, N 1536 per rank at TP8
    ops["qkv_index_proj"] = (T_, lambda k: gemm(k[0], Nqkv, H, "bf16", V + M + " (fused qkv|index proj)", k[1]))
    ops["qknorm_rope_insert"] = (T_, lambda k: ew("fused_minimax_m3_qknorm_rope_kv_insert", k[0] * Nqkv, k[0] * Nqkv * 2,
                                                  k[0] * Nqkv * 2 + k[0] * (2 * Hk * D + (idd if sparse else 0)) * 2,
                                                  V + M + " (CUDA fused_minimax_m3_qknorm_rope_kv_insert; index cache bf16)", cc=8, graph=k[1]))
    if sparse:
        # Triton MSA on sm90 (MSA kernels need SM100; FlashInfer path needs fp8 KV + index:
        # V:vllm/models/minimax_m3/common/sparse_attention.py:585-638). Kernel lowering from lower_sparse._triton_*
        # (written against vllm@v0.24.0 ops: decode index TARGET 512 vs 4096 at the pin, prefill per-query grid vs
        # the pin's query-tiled Hopper kernel, no split-K): guessed=1. Projections stripped (priced above).
        drop = {"qkv_index_proj", "qknorm_rope_insert", "o_proj", "act_quant_fp8"}

        def msa(phase, b, isl, step, gph):
            df = pd.DataFrame({"fw": ["vllm"], "num_heads": [Hq], "batch_size": [b], "isl": [isl], "step": [step],
                               "kv_cache_dtype": ["bf16"], "gemm_type": ["bfloat16"],
                               "kernel_source": ["vllm_triton"], "collection": ["vllm/0.30.0"]})
            parts = (LS._triton_context if phase == "context" else LS._triton_decode)(np.array([0]), df, np.array([gph]))
            L = _cat(parts, gph)
            L = L[~L["name"].isin(drop)].reset_index(drop=True)
            L["guessed"] = 1
            L["cite"] = L["cite"].astype(str) + "; pin: " + V + "vllm/models/minimax_m3/common/ops/index_topk.py:856-1002, sparse_attn.py:689-749, nvidia/ops/sparse_prefill.py"
            return L
        ops["msa_decode"] = (lambda v: (v["Bd"], v["ctxd"] - 1, v["agraph"]) if v["Bd"] else None,
                             lambda k: msa("generation", k[0], 1, k[1], k[2]))
        ops["msa_prefill"] = (lambda v: (v["Bp"], v["sqp"], v["pfx"]) if v["Bp"] else None,
                              lambda k: msa("context", k[0], k[1], k[2], 0))
    else:
        ops.update(_fa3_attention_ops(cfg, Hq, Hk, D, 2, W=0, aot=True, cite=V + "vllm/v1/attention/backends/flash_attn.py (dense layers 0-2)"))
    ops["o_proj"] = (T_, lambda k: gemm(k[0], H, Hq * D, "bf16", V + M, k[1]))
    ex = graph.node(kind, role="experts")
    if ex is not None:
        E, K4, I = ex["experts"], ex["top_k"], ex["n"]
        sg = graph.node(kind, role="shared_gate_up")
        Is = sg["n"] // 2
        ops["router"] = (T_, lambda k: _router_fp32w(k[0], E, H, k[1]))
        # MoE: FlashInfer CuTe-DSL SM90 BF16 cute_dsl_fused_moe_bf16, TP-sharded
        # (V:vllm/model_executor/layers/fused_moe/oracle/unquantized.py:80-85). No lowering of that kernel exists:
        # priced with the unquantized Triton fused-MoE lowering (pin H200 configs), guessed=1.
        # MXFP8 checkpoints (graph quant_method mxfp8) go through select_mxfp8_moe_backend instead: on sm90 that is
        # Humming W8A16 (1-byte weights + e8m0/32, bf16 activations); the lowering and its citations live in
        # breadth/lower_moe.py (WB["w8a16_mxfp8"] note, kernel_source vllm_mxfp8moe_humming), guessed=1.
        mb = cfg.get("moe_backend", "auto")
        if graph.glob.get("quant_method") == "mxfp8" and mb == "marlin":
            # The InferenceX M3 image dispatched Marlin MxFp8 ('Using MARLIN MxFp8 MoE backend', CONFIG_AUDIT.md 3b):
            # 8-bit lower_marlin path (breadth/lower_moe.py C_MARLIN_MXFP8; pin source, guessed for the image build)
            ops["moe"] = (T_, lambda k: _moe_frame(k[0], "vllm_mxfp8moe_marlin", "w8a16_mxfp8", H, I, E, K4,
                                                   cfg["moe_tp"], cfg["ep"], k[1], V + "vllm/model_executor/layers/fused_moe/experts/marlin_moe.py:663-684 (Marlin MxFp8)", guessed=1))
        elif graph.glob.get("quant_method") == "mxfp8" and mb not in ("auto", "humming"):
            # mxfp8 MoE backends lowered: auto/humming (Humming W8A16) and marlin (Marlin MxFp8); any other is refused.
            raise SystemExit(f"recipe {ENGINE}-{VERSION}: MiniMax-M3 mxfp8 moe_backend {mb}: no lowering "
                             "(lowered: auto, humming, marlin)")
        elif graph.glob.get("quant_method") == "mxfp8":
            ops["moe"] = (T_, lambda k: _moe_frame(k[0], "vllm_mxfp8moe_humming", "w8a16_mxfp8", H, I, E, K4,
                                                   cfg["moe_tp"], cfg["ep"], k[1], V + "vllm/model_executor/layers/fused_moe/oracle/mxfp8.py:17-33,119-160 (Humming on sm90)", guessed=1))
        else:
            ops["moe"] = (T_, lambda k: _moe_frame(k[0], "vllm_unquantizedfusedmoe_triton_tritonexperts", "bfloat16", H, I, E, K4,
                                                   cfg["moe_tp"], cfg["ep"], k[1], V + "vllm/model_executor/layers/fused_moe/oracle/unquantized.py:80-85 (cute_dsl bf16; priced as Triton)", guessed=1))

        def shared(k):
            T, gph = k
            L = _cat([gemm(T, 2 * Is // tp, H, "bf16", V + M + " (shared expert)", gph),
                      ew("silu_and_mul", T * Is / tp, T * 2 * Is / tp * 2, T * Is / tp * 2, V + M, cc=4, sfu=1, graph=gph),
                      gemm(T, H, Is // tp, "bf16", V + M, gph)], gph)
            L["stream"] = 1 if T <= 256 else 0     # aux stream for T <= 256 (V:.../runner/shared_experts.py:74-139)
            return L
        ops["shared_expert"] = (T_, shared)
    else:
        gu = graph.node(kind, role="mlp_gate_up")
        Id = gu["n"] // 2
        ops["mlp"] = (T_, lambda k: _cat([gemm(k[0], 2 * Id // tp, H, "bf16", V + M, k[1]),
                                          ew("silu_and_mul", k[0] * Id / tp, k[0] * 2 * Id / tp * 2, k[0] * Id / tp * 2, V + M, cc=4, sfu=1, graph=k[1]),
                                          gemm(k[0], H, Id // tp, "bf16", V + M, k[1])], k[1]))
    return ops


ARCH_LAYERS = {"MiniMaxM2ForCausalLM": layers_minimax_m2, "GptOssForCausalLM": layers_gpt_oss,
               "GlmMoeDsaForCausalLM": layers_glm_dsa, "MiniMaxM3SparseForConditionalGeneration": layers_minimax_m3}
# builders taking (graph, cfg, kind, stage) instead of (graph, cfg, kind)
STAGED = {"GlmMoeDsaForCausalLM"}
BREAKABLE = {"GlmMoeDsaForCausalLM", "MiniMaxM3SparseForConditionalGeneration"}
CAPTURE_OVERRIDE = {}   # arch -> fn(cfg_partial, serve) -> (max_tok, tok_sizes, dec_sizes) (model-config overrides)


def _load_plugins():
    """Per-architecture builders live in recipes/_arch_<name>.py (one file per architecture family, written by
    code analysis at this pin). Each exports ARCH_LAYERS, and optionally STAGED, BREAKABLE, GEN_CONFIG,
    CAPTURE_OVERRIDE, SELFTEST_MODELS. Version recipes (recipes/vllm-<v>.py) load this module and patch it."""
    import glob as _g
    import importlib.util as _iu
    here = os.path.dirname(os.path.abspath(__file__))
    for f in sorted(_g.glob(os.path.join(here, "_arch_*.py"))):
        spec = _iu.spec_from_file_location("recipe_pin_" + os.path.basename(f)[:-3], f)
        m = _iu.module_from_spec(spec)
        m.PIN = sys.modules[__name__]
        spec.loader.exec_module(m)
        ARCH_LAYERS.update(getattr(m, "ARCH_LAYERS", {}))
        STAGED.update(getattr(m, "STAGED", set()))
        BREAKABLE.update(getattr(m, "BREAKABLE", set()))
        GEN_CONFIG.update(getattr(m, "GEN_CONFIG", {}))
        CAPTURE_OVERRIDE.update(getattr(m, "CAPTURE_OVERRIDE", {}))
        SELFTEST_MODELS.update(getattr(m, "SELFTEST_MODELS", {}))


# ============================================================================ head, embedding, sampler
def head_ops(graph, cfg, stage="head", view=lambda g: g, rows_fn=None, sampler=True):
    """Embedding gather (+ TP AR), final norm, lm_head bf16 on the logits rows, logits all_gather across TP
    (V:vllm/model_executor/layers/logits_processor.py:91-96,126-137,220-268), then the sampler, eager outside graphs
    (MRV2 sample_tokens, V:vllm/v1/worker/gpu/model_runner.py:2288-2493)."""
    H, tp, Vv = cfg["H"], cfg["tp"], cfg["V"]
    rows_fn = rows_fn or (lambda v: v["B"] if cfg["spec_k"] == 0 else v["Bd"] * v["qd"] + v["Bp"])
    ops = []
    n = lambda s: f"{stage}/{s}"
    if stage == "head":
        def emb(k):
            T, gph = k
            parts = [ew("embedding_gather", T * H, T * H * 2 + T * 8, T * H * 2, V + "vllm/model_executor/layers/vocab_parallel_embedding.py:472-491", cc=1, graph=gph)]
            if tp > 1:   # tensor_model_parallel_all_reduce, variant by size (shared.ar_choice)
                parts.append(allreduce(T * H * 2.0, tp, gph, V + "vocab_parallel_embedding.py:491 (tensor_model_parallel_all_reduce)"))
            return _cat(parts, gph)
        ops.append(Op(n("embedding"), stage, _view_key(view, lambda v: (v["Tg"], v["graph"])), emb))
        ops.append(Op(n("final_norm"), stage, _view_key(view, lambda v: (v["Tg"], v["graph"])),
                      lambda k: ew("final_add_rmsnorm", k[0] * H, k[0] * H * 4, k[0] * H * 4,
                                   V + "the model's final norm(hidden, residual): fused add+RMSNorm, reads x and residual, writes both",
                                   cc=5, graph=k[1])))
    ops.append(Op(n("lm_head"), stage, _view_key(view, lambda v: (int(rows_fn(v)), v["graph"])),
                  lambda k: gemm(k[0], Vv // tp, H, "bf16", V + "vllm/model_executor/layers/logits_processor.py:91-96 (bf16 head)", k[1])))
    if tp > 1:
        ops.append(Op(n("logits_all_gather"), stage, _view_key(view, lambda v: (int(rows_fn(v)), v["graph"])),
                      lambda k: collective("all_gather", k[0] * Vv * 2.0, tp, k[1], V + "logits_processor.py:126-137 (pynccl, guessed)")))
    if not sampler:
        ops.append(Op(n("draft_argmax"), stage, _view_key(view, lambda v: (int(v["B"]), v["graph"])),
                      lambda k: ew("argmax", k[0] * Vv, k[0] * Vv * 2, k[0] * 8, V + "vllm/v1/worker/gpu/spec_decode/speculator.py:654-655", cc=2, graph=k[1])))
        return ops
    kind = cfg["sampler"]
    S = V + "vllm/v1/worker/gpu/sample/sampler.py:225-355"

    def samp(k):
        r, B = k
        BV = r * Vv
        parts = [ew("logits_fp32_copy", BV, BV * 2, BV * 4, S, cc=1, graph=0)]
        if cfg["spec_k"]:
            # rejection sampler: apply_sampling_params with native top-k/top-p masking (torch sort over the vocab:
            # radix passes guessed 4 x keys+values) then Triton rejection kernels
            # (V:vllm/v1/worker/gpu/spec_decode/rejection_sampler.py:268-321,438-490; rejection_sampler_utils.py:1269-1486)
            R = V + "vllm/v1/worker/gpu/spec_decode/rejection_sampler.py:268-321,438-490"
            parts.append(ew("temperature", BV, BV * 4, BV * 4, R, cc=1, graph=0))
            if kind != "gumbel":
                parts.append(ew("sort_vocab", BV * 4, BV * 8 * 4, BV * 8 * 4, R + " (torch.sort, passes guessed)", cc=6, graph=0, guessed=1))
                parts.append(ew("softmax_cumsum_mask", BV, BV * 8, BV * 4, R, cc=8, sfu=1, graph=0, guessed=1))
                parts.append(ew("scatter_mask", BV, BV * 8, BV * 4, R, cc=1, graph=0, guessed=1))
            parts.append(ew("softmax_probs", BV, BV * 4, BV * 4, R, cc=5, sfu=1, graph=0, guessed=1))
            for nm in ("_rejection_kernel", "_resample_kernel", "_insert_resampled"):
                parts.append(launch.frame(R0, name=nm, grid=max(B, 1), occ=4, u_cc=Vv * 4 / 4, hbm_bytes=BV * 4 / 3 + B * 64,
                                          dep=2, graph=0, guessed=1, cite=V + "vllm/v1/worker/gpu/spec_decode/rejection_sampler_utils.py:1269-1486"))
        elif kind in ("gumbel", "greedy"):
            # greedy rows (temperature 0) take the same Triton gumbel_sample kernel, which skips the noise for them
            # (guessed: one kernel either way)
            parts.append(ew("gumbel_sample", BV, BV * 4, B * 8, V + "vllm/v1/worker/gpu/sample/gumbel.py:393-480", cc=12, sfu=2, graph=0))
            parts.append(ew("gumbel_combine", B * 64, B * 64 * 8, B * 8, V + "gumbel.py:393-480", cc=2, graph=0))
        else:
            parts.append(ew("temperature", BV, BV * 4, BV * 4, S, cc=1, graph=0))
            if kind == "topp":
                parts.append(ew("softmax", BV, BV * 4, BV * 4, S + " (top_p_sampling_from_probs needs probs)", cc=5, sfu=1, graph=0, guessed=1))
            # FlashInfer fused sampler (VLLM_USE_FLASHINFER_SAMPLER default 1, V:vllm/envs.py:922-929;
            # V:vllm/v1/sample/ops/topk_topp_sampler.py:341-375): rejection-style rounds over the row, rounds guessed 4
            nm = "fi_top_k_top_p_sampling_from_logits" if kind == "topk_topp" else "fi_top_p_sampling_from_probs"
            parts.append(launch.frame(R0, name=nm, grid=max(B, 1), occ=1, u_cc=Vv * 4 * 4 / 1024 * 1024 / max(1, 1),
                                      hbm_bytes=BV * 4 * 4, dep=8, graph=0, guessed=1,
                                      cite="FI@v0.7.6.post1:include/flashinfer/sampling.cuh (rounds guessed)"))
        parts.append(ew("post_update", B * 16, B * 16, B * 16, V + "vllm/v1/worker/gpu/model_runner.py:2428", cc=4, graph=0))
        return _cat(parts, 0)
    ops.append(Op(n("sampler"), stage, _view_key(view, lambda v: (int(rows_fn(v)), int(v["B"]))), samp))
    # prepare_inputs device kernels (prepare_pos_seq_lens, combine_sampled_and_draft_tokens, gather_block_tables)
    # and the incremental block-table staged write (V:vllm/v1/worker/gpu/block_table.py:138-224; model_runner.py:1491-1721)
    def prep(k):
        B, T = k
        P = V + "vllm/v1/worker/gpu/model_runner.py:1491-1721; block_table.py:138-224"
        parts = [launch.frame(R0, name="async_h2d_inputs", grid=1, occ=1, pcie_bytes=B * 64.0 + T * 8, pcie_steps=1,
                              hbm_bytes=B * 64.0 + T * 8, graph=0, guessed=1, cite=P),
                 ew("prepare_pos_seq_lens", T, T * 8, T * 16, P, cc=4, graph=0),
                 ew("combine_sampled_and_draft_tokens", T, T * 8, T * 8, P, cc=2, graph=0),
                 ew("gather_block_tables", B * 128, B * 128 * 4, B * 128 * 4, P + " (rows x blocks guessed 128)", cc=1, graph=0, guessed=1)]
        return _cat(parts, 0)
    ops.append(Op(n("prepare_inputs"), stage, _view_key(view, lambda v: (int(v["B"]), int(v["T"]))), prep))
    return ops


# ============================================================================ ops of a step
def ops(graph, cfg):
    build = ARCH_LAYERS[cfg["arch"]]
    out = []
    ident = lambda g: g
    for kind, cnt in graph.layer_counts().items():
        lo = build(graph, cfg, kind, "fwd") if cfg["arch"] in STAGED else build(graph, cfg, kind)
        for nm, (kf, lf) in lo.items():
            out.append(Op(f"L:{kind}/{nm}", "fwd", _view_key(ident, kf), lf, cnt))
    out += head_ops(graph, cfg)
    k = cfg["spec_k"]
    if k:
        dstack = graph.speculator["stack"]
        mtp_kinds = graph.layer_counts(dstack)
        # MTP: one MTP layer run k times (V:vllm/v1/worker/gpu/spec_decode/mtp/config.py:33-41,99-103); enorm/hnorm +
        # eh_proj (bf16, replicated: guessed) + the decoder layer + shared head + greedy argmax, in the same
        # sample_tokens call right after sampling (V:vllm/v1/worker/gpu/model_runner.py:2430-2470); passes 1..k-1 one
        # token per request, FULL_DECODE_ONLY graphs. Priced on every step, prefill steps included (the drafter runs
        # step 0 on non-final chunks to keep its KV, V:vllm/v1/core/sched/scheduler.py:547-565).
        for j, rep in ((0, 1), (1, k - 1)):
            if rep <= 0:
                continue
            view = (lambda jj: (lambda g: draft_view(g, cfg, jj)))(j)
            stage = "draft"
            for kind, cnt in mtp_kinds.items():
                lo = build(graph, cfg, kind, "draft") if cfg["arch"] in STAGED else build(graph, cfg, kind)
                for nm, (kf, lf) in lo.items():
                    out.append(Op(f"D{j}:{kind}/{nm}", stage, _view_key(view, kf), lf, cnt * rep))
                ehn = graph.node(kind, role="mtp_eh_proj")
                if ehn is not None:
                    H = cfg["H"]
                    out.append(Op(f"D{j}:{kind}/enorm_hnorm_eh_proj", stage,
                                  _view_key(view, lambda v: (v["Tg"], v["graph"])),
                                  (lambda kk: _cat([ew("enorm_hnorm", kk[0] * 2 * H, kk[0] * 2 * H * 2, kk[0] * 2 * H * 2,
                                                       V + "vllm/models/deepseek_v32/nvidia/mtp.py:59-162", cc=5, graph=kk[1]),
                                                    gemm(kk[0], ehn["n"], ehn["k"], "bf16", V + "nvidia/mtp.py:59-162 (eh_proj replicated: guessed)", kk[1])], kk[1])),
                                  rep))
            for o in head_ops(graph, cfg, stage=f"draft{j}", view=view, rows_fn=lambda v: v["B"], sampler=False):
                o.stage = "draft"
                r0 = o.rep
                o.rep = (lambda r0_, rr: (lambda g: r0_(g) * rr))(r0, rep)
                out.append(o)
    return out


# ============================================================================ host terms and composition
# Host work on the step's critical path, in framework-op units priced at theta's t_pyop (the breadth fit's cost of
# one Python/ATen op on the host; same unit of work). Counts read from the code path at the pin (GUESSED counts,
# step/HOST_BOUNDARY.md): async scheduling with depth 2 (V:vllm/v1/engine/core.py:235-241,774-900):
#   chain  (must finish before this step's forward is issued; overlaps the previous step's GPU work):
#          per step: schedule 15 + execute_model/sample_tokens RPCs 2x5 + worker update/staged writes 10 +
#                    prepare_inputs/prepare_attn 35 + sampler dispatch 10 = 80
#          per request: scheduler loop + _make_cached_request_data 10, async placeholder loop 4, mq pickle 1,
#                    worker update_requests 3, gather_batch_req_state 2 = 20
#   update (update_from_output of the previous step; overlaps this step's GPU work):
#          per step: AsyncOutput 5 + EngineCore loop/update tail 15 = 20; per request: tolist 1 + update loop 5 = 6
#   spec decode: drafter dispatch +10 per step (GUESSED), draft-token bookkeeping on GPU (no host copy).
HOST_COUNTS = {"chain": (80.0, 20.0), "update": (20.0, 6.0), "draft": (10.0, 0.0)}
# Host coefficients this composition would need beyond theta (HOST_BOUNDARY.md); unpriced (0) until admitted:
#   host_serialize_bw (CPU bytes/s for pickling SchedulerOutput new-request payloads), not in theta.
UNPRICED = {"host_serialize_bytes": 0.0}


def _async_of(serve):
    """engine async_scheduling as stated (the run's logged config); unset (None) resolves to True at the versions
    these recipes cover (cites["async"])."""
    a = serve.get("async_scheduling")
    return True if a is None else bool(a)


def host_terms(g, cfg, theta):
    import stepmodel as SM
    tp = SM.coef(theta, "t_pyop")
    B = g["B"]
    if cfg.get("harness") == "fpm":     # the FPM collector's window (shared.FPM_HOST_OPS): isolated iff a prefill row
        return {k: v * tp for k, v in SH.fpm_host_counts(g["Bp"] > 0, B, cfg.get("dp", 1),
                                                          cfg.get("async_sched", True)).items()}
    if not cfg.get("async_sched", True):
        raise SystemExit(f"recipe {ENGINE}-{VERSION}: async_scheduling false outside the FPM harness: no serial serve composition")
    f = lambda key: HOST_COUNTS[key][0] + HOST_COUNTS[key][1] * B
    h = {"chain": f("chain") * tp, "update": f("update") * tp}
    if cfg["spec_k"]:
        h["chain"] += HOST_COUNTS["draft"][0] * tp
    return h


def compose(parts, g, cfg, host, theta):
    """Async scheduling (depth 2): step = max(G, H + chain, update) (step/compose.py rule, re-derived at the pin:
    the next step's schedule, both RPCs and worker prepare/launch run while this step's GPU work runs; the previous
    step's update_from_output runs beside it, V:vllm/v1/engine/core.py:774-900; V:vllm/v1/worker/gpu/async_utils.py:
    117-221). G = every stage's device time in series (forward, head + sampler, drafter on one stream); H = launch
    issue cost (eager launches t_host each) + t_drv per CUDA-graph replay (shared.t_drv). Replays: FULL 1; PIECEWISE ~2*NL+1
    (torch.compile splits at attention and the KV update, V:vllm/config/compilation.py:971-995,1357-1386; count
    GUESSED) or NL+1 for breakable graphs (GUESSED); drafter passes 1..k-1 one FULL replay each."""
    import stepmodel as SM
    th = SH.t_drv(SM.coef(theta, "t_host"), SM.coef(theta, "t_pyop"))     # one cudaGraphLaunch per replay (P3)
    G = sum(p["G"] for p in parts.values())
    Hh = sum(p["H"] for p in parts.values())
    NL = cfg["_nl"]
    if g["mode"] == "FULL":
        rep = 1
    elif g["mode"] == "PIECEWISE":
        rep = NL + 1 if cfg["breakable"] else 2 * NL + 1
    else:
        rep = 0
    if cfg["spec_k"] > 1:
        rep += cfg["spec_k"] - 1
    Hh += rep * th
    # torch.compile piecewise glue: every piece's Python wrapper chain, PIECEWISE and eager (shared.piece_pyops)
    if g["mode"] != "FULL" and not cfg["breakable"]:
        Hh += SH.piece_pyops(NL) * SM.coef(theta, "t_pyop")
    t = SH.window(G, Hh, host)
    return t, {"mode": g["mode"], "G": G, "H": Hh, "replays": rep}


GUESSED = """
- mixed decode+prefill FA3 call priced as two launches at group-mean shapes
- FA3 sinks epilogue cost (gpt-oss) priced 0
- FlashInfer one-shot fused AR+RMSNorm internals (priced as TRT-LLM one-shot)
- torch symm-mem all-reduce priced as NCCL symmetric kernel
- residual-SP all-gather payload (full hidden) for GLM at >= 1024 tokens
- MiniMax CuTe-DSL bf16x3 router tile; fp32_router_gemm occupancy
- MiniMax-M3 MoE (cute_dsl bf16) priced with the Triton unquantized lowering; MXFP8 (Humming W8A16) priced as Triton bf16 over 1-byte weights
- MiniMax-M3 MSA kernels lowered at vllm@v0.24.0 parameters
- FlashInfer CUTLASS MoE tactic (autotuned at the pin, default tactic in the lowering)
- persistent_topk (GLM decode, rows > 64) priced as per-row radix top-k
- sampler rounds (FlashInfer top-p / top-k-top-p) and rejection-sampler native sort passes
- eh_proj replicated; drafter runs on every step incl. prefill
- host op counts (HOST_COUNTS) and piecewise replay counts
- cuBLAS kernel choice (bf16 GEMMs): min over generic candidates
"""


_load_plugins()
