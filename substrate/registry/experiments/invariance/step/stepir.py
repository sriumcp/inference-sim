"""stepir: lower one deployment's step model (stepmodel.py + its recipe) into the step IR that BLIS evaluates in Go
(engines/vllm/vllmengine/expstep, `blis run --exp-step-ir <file>`). Format: step/IR.md. Prices nothing new: every
number in the IR is either a price stepmodel computes (count-keyed op tables) or a constant of a lowering whose
closed form the Go evaluator implements (attention families).

  stepir.py --init '<init JSON>' --ep N --recipe vllm-X [--theta F] --out ir.json [--check batches.jsonl]
  stepir.py --init-file inits.json ...         (the file `blis run --exp-step-ir-init` writes)
  stepir.py ... --recipe-settings '{"moe_backend": "marlin", "env": {"VLLM_MXFP4_USE_MARLIN": "1"}}'

The init document is the one BLIS states for the deployment ({"model", "tp", "version", "settings"}); the IR records
it, and the Go side refuses an IR whose init differs from the deployment it is asked to price.

--recipe-settings: engine keys and env the measured run resolved (its launch args and server.log) that BLIS cannot
state in a scenario (status not_modelled: it refuses them, so they never reach BLIS's init). The recipe resolves
from the init settings with these merged in (dicts merged key by key); the IR still records BLIS's init unchanged
(so CheckInit holds) and names the merged keys under generator.recipe_settings. They enter the cache key only
when given, so every IR built without them keeps its key.
"""
from __future__ import annotations

import argparse
import base64
import hashlib
import itertools
import json
import math
import os
import random
import sys
import time

import numpy as np

HERE = os.path.dirname(os.path.abspath(__file__))
sys.path.insert(0, HERE)
SM = SH = fastpath = launch = None   # heavy (torch) imports: _heavy(), so a cache hit (--out-dir) answers in milliseconds
EXP = os.path.dirname(HERE)


def _heavy():
    global SM, SH, fastpath, launch
    if SM is None:
        import stepmodel as _sm
        import shared as _sh
        import fastpath as _fp
        import launch as _la
        SM, SH, fastpath, launch = _sm, _sh, _fp, _la

IR_VERSION = 2
COORDS = ("mode", "T", "B", "Bd", "Bp", "Td", "Pp", "qd")


def _b64(a):
    return base64.b64encode(np.ascontiguousarray(np.asarray(a, "<f8")).tobytes()).decode()


def _sha(path):
    with open(path, "rb") as f:
        return hashlib.sha256(f.read()).hexdigest()


def _tree_digest():
    """Every source an IR can depend on, loaded or not (a cache key is computed before the recipe is imported):
    the experiment's Python files (step/, step/recipes/, breadth/, lowering/, top level), lowering data and the
    tuned-MoE config cache."""
    import glob
    root = EXP
    pats = ("*.py", "step/*.py", "step/recipes/*.py", "breadth/*.py", "lowering/*.py", "lowering/*.yaml",
            "lowering/descriptors/**/*")
    paths = [p for pat in pats for p in glob.glob(os.path.join(root, pat), recursive=True) if os.path.isfile(p)]
    mc = os.path.expanduser("~/.cache/blis-invariance/moe_triton_configs.json")
    if os.path.exists(mc):
        paths.append(mc)
    h = hashlib.sha256()
    for p in sorted({os.path.realpath(p) for p in paths}):
        with open(p, "rb") as f:
            h.update(p.encode() + b"\0" + f.read())
    return h.hexdigest()


def evaluator_digest():
    """The identity of breadth/launch.py's waves evaluator (its source: _launch, smax, launch_time, the smem rate),
    which the Go evaluator (expstep/waves.go) pins as EvaluatorDigest and checks every IR against."""
    _heavy()
    import inspect
    src = "".join(inspect.getsource(f) for f in (launch._launch, launch.smax, launch.launch_time))
    return hashlib.sha256((src + repr(launch.SMEM_B_PER_CLK)).encode()).hexdigest()


def _draws():
    """fastpath.DRAWS without importing it (the MoE routing draws the IR's MoE tables use)."""
    return os.environ.get("STEPMODEL_MOE_DRAWS", "prefix-v1")


def cache_key(init, ep, recipe, theta_path, recipe_settings=None):
    """The --out-dir cache key: (priced init, ep, recipe, theta bytes, every source, MoE draws, IR version, and the
    recipe-only settings when any are given)."""
    k = dict(init=_priced_init(init), ep=ep, recipe=recipe, theta=_sha(theta_path), code=_tree_digest(),
             draws=_draws(), ir=IR_VERSION)
    if recipe_settings:
        k["recipe_settings"] = recipe_settings
    return hashlib.sha256(json.dumps(k, sort_keys=True).encode()).hexdigest()[:24]


def merge_settings(init, recipe_settings):
    """The init the recipe resolves from: BLIS's init with the recipe-only settings merged into settings (a dict
    value, e.g. env or compilation_config, merged key by key; the recipe-only value wins). BLIS's init is not
    modified."""
    if not recipe_settings:
        return init
    def merge(a, b):
        out = dict(a)
        for k, v in b.items():
            out[k] = merge(out[k], v) if isinstance(v, dict) and isinstance(out.get(k), dict) else v
        return out
    return dict(init, settings=merge(dict(init.get("settings") or {}), recipe_settings))


def _priced_init(init):
    """The init without the serving host (settings.host_cpu, host_key): no price reads it (the recipes keep it as
    a summary label), so one IR serves every host of a cell; the Go side ignores it in CheckInit too."""
    st = {k: v for k, v in (init.get("settings") or {}).items() if k not in ("host_cpu", "host_key")}
    return dict(init, settings=st)


class Unsupported(Exception):
    """The deployment has an op the Go evaluator has no closed form for (exit status 3)."""


class Args:
    def __init__(self, ep, recipe, theta):
        self.ep, self.recipe, self.theta = ep, recipe, theta
        self.spec_k = self.acceptance = None


# --------------------------------------------------------------------------- geometry samples
def synth_batches(cfg, mml, n=3000, seed=1):
    """Random batches over the deployment's limits (decode, prefill, mixed, uniform) for the dependency check."""
    q, mnbt, mns = cfg["q"], cfg["max_num_batched_tokens"], cfg["max_num_seqs"]
    rng = random.Random(seed)
    out = []
    while len(out) < n:
        B = min(rng.choice([1, 2, 3, 4, 5, 8, 13, 16, 31, 64, 100, 128, 300]), mns)
        kind = rng.random()
        rows = []
        for i in range(B):
            if kind < 0.3 or (kind < 0.8 and i > 0):
                rows.append((q if kind < 0.15 else rng.randint(1, q), rng.randint(1, max(1, mml - q))))
            else:
                rows.append((rng.randint(1, 600), rng.choice([0, 0, rng.randint(1, max(1, mml - 600))])))
        if sum(r[0] for r in rows) <= mnbt:
            out.append(tuple(rows))
    return out


def dependency(op, geos):
    """The smallest coordinate set C (COORDS) such that (key, rep) is a function of C on every sample, or None."""
    kr = [(op.key(g), op.rep(g)) for g in geos]
    for n in range(0, 4):
        for c in itertools.combinations(COORDS, n):
            m = {}
            if all(m.setdefault(tuple(g[x] for x in c), v) == v for g, v in zip(geos, kr)):
                return c
    return None


# --------------------------------------------------------------------------- attention templates
def _cells(fn):
    return {n: c.cell_contents for n, c in zip(fn.__code__.co_freevars, fn.__closure__ or ())}


def fa3_template(sm, op):
    """FA3 (vLLM FLASH_ATTN, FLASHINFER priced as FA3) decode / prefill op -> template constants, or None."""
    lf = op.lower
    qn = getattr(lf, "__qualname__", "")
    if not qn.endswith("_fa3_attention_ops.<locals>.att"):
        return None
    which = "decode" if op.name.endswith("attn_decode") else "prefill" if op.name.endswith("attn_prefill") else None
    if which is None:
        return None
    c = _cells(lf)
    LA = sys.modules["lower_attention"]
    mod = lf.__globals__.get("__name__", "")
    if "fa3_rows_launches" not in lf.__code__.co_names:
        raise Unsupported(f"stepir: {op.name}: an FA3 att that does not lower through fa3_rows_launches")
    Hq, Hk, D, elem, W, aot, page = c["Hq"], c["Hk"], c["D"], c["elem"], c["W"], c["aot"], c["page"]
    # the static split cap: the key's flag int(T <= cap) (the pin: cfg max_capture; the tags: cfg cg_max when full
    # graphs exist, else 0), read from the key lambda's closure, where the recipe put it
    kf = op.key
    if getattr(kf, "__qualname__", "").startswith("_view_key."):
        vc = _cells(kf)
        g0 = sm.recipe.geometry(((1, 100), (7, 0)), sm.cfg)
        if vc["view"](g0) is not g0:
            raise Unsupported(f"stepir: {op.name}: the FA3 key is on a non-identity geometry view (a drafter pass)")
        kf = vc["f"]
    kc = _cells(kf)
    if "cap" not in kc:
        raise Unsupported(f"stepir: {op.name}: the FA3 key closes over no split cap")
    capS = int(kc["cap"])
    dr = int(LA.round_hd(D))
    tiles = {}
    for causal, local, nontma, one_wg in itertools.product((0, 1), repeat=4):
        BM, BN = LA.fa3_tile("vllm", dr, dr, bool(causal), bool(local), elem, bool(nontma), bool(one_wg))
        ovl = LA.fa3_overlap("vllm", dr, dr, bool(local), elem, bool(nontma), bool(one_wg))
        tiles[f"{causal}{local}{nontma}{one_wg}"] = [int(BM), int(BN), int(bool(ovl))]
    # two-level fp8 spill per KV block (fa3_main_and_tail), by (BM, BN, nontma)
    spill = {}
    if elem == 1:
        CF = LA.CF
        for t in tiles.values():
            BMk, BNk = t[0], t[1]
            for nontma in (0, 1):
                nw = max(BMk // 64, 1)
                ex = CF.fa3_live_regs(BMk, BNk, dr, "e4m3", True) - CF.fa3_reg_budget(nw, bool(nontma), True, True, dr)
                v = 2.0 * ex * 4.0 * nw * 128 if (ex > 0 and LA._fa3_frame(dr, dr, BMk, BNk) > 40) else 0.0
                spill[f"{BMk},{BNk},{nontma}"] = float(v)
    return dict(family="fa3", ctx=True, which=which, Hq=int(Hq), Hkv=int(Hk), D=int(D), Dr=dr, elem=int(elem), W=int(W),
                aot=int(bool(aot)), page=int(page), cap=int(capS), sms=int(LA.SMS), l2=float(LA.L2),
                tiles=tiles, spill=spill, recipe_module=mod)


def prep_template(sm, op):
    """head/prepare_inputs (B, T) of the pin (MRV2) or of a tag recipe (MRV1, _vdiff) -> constants, or None."""
    if not op.name.endswith("/prepare_inputs") or op.stage != "head":
        return None
    lf = op.lower
    mod = lf.__globals__.get("__name__", "")
    c = _cells(lf)
    if "mml" in c:          # _vdiff MRV1
        return dict(family="prep_mrv1", ctx=False, mml=int(c["mml"]), blk=int(c["blk"]), recipe_module=mod)
    return dict(family="prep_pin", ctx=False, recipe_module=mod)


def _family_plugins():
    """Template builders of the other families: step/stepir_fam_<family>.py, each with template(sm, op) -> dict
    or None (same contract as fa3_template; the dict names its family, ctx flag and constants)."""
    import glob
    import importlib
    out = []
    for p in sorted(glob.glob(os.path.join(HERE, "stepir_fam_*.py"))):
        out.append(importlib.import_module(os.path.basename(p)[:-3]).template)
    return tuple(out)


def _templates():
    return (fa3_template, prep_template) + _family_plugins()


# --------------------------------------------------------------------------- tables
def _price(sm, op, keys):
    """{key: (G, H)} via stepmodel's own pricing (vectorised lowering + the shared op cache)."""
    keys = list(dict.fromkeys(k for k in keys if k is not None))
    todo = [k for k in keys if (op.name, k) not in sm._op_cache]
    if todo:
        ints = sorted({k[0] for k in todo if isinstance(k, tuple) and k and isinstance(k[0], (int, np.integer))})
        fastpath.PRIME["T"] = ints or None
        try:
            for c0 in range(0, len(todo), 512):
                sm._op_price_many(op, todo[c0:c0 + 512])
                if sm.disk is not None and sm.disk.due():
                    sm.flush()
        finally:
            fastpath.PRIME["T"] = None
    # stepmodel skips a key another process has meanwhile written to the shared disk cache without loading it
    gone = [(op.name, k) for k in keys if (op.name, k) not in sm._op_cache]
    if gone:
        sm._op_cache.update(sm.disk.get_many(gone))
    return {k: sm._op_cache[(op.name, k)] for k in keys}


def build(init, ep, recipe, theta=None, extra=(), log=print, classify_only=False, recipe_settings=None):
    _heavy()
    a = Args(ep, recipe, theta)
    sm = SM._model_from_init(merge_settings(init, recipe_settings), a)
    sm.enable_disk_cache()
    cfg = sm.cfg
    if cfg.get("harness") == "fpm":
        raise Unsupported("stepir: the FPM harness window (host_terms serial segment) has no Go composition")
    if not cfg.get("async_sched", True):
        raise Unsupported("stepir: async_scheduling false (serial schedule/execute/update) has no Go composition")
    q, mnbt, mns, cap = cfg["q"], cfg["max_num_batched_tokens"], cfg["max_num_seqs"], cfg["max_capture"]
    dmr = cfg["dec_max_reqs"]
    mml = int((init.get("settings") or {}).get("max_model_len") or 9472)
    geo = lambda b: sm.recipe.geometry(tuple((int(x), int(y)) for x, y in b), cfg)
    samples = synth_batches(cfg, mml) + [tuple(map(tuple, b)) for b in extra]
    geos = [geo(b) for b in samples]

    # classify
    ops = []
    for op in sm.ops:
        t = None
        for f in _templates():
            t = f(sm, op)
            if t is not None:
                break
        reps = {op.rep(g) for g in geos}
        if t is not None:
            if len(reps) != 1:
                raise SystemExit(f"stepir: template op {op.name} has a varying rep {sorted(reps)[:5]}")
            t["rep"] = float(next(iter(reps)))
            ops.append((op, "template", t))
            continue
        dep = dependency(op, geos)
        if classify_only:
            ops.append((op, dep, None))
            continue
        if dep is None or not set(dep) <= {"mode", "T", "B"}:
            raise Unsupported(f"stepir: op {op.name}: key depends on {dep or 'context'}; no Go template for it yet")
        ops.append((op, dep, None))
    if classify_only:
        return ops, sm
    log(f"stepir: {sm.graph.name} {recipe}: {len(ops)} ops, "
        f"{sum(1 for o in ops if o[1] == 'template')} templates")

    # canonical batches
    full_B = [B for B in range(1, dmr + 1)] if dmr else []
    g_full = {B: geo([(q, 1)] * B) for B in full_B}
    g_T = {T: geo([(T, 0)]) for T in range(1, mnbt + 1)}

    def g_B(B, eager):
        if not eager:
            return geo([(1, 0)] * B) if B <= cap else None
        if B > cap:
            return geo([(1, 0)] * B) if B <= mnbt else None
        T = cap + 1
        return geo([(T - (B - 1), 0)] + [(1, 0)] * (B - 1)) if T <= mnbt else None
    g_Bpw = {B: g_B(B, False) for B in range(1, mns + 1)}
    g_Beg = {B: g_B(B, True) for B in range(1, mns + 1)}
    for B, g in g_full.items():
        assert g["mode"] == "FULL", (B, g["mode"])
    for T, g in g_T.items():
        assert g["mode"] == ("PIECEWISE" if T <= cap else "EAGER"), (T, g["mode"])

    nanv = lambda n: np.full(n, np.nan)
    tab = {"full_G": nanv(dmr + 1), "full_H": nanv(dmr + 1), "T_G": nanv(mnbt + 1), "T_H": nanv(mnbt + 1),
           "Bpw_G": nanv(mns + 1), "Bpw_H": nanv(mns + 1), "Beg_G": nanv(mns + 1), "Beg_H": nanv(mns + 1)}
    for arr in tab.values():
        arr[1:] = 0.0
    contrib = {"full": [], "T": [], "B": []}

    def add(name_G, name_H, idx, op, gs):
        keys = [(op.key(g), op.rep(g)) for g in gs]
        prices = _price(sm, op, [k for k, r in keys if r > 0])
        for i, (k, r) in zip(idx, keys):
            if k is None or r <= 0:
                continue
            G, H = prices[k][0], prices[k][1]
            tab[name_G][i] += r * G
            tab[name_H][i] += r * H

    t0 = time.time()
    for op, dep, t in ops:
        t1 = time.time()
        if dep == "template" and t["ctx"]:
            continue
        # FULL mode: every count op at B (T = q B); 2-D templates included (T = q B is fixed by B)
        if full_B:
            add("full_G", "full_H", full_B, op, [g_full[B] for B in full_B])
            contrib["full"].append(op.name)
        if dep == "template":
            continue           # nonfull: the Go template prices it
        if set(dep) <= {"mode", "T"}:
            Ts = list(g_T)
            add("T_G", "T_H", Ts, op, [g_T[T] for T in Ts])
            contrib["T"].append(op.name)
        else:
            for nm, gb in (("Bpw", g_Bpw), ("Beg", g_Beg)):
                Bs = [B for B, g in gb.items() if g is not None]
                add(nm + "_G", nm + "_H", Bs, op, [gb[B] for B in Bs])
            contrib["B"].append(op.name)
        log(f"  {op.name:50s} dep={dep} {time.time() - t1:7.1f}s")
    sm.flush()
    log(f"stepir: tables {time.time() - t0:.0f}s")

    # composition constants (recipe compose/host_terms, checked below against the recipe on the samples)
    tp_ = SM.coef(sm.theta, "t_pyop")
    th_ = SM.coef(sm.theta, "t_host")
    NL = cfg["_nl"]
    rep = {"FULL": 1, "PIECEWISE": (NL + 1 if cfg["breakable"] else 2 * NL + 1), "EAGER": 0}
    if cfg["spec_k"] > 1:
        rep = {k: v + cfg["spec_k"] - 1 for k, v in rep.items()}
    hc = getattr(sm.recipe, "HOST_COUNTS", None) or sm.recipe.BASE.HOST_COUNTS
    chain = [list(hc["chain"])]
    if cfg["spec_k"]:
        chain.append([hc["draft"][0], 0.0])
    if cfg.get("attn_backend") == "FLASHINFER" and getattr(sm.recipe, "BASE", None) is not None:
        chain.append([15.0, 0.5])
    # recipe compose: each graph replay costs shared.t_drv; a PIECEWISE or eager step of a non-breakable graph adds
    # shared.piece_pyops(NL) framework ops (t_pyop each)
    pieces = 0.0 if cfg["breakable"] else float(SH.piece_pyops(NL))
    comp = dict(t_pyop=tp_, t_host=th_, t_drv=float(SH.t_drv(th_, tp_)), replays=rep,
                pyops={"FULL": 0.0, "PIECEWISE": pieces, "EAGER": pieces}, chain=chain, update=list(hc["update"]))

    e = {n: float(np.exp(float(sm.theta[i]))) for i, n in enumerate(launch.NAMES)}
    chip = launch.Chip()
    ir = dict(
        version=IR_VERSION, kind="blis-exp-step-ir",
        init=init, generator=dict(ep=ep, recipe=recipe, theta=os.path.relpath(sm.theta_path, HERE),
                                  theta_sha256=_sha(sm.theta_path), code_digest=fastpath.code_digest(SM.EXP), evaluator=evaluator_digest(),
                                  catalog_graph=os.path.relpath(sm.graph.dir, SM.REPO), moe_draws=fastpath.DRAWS,
                                  **({"recipe_settings": recipe_settings} if recipe_settings else {})),
        cfg=dict(q=q, mnbt=mnbt, mns=mns, max_capture=cap, dec_max_reqs=dmr, dec_sizes=list(map(int, cfg["dec_sizes"])),
                 tok_sizes=list(map(int, cfg["tok_sizes"])), nl=NL, breakable=bool(cfg["breakable"]), spec_k=int(cfg["spec_k"])),
        coef=e, chip=dict(sms=chip.sms, bf16=chip.bf16, fp8=chip.fp8, tf32=chip.tf32, fp32=chip.fp32, hbm=chip.hbm),
        compose=comp,
        tables={k: _b64(v) for k, v in tab.items()},
        contrib=contrib,
        templates=[dict(t, name=op.name) for op, dep, t in ops if dep == "template"],
    )
    worst = 0.0
    for b in samples[:COMPOSE_CHECK]:
        ref = sm.step([list(x) for x in b])
        worst = max(worst, abs(ir_step_py(ir, sm, b) / ref - 1))
    if worst > 1e-12:
        raise SystemExit(f"stepir: the IR's composition differs from stepmodel by {worst:.3e} (relative) on the samples")
    log(f"stepir: composition check on {min(len(samples), COMPOSE_CHECK)} batches: max rel diff {worst:.1e}")
    return ir, sm


COMPOSE_CHECK = 300


# --------------------------------------------------------------------------- reference evaluation of the IR
def ir_step_py(ir, sm, batch):
    """The Go evaluator's composition in Python with the templates priced by stepmodel itself: checks the table
    classification and composition constants (not the Go closed forms)."""
    cfg = sm.cfg
    g = sm.recipe.geometry(tuple((int(x), int(y)) for x, y in batch), cfg)
    tab = {k: np.frombuffer(base64.b64decode(v), "<f8") for k, v in ir["tables"].items()}
    B, T = g["B"], int(g["T"])
    if g["mode"] == "FULL":
        G, H = tab["full_G"][B], tab["full_H"][B]
    else:
        nm = "Bpw" if g["mode"] == "PIECEWISE" else "Beg"
        G = tab["T_G"][T] + tab[nm + "_G"][B]
        H = tab["T_H"][T] + tab[nm + "_H"][B]
    byname = {op.name: op for op in sm.ops}
    for t in ir["templates"]:
        if g["mode"] == "FULL" and not t["ctx"]:
            continue
        op = byname[t["name"]]
        k = op.key(g)
        if k is None or op.rep(g) <= 0:
            continue
        pg, ph = sm._op_price(op, k)[:2]
        G += op.rep(g) * pg
        H += op.rep(g) * ph
    c = ir["compose"]
    H += c["replays"][g["mode"]] * c["t_drv"]
    H += c["pyops"][g["mode"]] * c["t_pyop"]
    chain = 0.0
    for i, (a0, a1) in enumerate(c["chain"]):
        chain = (a0 + a1 * B) * c["t_pyop"] if i == 0 else chain + (a0 + a1 * B) * c["t_pyop"]
    upd = (c["update"][0] + c["update"][1] * B) * c["t_pyop"]
    return max(G, H + chain, upd)


def main():
    ap = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    ap.add_argument("--init", help="init JSON ({'init': {...}} or the bare init object)")
    ap.add_argument("--init-file", help="file holding the init JSON (first line)")
    ap.add_argument("--ep", type=int, default=None)
    ap.add_argument("--recipe", default=None)
    ap.add_argument("--theta", default=None)
    ap.add_argument("--out", help="IR file to write")
    ap.add_argument("--out-dir", help="IR cache directory: the IR is written as <dir>/<key>.json, key = sha256 of "
                    "(init, ep, recipe, theta bytes, code digest, MoE draws); an existing one is reused. The path is "
                    "printed on stdout")
    ap.add_argument("--recipe-settings", default=None,
                    help="JSON object: engine keys/env the run resolved that BLIS cannot state (see the module doc)")
    ap.add_argument("--check", help="jsonl of batches ({'b': [[new, ctx], ...]} per line) checked against stepmodel")
    a = ap.parse_args()
    raw = a.init if a.init else open(a.init_file).readline()
    msg = json.loads(raw)
    init = msg.get("init", msg)
    rs = json.loads(a.recipe_settings) if a.recipe_settings else None
    if rs is not None and not isinstance(rs, dict):
        ap.error("--recipe-settings must be a JSON object")
    if not a.recipe:
        _heavy()
    recipe = a.recipe or SM.recipe_for(init.get("version"))
    extra = []
    if a.check:
        for line in open(a.check):
            d = json.loads(line)
            if "b" in d:
                extra.append(d["b"])
    if not a.out and not a.out_dir:
        ap.error("--out or --out-dir")
    out = a.out
    if a.out_dir:
        if a.theta:
            theta_path = a.theta
        else:
            _heavy()
            theta_path = SM.load_theta(None)[1]
        key = cache_key(init, a.ep, recipe, theta_path, rs)
        os.makedirs(a.out_dir, exist_ok=True)
        out = os.path.join(a.out_dir, key + ".json")
        if os.path.exists(out) and not a.check:
            print(out)
            return 0
    try:
        ir, sm = build(init, a.ep, recipe, a.theta, extra=extra[:3000], log=lambda s: print(s, file=sys.stderr, flush=True),
                        recipe_settings=rs)
    except Unsupported as e:
        print(e, file=sys.stderr)
        return 3
    tmp = out + f".tmp{os.getpid()}"
    with open(tmp, "w") as f:
        json.dump(ir, f, separators=(",", ":"))
    os.replace(tmp, out)
    print(f"stepir: wrote {out} ({os.path.getsize(out) / 1e6:.1f} MB)", file=sys.stderr)
    if a.out_dir:
        print(out)
    if extra:
        worst = 0.0
        for b in extra:
            ref = sm.step(b)
            got = ir_step_py(ir, sm, b)
            worst = max(worst, abs(got / ref - 1))
        print(f"stepir: python IR check on {len(extra)} batches: max rel diff {worst:.3e}", file=sys.stderr)
    return 0


if __name__ == "__main__":
    sys.exit(main())
