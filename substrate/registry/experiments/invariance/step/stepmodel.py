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

HERE = os.path.dirname(os.path.abspath(__file__))
EXP = os.path.dirname(HERE)
REPO = os.path.abspath(os.path.join(EXP, "..", "..", "..", ".."))
CATALOG = os.environ.get("BLIS_CATALOG", os.path.join(REPO, "substrate", "catalog"))
for p in (os.path.join(EXP, "breadth"), EXP, os.path.join(EXP, "lowering"), HERE):
    if p not in sys.path:
        sys.path.insert(0, p)

import launch  # noqa: E402
import torch  # noqa: E402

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
    """One op's launches (row = 0 for one key) -> (G seconds, H seconds, launches of the chosen alt).
    G: device time of the launch sequence excluding its host-issue share; H: host issue cost
    ((1 - graph) t_host + host_ops t_pyop), as step/compose.py:price splits it. Min over alts of
    the series sum (launch.row_time semantics); streams > 0 run concurrently with stream 0."""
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
        self._op_cache = {}      # (op name, key) -> (G, H, nlaunch, guessed share)
        self._step_cache = {}    # exact batch signature -> seconds
        self.check = False       # selftest: assert launch fields finite on every new lowering

    def _op_price(self, op, key):
        ck = (op.name, key)
        hit = self._op_cache.get(ck)
        if hit is None:
            L = op.lower(key)
            if self.check and L is not None and len(L):
                check_finite(L, op.name)
            G, H, n = price_launches(L, self.theta)
            gs = float(L["guessed"].astype(float).mean()) if L is not None and len(L) else 0.0
            hit = (G, H, n, gs)
            self._op_cache[ck] = hit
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
            print(f"stepmodel: serving {sm.graph.name} with {os.path.basename(sm.recipe.__file__)} "
                  f"theta {os.path.relpath(sm.theta_path, HERE)}; cfg {json.dumps(sm.cfg.get('summary', {}))}",
                  file=sys.stderr, flush=True)
            continue
        if sm is None:
            raise SystemExit("stepmodel --serve: batch before init")
        t = sm.step(msg["batch"])
        out.write(json.dumps({"t": t}) + "\n")
        out.flush()
        n += 1
        if n % 2000 == 0:
            print(f"stepmodel: {n} steps, {len(sm._step_cache)} unique, {len(sm._op_cache)} op shapes, "
                  f"{time.time() - t0:.0f}s", file=sys.stderr, flush=True)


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
    a = ap.parse_args()
    if a.serve:
        return serve(a)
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
