"""stepmodel: a general step-time library for LLM serving engines on one GPU SKU (H200 first).

    step time = compose(recipe, catalog graph, batch; theta)

Three inputs, each with one owner (GATES.md amendment 7, lowering rule):
  * model dimensions and op roles: the BLIS catalog graph, substrate/catalog/models/<name>/graph.yaml
    (read here, generically: layer kinds, stack, head, embedding, speculator);
  * structure: a per-engine-version recipe, step/recipes/<engine>-<version>.py, written by code analysis
    of that exact engine version (dispatch/backend per op, fusion, graph mode, host critical path,
    overlap, collectives); every choice cites repo@commit:path:lines, guessed ones carry guessed=1;
  * pricing: theta only (a breadth/results/breadth-h200_sxm-*.json `waves` theta; default the newest).
Nothing here reads a timing; nothing is fitted.

Recipe protocol (a module; see recipes/vllm-0.35.0.py):
  ENGINE, VERSION, COMMIT                      identity
  resolve(graph, serve) -> cfg                 resolved engine settings (dict, with 'cites')
  geometry(batch, cfg) -> geo                  per-step shape facts from [[new, ctx], ...]
  ops(graph, cfg) -> [Op]                      every op of a step (target, head, drafter)
  compose(parts, geo, cfg, host) -> (t, info)  the step composition (overlap, host critical path)
  host_terms(geo, cfg, theta) -> dict          host seconds by segment (from counts x host coefficients)

Op: name, rep (multiplicity per step), stage ('fwd' | 'head' | 'draft' | ...), key(geo) -> hashable or
None (absent this step), lower(key) -> launch DataFrame (breadth/SCHEMA.md). Launch prices come from
breadth/launch.py:launch_time with the 'waves' form, so the evaluator is the breadth pass's, unchanged.

CLI:
  stepmodel.py --model glm-5.3 [--theta F] [--recipe vllm-0.35.0] --batch '[[1,8000],[512,0]]'
  stepmodel.py --serve [--theta F] [--recipe ...]    BLIS hook protocol (engines/vllm/vllmengine/exp_stepcost.go)
  stepmodel.py --selftest                            synthetic batches for every recipe model
"""
from __future__ import annotations

import argparse
import glob
import importlib.util
import json
import math
import os
import sys
import time

import numpy as np
import pandas as pd

HERE = os.path.dirname(os.path.abspath(__file__))
EXP = os.path.dirname(HERE)
REPO = os.path.abspath(os.path.join(EXP, "..", "..", "..", ".."))
CATALOG = os.environ.get("BLIS_CATALOG", os.path.join(REPO, "substrate", "catalog"))
for p in (os.path.join(EXP, "breadth"), EXP, os.path.join(EXP, "lowering"), HERE):
    if p not in sys.path:
        sys.path.insert(0, p)

import launch  # noqa: E402
import torch  # noqa: E402
import fastpath  # noqa: E402

if os.environ.get("STEPMODEL_SLOW") != "1":      # STEPMODEL_SLOW=1: the reference path (verify_fastpath.py)
    fastpath.install()

torch.set_default_dtype(torch.float64)


# ============================================================================ catalog graph
class Graph:
    """A catalog ModelGraph, read generically. No model name is special-cased here."""

    def __init__(self, name, catalog=CATALOG):
        import yaml
        self.name = name
        self.dir = os.path.join(catalog, "models", name)
        p = os.path.join(self.dir, "graph.yaml")
        if not os.path.exists(p):
            raise SystemExit(f"stepmodel: model {name!r} not in the catalog ({p})")
        self.doc = yaml.safe_load(open(p))
        self.glob = self.doc.get("global", {})
        self.kinds = {k["id"]: k["nodes"] for k in self.doc.get("layer_kinds", [])}
        self.head = self.doc.get("head", [])
        self.embedding = self.doc.get("embedding", [])
        self.speculator = self.doc.get("speculator")
        cj = os.path.join(self.dir, "config.json")
        self.config = json.load(open(cj)) if os.path.exists(cj) else {}

    @staticmethod
    def expand(stack):
        seq = list(stack.get("prologue", []))
        seq += list(stack.get("pattern", [])) * int(stack.get("repeat", 1))
        seq += list(stack.get("epilogue", []))
        return seq

    def layer_counts(self, stack=None):
        """{layer_kind_id: count} for the target stack (or a given stack)."""
        seq = self.expand(stack or self.doc["stack"])
        out = {}
        for k in seq:
            out[k] = out.get(k, 0) + 1
        return out

    @property
    def n_layers(self):
        return len(self.expand(self.doc["stack"]))

    def node(self, kind, op=None, role=None, **match):
        for n in self.kinds[kind]:
            if op is not None and n.get("op") != op:
                continue
            if role is not None and n.get("role") != role:
                continue
            if all(n.get(k) == v for k, v in match.items()):
                return n
        return None

    def nodes(self, kind):
        return self.kinds[kind]

    @property
    def hidden(self):
        return int(self.glob["hidden_size"])

    @property
    def vocab(self):
        return int(self.glob["vocab_size"])


# ============================================================================ theta
def newest_theta(form="waves"):
    cands = []
    for f in glob.glob(os.path.join(EXP, "breadth", "results", "breadth-h200_sxm-*.json")):
        try:
            d = json.load(open(f))
            if "theta" in d.get("forms", {}).get(form, {}):
                cands.append((os.path.getmtime(f), f))
        except Exception:
            continue
    if not cands:
        raise SystemExit("stepmodel: no breadth-h200_sxm-*.json with a waves theta")
    return max(cands)[1]


def load_theta(path=None, form="waves"):
    path = path or newest_theta(form)
    th = json.load(open(path))["forms"][form]["theta"]
    missing = [n for n in launch.NAMES if n not in th]
    if missing:
        raise SystemExit(f"stepmodel: theta {path} lacks {missing}")
    return torch.as_tensor([th[n] for n in launch.NAMES]), path


def coef(theta, name):
    """A theta coefficient in physical units."""
    return float(torch.exp(theta[launch.NAMES.index(name)]))


# ============================================================================ pricing
def price_launches(L, theta, chip=None):
    """One op's launches (all row 0) -> (G, H, launches of the chosen alt); fastpath.price_rows unless
    STEPMODEL_SLOW=1 (then price_launches_ref)."""
    fastpath.THETA_READS[0] += 1     # a lowering that calls this resolved a choice at the theta (LowerCache scope)
    if os.environ.get("STEPMODEL_SLOW") == "1":
        return price_launches_ref(L, theta, chip)
    if L is None or not len(L):
        return 0.0, 0.0, 0
    G, H, N = fastpath.price_rows(L.assign(row=0) if (L["row"].to_numpy() != 0).any() else L, theta, 1,
                                  coef(theta, "t_host"), coef(theta, "t_pyop"))
    return float(G[0]), float(H[0]), int(N[0])


def price_alts(L, theta):
    """(alts ascending, G, H): G[i], H[i] are price_launches(L[L.alt == alts[i]], theta)'s G and H, all alts in
    one evaluation (fastpath.price_rows prices each row's (row, alt) group exactly as it prices the group alone:
    the same launches, summed in the same order). For a lowering that resolves a runtime choice at the theta."""
    fastpath.THETA_READS[0] += 1
    alt = L["alt"].to_numpy()
    alts = np.unique(alt)
    if os.environ.get("STEPMODEL_SLOW") == "1":
        r = [price_launches_ref(L[alt == a], theta) for a in alts]
        return alts, np.array([x[0] for x in r]), np.array([x[1] for x in r])
    G, H, _ = fastpath.price_rows(L.assign(row=np.searchsorted(alts, alt)), theta, len(alts),
                                  coef(theta, "t_host"), coef(theta, "t_pyop"))
    return alts, G, H


def price_launches_ref(L, theta, chip=None):
    """One op's launches (row = 0 for one key) -> (G seconds, H seconds, launches of the chosen alt).
    G: device time of the launch sequence excluding its host-issue share; H: host issue cost
    ((1 - graph) t_host + host_ops t_pyop), as step/compose.py:price splits it. Min over alts of
    the series sum (launch.row_time semantics); streams > 0 run concurrently with stream 0."""
    fastpath.THETA_READS[0] += 1
    if L is None or not len(L):
        return 0.0, 0.0, 0
    chip = chip or launch.Chip()
    T = launch.tensors(L)
    t = launch.launch_time(theta, T, chip, "waves").numpy()
    e_host, e_py = coef(theta, "t_host"), coef(theta, "t_pyop")
    h = (1 - L["graph"].to_numpy(float)) * e_host + L["host_ops"].to_numpy(float) * e_py
    alt = L["alt"].to_numpy(int)
    st = L["stream"].to_numpy(int)
    best = None
    for a in np.unique(alt):
        m = alt == a
        g_s = {}
        for s in np.unique(st[m]):
            ms = m & (st == s)
            g_s[s] = float((t[ms] - h[ms]).sum())
        gs = g_s.pop(0, 0.0)
        side = max(g_s.values()) if g_s else 0.0
        G = max(gs, side)
        H = float(h[m].sum())
        if best is None or G + H < best[0] + best[1]:
            best = (G, H, int(m.sum()))
    return best


def check_finite(L, op):
    num = L[launch.NUM].to_numpy(float)
    bad = ~np.isfinite(num)
    if bad.any():
        cols = [launch.NUM[j] for j in np.unique(np.nonzero(bad)[1])]
        raise AssertionError(f"{op}: non-finite launch fields {cols}")
    if (L["grid"].to_numpy(float) <= 0).any():
        raise AssertionError(f"{op}: grid <= 0")


# ============================================================================ lowering identity
class _NoPrint(Exception):
    pass


def _fingerprint(v, depth=0):
    """A value's identity for _lowering_aliases: scalars by type and repr (so -0.0 != 0.0 and NaN == NaN only
    by repr), tuples elementwise, functions by code object, globals, defaults and closure cells (recursively),
    anything else (dicts, lists, modules, objects) by its id: two ops whose lowerings fingerprint alike run the
    same code on the same values."""
    import types
    if depth > 8:
        raise _NoPrint
    if v is None or isinstance(v, (bool, int, float, str, bytes, np.integer, np.floating, np.bool_)):
        return (type(v).__name__, repr(v))
    if isinstance(v, tuple):
        return ("tuple",) + tuple(_fingerprint(x, depth + 1) for x in v)
    if isinstance(v, types.FunctionType):
        cells = []
        for c in v.__closure__ or ():
            try:
                cells.append(_fingerprint(c.cell_contents, depth + 1))
            except ValueError:            # an empty cell
                cells.append(("empty",))
        return ("fn", id(v.__code__), id(v.__globals__), _fingerprint(v.__defaults__, depth + 1),
                _fingerprint(tuple(sorted((v.__kwdefaults__ or {}).items())), depth + 1), tuple(cells),
                tuple(sorted((k, id(x)) for k, x in vars(v).items())))
    return ("id", id(v))


def _lowering_aliases(ops):
    """{op name: name of the first op (in ops order) whose lowering is the same function on the same values}:
    such ops lower every key to the same launches (e.g. a model's per-layer-kind copies of one projection), so
    the lowering cache lowers a key once for all of them. Ops whose lowering cannot be fingerprinted keep their
    own name."""
    first, out = {}, {}
    for op in ops:
        try:
            fp = (_fingerprint(op.lower), _fingerprint(op.lower_many))
        except _NoPrint:
            continue
        out[op.name] = first.setdefault(fp, op.name)
    return out


# ============================================================================ the model
def load_recipe(name):
    p = os.path.join(HERE, "recipes", name + ".py")
    if not os.path.exists(p):
        raise SystemExit(f"stepmodel: no recipe {p}")
    spec = importlib.util.spec_from_file_location("recipe_" + name.replace("-", "_").replace(".", "_"), p)
    mod = importlib.util.module_from_spec(spec)
    sys.modules[spec.name] = mod          # recipes and their _arch_ plugins reach the module by name
    spec.loader.exec_module(mod)
    return mod


class StepModel:
    def __init__(self, model, serve=None, recipe="vllm-0.35.0", theta=None, catalog=CATALOG):
        self.recipe = load_recipe(recipe)
        self.graph = Graph(model, catalog)
        self.theta, self.theta_path = load_theta(theta)
        for name, mod in list(sys.modules.items()):     # the recipe, its base and plugins resolve choices at this theta
            if name.startswith("recipe_") and hasattr(mod, "THETA"):
                mod.THETA = self.theta
        self.cfg = self.recipe.resolve(self.graph, dict(serve or {}))
        self.ops = self.recipe.ops(self.graph, self.cfg)
        self._lower_as = _lowering_aliases(self.ops)    # op name -> the first op with the same lowering
        # the MoE frame memo: the pin recipe's LM, or a version recipe's (_vdiff: its BASE's)
        lm = getattr(self.recipe, "LM", None) or getattr(getattr(self.recipe, "BASE", None), "LM", None)
        if os.environ.get("STEPMODEL_SLOW") != "1" and lm is not None:
            fastpath.install_moe(lm)
        self.moestats = None
        self._op_cache = {}      # (op name, key) -> (G, H, nlaunch, guessed share)
        self._step_cache = {}    # exact batch signature -> seconds
        self.check = False       # selftest: assert launch fields finite on every new lowering
        self.disk = None         # persistent op-price cache (fastpath.OpCache), opened by enable_disk_cache
        self.lower = None        # persistent lowering cache (fastpath.LowerCache), opened by enable_disk_cache
        self.stats = {"miss": 0, "prefetched": 0, "disk": 0}
        self._disk_loaded = set()

    def enable_disk_cache(self, path=None):
        path = path or os.environ.get("STEPMODEL_CACHE",
                                      os.path.expanduser("~/.cache/blis-invariance/stepmodel-opcache.sqlite"))
        scope = fastpath.scope_of(fastpath.code_digest(EXP), self.theta_path, self.graph.dir, self.cfg)
        if os.environ.get("STEPMODEL_SCOPE_DEBUG"):
            print("SCOPE", scope[:12], fastpath.code_digest(EXP)[:12], self.theta_path, file=sys.stderr)
        self.disk = fastpath.OpCache(path, scope)
        if os.environ.get("STEPMODEL_LOWERCACHE", "1") != "0" and os.environ.get("STEPMODEL_SLOW") != "1":
            free, th = fastpath.lowercache_scopes(EXP, self.recipe.__name__, self.theta_path, self.graph.dir, self.cfg)
            self.lower = fastpath.LowerCache(fastpath.lowercache_root(), free, th)
        if os.environ.get("STEPMODEL_SLOW") != "1":
            self.moestats = fastpath.StatsMemo(path, EXP)
        n = self.disk.count()           # read lazily: a memory miss asks the cache before lowering
        self.stats["disk"] = n
        return n

    def flush(self):
        if self.disk is not None:
            self.disk.flush()
        if self.moestats is not None:
            self.moestats.flush()

    def _op_price_many(self, op, keys):
        """Price many keys of one op: lower each (vectorised when the op has lower_many), price all rows in one
        launch_time evaluation (fastpath.price_rows is row-wise identical to price_launches)."""
        keys = [k for k in keys if (op.name, k) not in self._op_cache]
        if self.disk is not None and keys:
            got = self.disk.get_many([(op.name, k) for k in keys])
            keys = [k for k in keys if (op.name, k) not in got]
        if not keys:
            return
        L = self._lowered(op, keys)
        if self.check and L is not None and len(L):
            check_finite(L, op.name)
        G, H, N = fastpath.price_rows(L, self.theta, len(keys), coef(self.theta, "t_host"), coef(self.theta, "t_pyop"))
        gsh = np.zeros(len(keys))
        if L is not None and len(L):
            r = L["row"].to_numpy(np.int64)
            gsum = np.zeros(len(keys))
            cnt = np.zeros(len(keys))
            np.add.at(gsum, r, L["guessed"].to_numpy(float))
            np.add.at(cnt, r, 1)
            gsh = np.where(cnt > 0, gsum / np.maximum(cnt, 1), 0.0)
        for i, k in enumerate(keys):
            self._store((op.name, k), (float(G[i]), float(H[i]), int(N[i]), float(gsh[i])))

    def _lower_keys(self, op, keys):
        """(launches of keys with row i = keys[i], per key: did its lowering read the theta)."""
        if op.lower_many is not None:
            r0 = fastpath.THETA_READS[0]
            L = op.lower_many(keys)
            return L, [fastpath.THETA_READS[0] != r0] * len(keys)
        parts, rows, used = [], [], []
        for i, k in enumerate(keys):
            r0 = fastpath.THETA_READS[0]
            f = op.lower(k)
            used.append(fastpath.THETA_READS[0] != r0)
            if f is not None and len(f):
                parts.append(f)
                rows.append(np.full(len(f), i, np.int64))
        if not parts:
            return None, used
        L = pd.concat(parts, ignore_index=True)
        L["row"] = np.concatenate(rows)
        return L, used

    def _lowered(self, op, keys):
        """Launches of keys (row i = keys[i]) for pricing: the lowering cache's where it holds a key, else lowered
        (and stored). With the cache, only the numeric fields pricing reads."""
        if self.lower is None:
            return self._lower_keys(op, keys)[0]
        name = self._lower_as.get(op.name, op.name)
        miss = self.lower.missing(name, keys)
        if miss:
            L, used = self._lower_keys(op, miss)
            self.lower.add(name, miss, L, used)
        return self.lower.frame(name, keys)

    def _store(self, ck, hit):
        self._op_cache[ck] = hit
        if self.disk is not None:
            self.disk.put(ck, hit)

    def _op_price(self, op, key):
        ck = (op.name, key)
        hit = self._op_cache.get(ck)
        if hit is not None:
            return hit
        many = getattr(op, "lower_many", None)
        if self.disk is not None:
            if many is None or op.neighbors is None:
                # an op without a neighbourhood: its whole cached set, once (bounded: count-keyed ops)
                if op.name not in self._disk_loaded:
                    self._disk_loaded.add(op.name)
                    self._op_cache.update(self.disk.load_op(op.name))
                    hit = self._op_cache.get(ck)
                    if hit is not None:
                        return hit
            else:
                # the key's prefetch box in one query: later steps then hit memory
                box = [ck] + [(op.name, k) for k in op.neighbors(key) if (op.name, k) not in self._op_cache]
                got = self.disk.get_many(box)
                self._op_cache.update(got)
                if ck in got:
                    return got[ck]
        self.stats["miss"] += 1
        if many is not None and os.environ.get("STEPMODEL_SLOW") != "1":
            # vectorised: this key and the neighbours a following step is likely to ask for, in one lowering
            keys = [key] + [k for k in op.neighbors(key) if k != key and (op.name, k) not in self._op_cache]
            L = self._lowered(op, keys)
            if self.check and L is not None and len(L):
                check_finite(L, op.name)
            G, H, N = fastpath.price_rows(L, self.theta, len(keys), coef(self.theta, "t_host"), coef(self.theta, "t_pyop"))
            if L is not None and len(L):
                gsum = np.zeros(len(keys))
                cnt = np.zeros(len(keys))
                np.add.at(gsum, L["row"].to_numpy(np.int64), L["guessed"].to_numpy(float))
                np.add.at(cnt, L["row"].to_numpy(np.int64), 1)
                gsh = np.where(cnt > 0, gsum / np.maximum(cnt, 1), 0.0)
            else:
                gsh = np.zeros(len(keys))
            for i, k in enumerate(keys):
                self._store((op.name, k), (float(G[i]), float(H[i]), int(N[i]), float(gsh[i])))
            self.stats["prefetched"] += len(keys) - 1
            return self._op_cache[ck]
        L = self._lowered(op, [key]) if self.lower is not None else op.lower(key)
        if self.check and L is not None and len(L):
            check_finite(L, op.name)
        G, H, n = price_launches(L, self.theta)
        gs = float(L["guessed"].astype(float).mean()) if L is not None and len(L) else 0.0
        hit = (G, H, n, gs)
        self._store(ck, hit)
        return hit

    def step(self, batch, detail=False):
        """batch: [[new_tokens, context_tokens], ...] (the hook's rows). -> seconds (, info)."""
        sig = tuple((int(a), int(b)) for a, b in batch)
        if not detail and sig in self._step_cache:
            return self._step_cache[sig]
        if not sig:
            return (0.0, {}) if detail else 0.0
        geo = self.recipe.geometry(sig, self.cfg)
        parts = {}
        for op in self.ops:
            key = op.key(geo)
            if key is None or op.rep(geo) <= 0:
                continue
            G, H, n, gs = self._op_price(op, key)
            r = op.rep(geo)
            p = parts.setdefault(op.stage, {"G": 0.0, "H": 0.0, "launches": 0.0, "ops": {}})
            p["G"] += r * G
            p["H"] += r * H
            p["launches"] += r * n
            p["ops"][op.name] = (r * G, r * H, gs)
        host = self.recipe.host_terms(geo, self.cfg, self.theta)
        t, info = self.recipe.compose(parts, geo, self.cfg, host, self.theta)
        if not math.isfinite(t) or t <= 0:
            raise AssertionError(f"non-finite or non-positive step time {t} for {sig[:4]}...")
        self._step_cache[sig] = t
        if detail:
            info.update(parts=parts, host=host, geo={k: v for k, v in geo.items() if not k.startswith("_")})
            return t, info
        return t


# ============================================================================ hook protocol
def _model_from_init(init, args):
    """The init line {"init": {"model", "tp", "version", "settings"}} -> StepModel."""
    s = dict(init.get("settings") or {})
    serve = {"tp": int(init.get("tp") or 1)}
    serve.update(s)
    for k in ("ep", "spec_k", "acceptance"):
        v = getattr(args, k, None)
        if v is not None:
            serve[k] = v
    return StepModel(init["model"], serve, recipe=args.recipe or recipe_for(init.get("version")), theta=args.theta)


def recipe_for(version, engine="vllm"):
    """The recipe for an engine version string: '0.35.0+3b3ffc977c2a' and near-pin '0.35.0-dev+g<sha>' -> vllm-0.35.0
    (the pin recipe covers the CI window, see its header); '0.22.0' -> vllm-0.22.0. An unknown version is refused."""
    if not version:
        return "vllm-0.35.0"
    v = str(version).split("+")[0].replace("-dev", "")
    name = f"{engine}-{v}"
    if not os.path.exists(os.path.join(HERE, "recipes", name + ".py")):
        raise SystemExit(f"stepmodel: no recipe for engine version {version!r} (looked for recipes/{name}.py)")
    return name


def serve(args):
    out = sys.stdout
    sm = None
    n = 0
    t0 = time.time()
    for line in sys.stdin:
        line = line.strip()
        if not line:
            continue
        msg = json.loads(line)
        if "init" in msg:
            sm = _model_from_init(msg["init"], args)
            if not args.no_cache:
                nd = sm.enable_disk_cache()
                print(f"stepmodel: op cache {sm.disk.path} scope {sm.disk.scope[:12]}: {nd} prices loaded", file=sys.stderr, flush=True)
            print(f"stepmodel: serving {sm.graph.name} with {os.path.basename(sm.recipe.__file__)} "
                  f"theta {os.path.relpath(sm.theta_path, HERE)}; cfg {json.dumps(sm.cfg.get('summary', {}))}",
                  file=sys.stderr, flush=True)
            continue
        if sm is None:
            raise SystemExit("stepmodel --serve: batch before init")
        t = sm.step(msg["batch"])
        out.write(json.dumps({"t": t}) + "\n")
        out.flush()
        if sm.disk is not None and sm.disk.due():
            sm.flush()
        n += 1
        if n % 2000 == 0:
            print(f"stepmodel: {n} steps, {len(sm._step_cache)} unique, {len(sm._op_cache)} op shapes, "
                  f"{time.time() - t0:.0f}s", file=sys.stderr, flush=True)
    if sm is not None and sm.disk is not None:
        sm.flush()


# ============================================================================ prime
def prime(args):
    """Fill the shared op cache for one hook configuration before a run: every op whose key depends only on
    counts (tokens, requests, mode), over every decode count 1..max_num_seqs and every prefill token count
    1..max_num_batched_tokens (EAGER counts above the capture ceiling every --eager-stride). Attention (keyed by
    context) is left to the run's own vectorised prefetch. Same init line as the hook gets, so the same scope."""
    msg = json.loads(args.prime)
    init = msg.get("init", msg)
    sm = _model_from_init(init, args)
    n0 = sm.enable_disk_cache()
    cfg = sm.cfg
    q = cfg["q"]
    mns, mnbt, cap = cfg["max_num_seqs"], cfg["max_num_batched_tokens"], cfg["max_capture"]
    geo = lambda b: sm.recipe.geometry(tuple((int(a), int(c)) for a, c in b), cfg)
    # count-keyed: the key does not move with context (decode) or prefix (prefill)
    probes = [(geo([[q, 1000]] * 8), geo([[q, 1777]] * 8))]
    for T in (max(q + 1, 300), min(mnbt, 2000)):
        probes.append((geo([[T, 0]]), geo([[T, 640]])))
    counted = [op for op in sm.ops if all(op.key(a) == op.key(b) for a, b in probes)]
    Ts = list(range(1, min(cap, mnbt) + 1)) + list(range(cap + 1, mnbt + 1, max(1, args.eager_stride)))
    if Ts[-1] != mnbt:
        Ts.append(mnbt)
    geos = [geo([[q, 1000]] * B) for B in range(1, mns + 1)] + [geo([[T, 0]]) for T in Ts if T > q]
    t0 = time.time()
    done = 0
    for op in counted:
        keys = []
        seen = set()
        for g in geos:
            if op.rep(g) <= 0:
                continue
            k = op.key(g)
            if k is not None and k not in seen and (op.name, k) not in sm._op_cache:
                seen.add(k)
                keys.append(k)
        ints = sorted({k[0] for k in keys if isinstance(k, tuple) and k and isinstance(k[0], (int, np.integer))})
        fastpath.PRIME["T"] = ints or None
        t1 = time.time()
        for c0 in range(0, len(keys), 512):
            sm._op_price_many(op, keys[c0:c0 + 512])
        fastpath.PRIME["T"] = None
        done += len(keys)
        if args.detail:
            print(f"  {op.name:40s} {len(keys):6d} keys {time.time() - t1:7.1f}s", file=sys.stderr, flush=True)
        if sm.disk.due():
            sm.flush()
    # context-keyed ops with a vectorised lowering (FA3 decode): every decode count x context in --ctx lo:hi
    if args.ctx:
        lo, hi = (int(x) for x in args.ctx.split(":"))
        vec = [op for op in sm.ops if op not in counted and op.lower_many is not None]
        for op in vec:
            t1 = time.time()
            keys, seen = [], set()
            for B in range(1, mns + 1):
                for c in range(lo, hi + 1, max(1, args.ctx_stride)):
                    g = geo([[q, c]] * B)
                    k = op.key(g)
                    if k is not None and k not in seen and (op.name, k) not in sm._op_cache:
                        seen.add(k)
                        keys.append(k)
            for c0 in range(0, len(keys), 4096):
                sm._op_price_many(op, keys[c0:c0 + 4096])
                if sm.disk.due():
                    sm.flush()
            done += len(keys)
            if args.detail:
                print(f"  {op.name:40s} {len(keys):6d} keys {time.time() - t1:7.1f}s", file=sys.stderr, flush=True)
    sm.flush()
    print(f"stepmodel --prime: {sm.graph.name} {len(counted)}/{len(sm.ops)} count-keyed ops, {done} prices added "
          f"({n0} were cached), {time.time() - t0:.0f}s", file=sys.stderr)
    return 0


# ============================================================================ selftest
def selftest(args):
    args.recipe = args.recipe or "vllm-0.35.0"
    rec = load_recipe(args.recipe)
    ok = True
    for model, serve_cfg in rec.SELFTEST_MODELS.items():
        try:
            sm = StepModel(model, serve_cfg, recipe=args.recipe, theta=args.theta)
        except SystemExit as e:
            print(f"{model}: REFUSED {e}")
            continue
        sm.check = True
        k = sm.cfg.get("spec_k", 0)
        q = 1 + k
        batches = {
            "decode_b1_ctx1k": [[q, 1024]],
            "decode_b32_ctx8k": [[q, 8192]] * 32,
            "decode_b128_ctx9k": [[q, 8192 + 512]] * 128,
            "prefill_8k": [[8192, 0]],
            "chunk_2k_on_6k": [[2048, 6144]],
            "mixed_127dec_1chunk": [[q, 8800]] * 127 + [[max(1, sm.cfg["max_num_batched_tokens"] - 127 * q), 0]],
        }
        print(f"== {model}  ({sm.cfg['summary']})")
        for nm, b in batches.items():
            try:
                t, info = sm.step(b, detail=True)
                st = {s: f"G{p['G'] * 1e3:.2f}/H{p['H'] * 1e3:.2f}" for s, p in info["parts"].items()}
                gu = sum(v[0] for p in info["parts"].values() for v in p["ops"].values() if v[2] > 0.5)
                gt = sum(p["G"] for p in info["parts"].values())
                print(f"  {nm:22s} {t * 1e3:9.3f} ms  {st}  host={ {k_: round(v * 1e3, 3) for k_, v in info['host'].items()} }"
                      f"  guessed-GPU {gu / max(gt, 1e-12):.0%}  [{info.get('mode', '')}]")
            except AssertionError as e:
                ok = False
                print(f"  {nm:22s} FAIL {e}")
    print("selftest:", "PASS" if ok else "FAIL")
    return 0 if ok else 1


def main():
    ap = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    ap.add_argument("--theta", default=None, help="theta JSON (default: newest breadth-h200_sxm-*.json waves)")
    ap.add_argument("--recipe", default=None, help="recipe name (default: from the init version under --serve, else vllm-0.35.0)")
    ap.add_argument("--model")
    ap.add_argument("--tp", type=int)
    ap.add_argument("--ep", type=int, default=None)
    ap.add_argument("--spec-k", dest="spec_k", type=int, default=None)
    ap.add_argument("--acceptance", type=float, default=None,
                    help="draft acceptance rate (recorded; the step price does not depend on it, see recipe)")
    ap.add_argument("--batch", help='JSON [[new, ctx], ...]')
    ap.add_argument("--serve", action="store_true")
    ap.add_argument("--selftest", action="store_true")
    ap.add_argument("--detail", action="store_true")
    ap.add_argument("--no-cache", dest="no_cache", action="store_true", help="no persistent op-price cache under --serve")
    ap.add_argument("--prime", default=None, help="hook init line (JSON): precompute its count-keyed op prices into the cache")
    ap.add_argument("--ctx", default=None, help="--prime: decode context range lo:hi (tokens, e.g. ISL:ISL+OSL) for "
                    "context-keyed ops with a vectorised lowering (FA3 decode)")
    ap.add_argument("--ctx-stride", dest="ctx_stride", type=int, default=1)
    ap.add_argument("--eager-stride", dest="eager_stride", type=int, default=1,
                    help="--prime: token-count stride above the CUDA-graph capture ceiling (default 1 = every count)")
    a = ap.parse_args()
    if a.serve:
        return serve(a)
    if a.prime:
        return prime(a)
    if a.selftest:
        return selftest(a)
    a.recipe = a.recipe or "vllm-0.35.0"
    rec = load_recipe(a.recipe)
    cfg = dict(rec.SELFTEST_MODELS.get(a.model, {}))
    if a.tp:
        cfg["tp"] = a.tp
    for k in ("ep", "spec_k", "acceptance"):
        if getattr(a, k) is not None:
            cfg[k] = getattr(a, k)
    sm = StepModel(a.model, cfg, recipe=a.recipe, theta=a.theta)
    t, info = sm.step(json.loads(a.batch), detail=True)
    print(json.dumps({"t": t}))
    if a.detail:
        for s, p in info["parts"].items():
            print(f"[{s}] G={p['G'] * 1e3:.3f} ms H={p['H'] * 1e3:.3f} ms launches={p['launches']:.0f}")
            for o, (g, h, gs) in sorted(p["ops"].items(), key=lambda kv: -kv[1][0]):
                print(f"   {o:40s} G={g * 1e3:8.3f} H={h * 1e3:7.3f} guessed={gs:.2f}")
        print("host:", {k: round(v * 1e3, 4) for k, v in info["host"].items()}, "mode:", info.get("mode"))
        print("cfg:", json.dumps(sm.cfg["summary"]))


if __name__ == "__main__":
    sys.exit(main())
