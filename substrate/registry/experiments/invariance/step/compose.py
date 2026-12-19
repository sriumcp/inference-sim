"""Step-level (FPM) composition: one FPM row -> the GPU launches of one vLLM 0.25.1 forward step of
MiniMax-M2.7 on H200, priced by the breadth evaluator.

The step structure is NOT written here: every row is priced through the vLLM 0.25.1 recipe's ops
(step/recipes/vllm-0.25.1.py over the pin recipe, the same `ops`, `geometry`, keys and lowerings
stepmodel.StepModel uses), with the deployment of step/scenarios/m27-h200-<mode>-fpm.yaml and
harness "fpm" (step/shared.py: the FPM collector's window, host counts, per-rank uniform DP points
and default SamplingParams). So compose.price and StepModel.step agree on every row whose FPM window
the batch shape determines; the one exception is a prefill point whose every request has one new token
on a cached prefix (vLLM runs it as a uniform decode; the harness still times it from idle: compose
uses the prefill window by workload_kind, StepModel cannot know the kind from [[new, ctx]]).

DEVELOPMENT SET ONLY (GATES.md amendment 6): MiniMax-M2.7 / vLLM 0.25.1 / H200, every mode.

What one FPM row times (dev data: manifest.json aisim_commit f2a2b61b, an internal AISimPlayground
collection not in the public clone; the public collector at aisimulate@8ae6b658 writes the same
schema, collector/fpm_forward/database.py:259-343, and its runtime pins Dynamo's scheduler):
  - Timing: Dynamo InstrumentedScheduler benchmark wall_time = monotonic at schedule() return
    (after the attention-DP GO barrier) -> monotonic at update_from_output() entry on the
    EngineCore (DYN:1203-1220,1289-1320,1364-1375): executor broadcast, worker prepare-inputs +
    H2D, the forward (graph / piecewise / eager), logits, sampler, D2H, result return. One FPM per
    point (DYN:2942-2980), no repeats (measurement_repeats 1, warmup 5). latency_ms = max over DP
    ranks (database.py:335).
  - DP: every rank builds the same grid and runs the SAME point with batch_size requests
    (DYN:287-300, native_artifact.py:680-720), so dep rows are per-rank coordinates.
  - Batch: balanced_v1 = DYN _balanced_partition:201-225 (shared.fpm_batch).
  - Content (pre-declared routing, fixed before scoring round 2): salted random token ids at prefill
    (_bench_synthetic_token_ids, is_2d975ac5:3594-3630), real-text chains for real_kv decode; MiniMax-M2
    is trained with aux-loss-free bias balancing, so i.i.d. uniform top-k is declared for every row
    (uniform_random below); balanced and power_law_1.2 are sensitivity only. EPLB off in every row.
  - vLLM settings (measurements/provenance/resolved-config-*.json and the collector policy): O2,
    cudagraph_mode default (FULL_AND_PIECEWISE), capture sizes 1..2048 (shared.FPM_CAPTURE), async
    scheduling (None -> True, vllm/config/vllm.py:992-1040), prefix caching on, max_num_batched_tokens
    8192, all2all allgather_reducescatter, kv fp8, moe/linear auto.

Nothing is fitted here. Structure guessed rather than read from code carries guessed=1 (in the recipes).
"""
from __future__ import annotations

import functools
import os
import sys
import zlib

import numpy as np
import pandas as pd

HERE = os.path.dirname(os.path.abspath(__file__))
EXP = os.path.dirname(HERE)
BREADTH = os.path.join(EXP, "breadth")
for p in (BREADTH, EXP, os.path.join(EXP, "lowering"), HERE):
    if p not in sys.path:
        sys.path.insert(0, p)

import launch  # noqa: E402
import lower_attention as LA  # noqa: E402,F401
import lower_comm_misc as LC  # noqa: E402,F401
import lower_gemm as LG  # noqa: E402
import lower_moe as LM  # noqa: E402
import shared as SH  # noqa: E402

RECIPE = "vllm-0.25.1"
MODEL = "minimax-m2.7"
SCENARIOS = os.path.join(HERE, "scenarios")
V = "vllm@v0.25.1:"
CAPTURE = SH.FPM_CAPTURE
MAX_CAPTURE = CAPTURE[-1]

# Step-context L2: each layer has its own weights, so no weight stays L2-resident between launches
# (unlike the collector's replayed single GEMM). Override the protocol copy model (gemm.copies).
# The recipes import this module for this and for the routing below.
LG.copies = lambda df: (np.full(len(df), 1e6), np.ones(len(df), bool))


# ------------------------------------------------------------------ MoE routing (busiest EP rank)
_ORIG_WORKLOAD = LM.workload


@functools.lru_cache(maxsize=None)
def _uniform_random(T, E_, topk, ep, draws=5):
    """Per-token top-k of distinct experts drawn uniformly (salted random token ids at prefill,
    DYN2 _bench_synthetic_token_ids; a stand-in for real-text routing at decode, guessed). Expert
    placement linear (resolved config expert_placement_strategy=linear, EPLB off in every row):
    rank r owns experts [r*E/ep, (r+1)*E/ep). The step waits for the busiest rank, so the stats
    are those of the rank with the most token-expert pairs, averaged over draws."""
    rng = np.random.default_rng(zlib.crc32(repr((T, E_, topk, ep, "urand")).encode()))
    El = E_ // ep
    acc_s, acc_c = [], []
    for _ in range(draws):
        sel = np.argpartition(rng.random((T, E_), dtype=np.float32), topk, axis=1)[:, :topk]
        cnt = np.bincount(sel.ravel(), minlength=E_)
        r = int(cnt.reshape(ep, El).sum(1).argmax())
        loc = (sel >= r * El) & (sel < (r + 1) * El)
        cl = cnt[r * El:(r + 1) * El]
        tok0 = int(loc.any(1).sum())
        acc_s.append(LM._stats(cl, tok0, topk))
        acc_c.append(LM._stats(cl, tok0, topk, clamp_extra=int(tok0 * topk - cl.sum())))
    out = {k: float(np.mean([a[k] for a in acc_s])) for k in acc_s[0]}
    out.update({k + "_c": float(np.mean([a[k] for a in acc_c])) for k in acc_c[0]})
    return out


_DIST = {"override": None}     # compose(dist=...) sensitivity: replaces the recipes' declared uniform_random


def _workload(T, E_, topk, ep, dist, draws=5):
    dist = _DIST["override"] or dist
    if dist == "uniform_random":
        return _uniform_random(int(T), int(E_), int(topk), int(ep))
    return _ORIG_WORKLOAD(T, E_, topk, ep, dist, draws)


LM.workload = _workload   # lower_moe._rowstats resolves `workload` at call time


# ------------------------------------------------------------------ the recipe, per deployment
def serve_of(mode):
    """The FPM scenario's deployment as recipe serve settings (as stepmodel's hook init: {'tp'} | engine), plus
    dp, expert parallel and harness 'fpm'."""
    import yaml
    docs = list(yaml.safe_load_all(open(os.path.join(SCENARIOS, f"m27-h200-{mode}-fpm.yaml"))))
    pool = docs[1]["pools"][0]
    par = pool["parallel"]
    s = {"tp": int(par["tp"])}
    s.update(pool["engine"])
    s["dp"] = int(par.get("dp") or 1)
    s["enable_expert_parallel"] = bool(par.get("enable_expert_parallel"))
    s["harness"] = "fpm"
    return s


@functools.lru_cache(maxsize=None)
def _deployment(mode):
    """(recipe module, graph, cfg, ops) for one dev mode. Lowering never reads theta (the recipe's THETA stays
    unset, so a runtime choice that would need it raises instead of silently using some theta)."""
    import stepmodel as SM
    rec = SM.load_recipe(RECIPE)
    graph = SM.Graph(MODEL)
    cfg = rec.resolve(graph, serve_of(mode))
    return rec, graph, cfg, rec.ops(graph, cfg)


def _mode_of(r):
    ep = int(r.moe_ep)
    if int(r.dp) > 1:
        return f"dep{int(r.dp)}"
    return f"{'tep' if ep > 1 else 'pure-tp'}{int(r.tp)}"


def short(op):
    """Op class of a composed op name '<mode>|<recipe op, '/' -> ':'>' (L:<kind>:qkv_proj -> qkv_proj, head:x)."""
    nm = op.split("|", 1)[-1]
    if nm.startswith("dummy:"):
        return "dp_dummy"
    if nm.startswith("L:"):
        nm = nm.rsplit(":", 1)[1]
        return {"kv_write": "attention", "attn_decode": "attention", "attn_prefill": "attention",
                "q_quant": "attention"}.get(nm, nm)
    return nm


def compose(df, dist="uniform_random"):
    """-> (ops, launches, g): ops = DataFrame(fpm_row, op, uid, rep); launches = {op: frame with row = uid};
    g = per-row geometry (the recipe's). ops.attrs: graph_replays (t_drv each), eager_pyops (t_pyop each)."""
    df = df.reset_index(drop=True)
    n = len(df)
    _DIST["override"] = None if dist == "uniform_random" else dist
    try:
        import fastpath
        fastpath._MOE_FRAMES.clear()          # a frame memo from another dist would be reused (keys omit it)
    except Exception:
        pass
    modes = [_mode_of(r) for r in df[["tp", "dp", "moe_ep"]].itertuples(index=False)]
    geo_rows, keys = [], {}
    rows, opn, uids, reps = [], [], [], []
    replays = np.zeros(n)
    pyops = np.zeros(n)
    try:
        for i, r in enumerate(df[["workload_kind", "batch_size", "total_prefill_tokens", "total_kv_read_tokens"]].itertuples(index=False)):
            rec, graph, cfg, ops_ = _deployment(modes[i])
            batch = SH.fpm_batch(r.workload_kind, r.batch_size, r.total_prefill_tokens, r.total_kv_read_tokens)
            geo = rec.geometry(tuple((int(a), int(c)) for a, c in batch), cfg)
            geo_rows.append({k: v for k, v in geo.items() if not k.startswith("_")})
            for op in ops_:
                k = op.key(geo)
                if k is None:
                    continue
                rp = float(op.rep(geo))
                if rp <= 0:
                    continue
                name = modes[i] + "|" + op.name.replace("/", ":")    # (op names are cache file names: no '/')
                d = keys.setdefault(name, (op, {}))[1]
                uid = d.setdefault(k, len(d))
                rows.append(i); opn.append(name); uids.append(uid); reps.append(rp)
            replays[i], pyops[i] = _replays(geo, cfg)
            if SH.fpm_dp_dummy(r.workload_kind, cfg):
                # DP prefill point from idle: one dummy forward still on the GPU stream (shared.fpm_dp_dummy);
                # its launches at the 1-token uniform-decode geometry, GPU time only (named "|dummy:", price())
                gd = rec.geometry(((1, 1),), cfg)
                for op in ops_:
                    if op.name in SH.DUMMY_SKIP:
                        continue
                    k = op.key(gd)
                    if k is None:
                        continue
                    rp = float(op.rep(gd))
                    if rp <= 0:
                        continue
                    name = modes[i] + "|dummy:" + op.name.replace("/", ":")
                    dd = keys.setdefault(name, (op, {}))[1]
                    uid = dd.setdefault(k, len(dd))
                    rows.append(i); opn.append(name); uids.append(uid); reps.append(rp)
        launches = {}
        for name, (op, d) in keys.items():
            ks = list(d)
            if op.lower_many is not None:
                L = op.lower_many(ks)
            else:
                parts = []
                for j, k in enumerate(ks):
                    f = op.lower(k)
                    if f is not None and len(f):
                        f = f.copy()
                        f["row"] = j
                        parts.append(f)
                L = pd.concat(parts, ignore_index=True) if parts else None
            if L is not None and len(L):
                launches[name] = L.reset_index(drop=True)
    finally:
        _DIST["override"] = None
    ops = pd.DataFrame({"fpm_row": np.asarray(rows, np.int64), "op": opn, "uid": np.asarray(uids, np.int64),
                        "rep": np.asarray(reps, float)})
    ops = ops[ops.op.isin(list(launches))].reset_index(drop=True)
    ops.attrs["graph_replays"] = replays
    ops.attrs["eager_pyops"] = pyops
    ops.attrs["eager_extra_launches"] = np.zeros(n)
    g = pd.DataFrame(geo_rows)
    g["mode_cfg"] = modes
    return ops, launches, g


def _replays(geo, cfg):
    """The recipe composition's per-step host terms outside the ops: CUDA-graph replays (FULL 1, PIECEWISE 2 NL + 1)
    and the piecewise Python glue (shared.piece_pyops), as recipes/vllm-0.35.0.py compose."""
    NL = cfg["_nl"]
    rep = 1 if geo["mode"] == "FULL" else (NL + 1 if cfg["breakable"] else 2 * NL + 1) if geo["mode"] == "PIECEWISE" else 0
    if cfg["spec_k"] > 1:
        rep += cfg["spec_k"] - 1
    py = SH.piece_pyops(NL) if (geo["mode"] != "FULL" and not cfg["breakable"]) else 0.0
    return float(rep), float(py)


# ------------------------------------------------------------------ host work outside the forward region
def host_terms(df, th):
    """Per-row host seconds dict(chain, update, serial) of the FPM window (shared.fpm_host_counts): prefill rows
    (by workload_kind: a prefill point is timed from idle) fill serial; decode rows fill chain and update."""
    import torch
    e = torch.exp(th[launch.NAMES.index("t_pyop")])
    iso = (df.workload_kind != "decode").to_numpy()
    B = df.batch_size.to_numpy(float)
    dp = df.dp.to_numpy(int) if "dp" in df else np.ones(len(df), int)
    # async scheduling per cell from its deployment (scenario engine.async_scheduling = the logged config;
    # recipe resolve: None -> True)
    asy = {m: bool(_deployment(m)[2].get("async_sched", True)) for m in df["mode"].unique()} if "mode" in df else {}
    am = df["mode"].map(asy).fillna(True).to_numpy(bool) if "mode" in df else np.ones(len(df), bool)
    h = [SH.fpm_host_counts(bool(a), b, int(c), bool(s)) for a, b, c, s in zip(iso, B, dp, am)]
    return {k: torch.as_tensor(np.array([x[k] for x in h], float)) * e for k in ("chain", "update", "serial")}


def host_serial(df, th):
    """Round-2 form (sum): every host term in series."""
    h = host_terms(df, th)
    return h["chain"] + h["update"] + h["serial"]


# ------------------------------------------------------------------ pricing
SERIAL_OPS = set()


def op_prices(th, L, nu):
    """Per uid of one op: (G, H) seconds, fastpath.price_rows (= stepmodel.price_launches: min over alts of G + H,
    streams > 0 concurrent with stream 0)."""
    import fastpath
    e = {n: float(np.exp(float(th[i]))) for i, n in enumerate(launch.NAMES)}
    G, H, _ = fastpath.price_rows(L, th, nu, e["t_host"], e["t_pyop"])
    return G, H


def price(th, ops, launches, nrows, chip=None, overlap=True, host_serial=None, host=None):
    """Row time (s). Per op and unique key: the recipe op price (op_prices); row G = sum rep x G, H = sum rep x H
    + t_drv per CUDA-graph replay (shared.t_drv) + t_pyop per piecewise glue op (ops.attrs).
    overlap=False: G + H (round-2 first table); overlap=True: max(H, G); host (host_terms): the FPM window
    shared.window (prefill serial + max(H, G); decode max(G, H + chain, update)); host_serial: added in series."""
    import torch
    e = {n: torch.exp(th[i]) for i, n in enumerate(launch.NAMES)}
    Hs = torch.zeros(nrows, dtype=torch.float64); Gs = torch.zeros(nrows, dtype=torch.float64)
    per_op = {}
    for op, L in launches.items():
        o = ops[ops.op == op]
        if not len(o) or not len(L):
            continue
        nu = int(L["row"].max()) + 1
        G, H = op_prices(th, L, nu)
        uid = o.uid.to_numpy(); rep = o.rep.to_numpy(); rows = torch.as_tensor(o.fpm_row.to_numpy())
        ht = torch.zeros(nrows, dtype=torch.float64).index_add(0, rows, torch.as_tensor(rep * H[uid]))
        if "|dummy:" in op:          # issued before the window opened: its GPU time only
            ht = torch.zeros_like(ht)
        gt = torch.zeros(nrows, dtype=torch.float64).index_add(0, rows, torch.as_tensor(rep * G[uid]))
        per_op[op] = ht + gt
        Hs = Hs + ht; Gs = Gs + gt
    if "graph_replays" in ops.attrs:
        Hs = Hs + torch.as_tensor(ops.attrs["graph_replays"], dtype=Hs.dtype) * SH.t_drv(e["t_host"], e["t_pyop"])
    if "eager_pyops" in ops.attrs:
        Hs = Hs + torch.as_tensor(ops.attrs["eager_pyops"], dtype=Hs.dtype) * e["t_pyop"] \
            + torch.as_tensor(ops.attrs["eager_extra_launches"], dtype=Hs.dtype) * e["t_host"]
    tot = torch.maximum(Hs, Gs) if overlap else Hs + Gs
    if host is not None:
        tot = SH.window(Gs, Hs, host)
        dec = host["serial"] <= 0
        Hs = torch.where(dec, torch.maximum(Hs + host["chain"], host["update"]), Hs + host["serial"])
    if host_serial is not None:
        tot = tot + host_serial
    return tot, per_op, Hs, Gs


def self_check(launches):
    for op, L in launches.items():
        num = L[launch.NUM].to_numpy(float)
        assert np.isfinite(num).all(), f"{op}: non-finite launch fields"
