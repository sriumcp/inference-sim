"""Content-addressed cache of lowered launch frames (and other theta-independent frames).

A lowering is a pure function of (its source, the data files it reads, its input rows). The key of
an entry is the sha256 of:
  - every local .py module in the transitive import closure of the named modules (resolved with
    ast over the experiment's search path: breadth/, the experiment dir, lowering/, step/), by
    path relative to the experiment dir and content;
  - the data files those modules read outside their input rows (DATA_DEPS, by content);
  - the caller's extra parts (input-frame hash, sample spec, code of the caller's own functions).
A change to any of them is a different key: a theta-only rerun hits, a lowering change re-lowers
only the groups whose closure contains the changed file. Entries live OUTSIDE OneDrive, under
$BLIS_INV_CACHE/cache (default ~/.cache/blis-invariance/cache), as parquet files + meta.json,
written to a temporary directory and renamed into place (a crashed writer leaves no entry).
"""
from __future__ import annotations

import ast
import glob
import hashlib
import inspect
import json
import os
import shutil
import tempfile

import numpy as np
import pandas as pd

EXP = os.path.dirname(os.path.abspath(__file__))
CACHE = os.environ.get("BLIS_INV_CACHE", os.path.expanduser("~/.cache/blis-invariance"))
ROOT = os.path.join(CACHE, "cache")
SEARCH = [os.path.join(EXP, "breadth"), EXP, os.path.join(EXP, "lowering"), os.path.join(EXP, "step")]
REPO = os.path.abspath(os.path.join(EXP, "..", "..", "..", ".."))


def _roots(exp=None):
    """(exp, search path, repo) of an experiment dir: this file's, or a frozen copy's (loop.py)."""
    exp = os.path.abspath(exp or EXP)
    return exp, [os.path.join(exp, "breadth"), exp, os.path.join(exp, "lowering"), os.path.join(exp, "step")], \
        os.path.abspath(os.path.join(exp, "..", "..", "..", ".."))


def _where(path, exp):
    """A data file's name independent of where the tree is checked out or frozen."""
    _, _, repo = _roots(exp)
    for base, tag in ((repo, "repo:"), (CACHE, "cache:")):
        if os.path.abspath(path).startswith(base + os.sep):
            return tag + os.path.relpath(path, base)
    return path


def _data_deps(exp=None):
    EXP, _, REPO = _roots(exp)
    sparse_cfg = os.environ.get("AISIM_MODEL_CONFIGS", os.path.join(
        CACHE, "aisim-src/repo/python/aisimulate/src/aisimulate_core/model_configs"))
    return {
        "common.py": [os.path.join(REPO, "substrate/catalog/hardware", "*.yaml")],
        # lower_moe's moe_triton_configs.json / moe_case_shapes.json are NOT keys: they memoise files read
        # with `git show <tag>:<path>` at tags lower_moe.py names (immutable content, so the source pins them),
        # and every lowering process appends entries for other shapes, which changed every key that hashed them
        "breadth/lower_sparse.py": [os.path.join(sparse_cfg, "*_config.json")],
        "breadth/launch.py": [os.path.join(EXP, "breadth", "timing_protocols.json.gz")],   # harness_fill
        "breadth/lower_moe.py": [os.path.join(EXP, "lowering", "cubin_facts.yaml")],    # _jit_moe_facts
    }


def _resolve(name, search=None):
    """Local file of a dotted module name, or None (third-party / stdlib)."""
    parts = name.split(".")
    for base in search or SEARCH:
        p = os.path.join(base, *parts)
        if os.path.isfile(p + ".py"):
            return p + ".py"
        if os.path.isfile(os.path.join(p, "__init__.py")):
            return os.path.join(p, "__init__.py")
    return None


def closure(paths, exp=None):
    """Transitive local import closure of the given .py files (absolute paths, sorted), resolved in
    the experiment dir `exp` (default: this file's)."""
    search = _roots(exp)[1]
    seen, todo = set(), [os.path.abspath(p) for p in paths]
    while todo:
        f = todo.pop()
        if f in seen:
            continue
        seen.add(f)
        tree = ast.parse(open(f, "rb").read(), f)
        names = []
        for n in ast.walk(tree):
            if isinstance(n, ast.Import):
                names += [a.name for a in n.names]
            elif isinstance(n, ast.ImportFrom) and n.module and not n.level:
                names.append(n.module)
                names += [f"{n.module}.{a.name}" for a in n.names]
        for nm in names:
            for k in range(len(nm.split(".")), 0, -1):   # a package's __init__ and the module itself
                r = _resolve(".".join(nm.split(".")[:k]), search)
                if r and r not in seen:
                    todo.append(r)
    return sorted(seen)


def sources_digest(paths, exp=None):
    """sha256 over the import closure's sources and their data dependencies (paths relative to the
    experiment dir / repo / cache, so a frozen copy of the same code has the same digest)."""
    h = hashlib.sha256()
    exp = _roots(exp)[0]
    deps = _data_deps(exp)
    for f in closure(paths, exp):
        rel = os.path.relpath(f, exp)
        h.update(rel.encode() + b"\0" + open(f, "rb").read() + b"\0")
        for pat in deps.get(rel, []):
            for d in sorted(glob.glob(pat)) or [pat + " (absent)"]:
                h.update(_where(d, exp).encode() + b"\0" + (open(d, "rb").read() if os.path.exists(d) else b"") + b"\0")
    return h.hexdigest()


def _canon(o):
    """A repr independent of PYTHONHASHSEED: sets sorted, dicts by sorted key, recursively."""
    if isinstance(o, (set, frozenset)):
        return "{" + ", ".join(sorted(_canon(x) for x in o)) + "}"
    if isinstance(o, dict):
        return "{" + ", ".join(f"{_canon(k)}: {_canon(v)}" for k, v in sorted(o.items(), key=lambda kv: _canon(kv[0]))) + "}"
    if isinstance(o, (list, tuple)):
        return ("[" if isinstance(o, list) else "(") + ", ".join(_canon(x) for x in o) + ("]" if isinstance(o, list) else ")")
    return repr(o)


def code_digest(*objs):
    """sha256 of the source of functions/classes and the canonical repr of plain values (stable across
    processes: a set's repr order follows the per-process string hash seed)."""
    h = hashlib.sha256()
    for o in objs:
        h.update((inspect.getsource(o) if callable(o) else _canon(o)).encode() + b"\0")
    return h.hexdigest()


def frame_digest(df):
    """sha256 of a frame's content: column names, dtypes, index and values."""
    h = hashlib.sha256()
    h.update(repr([(str(c), str(t)) for c, t in df.dtypes.items()]).encode())
    h.update(pd.util.hash_pandas_object(df.index.to_frame(index=False), index=False).to_numpy().tobytes())
    for c in df.columns:
        s = df[c]
        try:
            v = pd.util.hash_pandas_object(s, index=False).to_numpy()
        except TypeError:   # unhashable cells (lists, dicts): their repr
            v = pd.util.hash_pandas_object(s.map(repr), index=False).to_numpy()
        h.update(str(c).encode() + b"\0" + v.tobytes())
    return h.hexdigest()


FORMAT = 1   # bump when the on-disk layout of an entry changes


def key(*parts):
    return hashlib.sha256(json.dumps([FORMAT, parts], sort_keys=True, default=str).encode()).hexdigest()[:32]


def _dir(ns, k):
    return os.path.join(ROOT, ns, k)


def get(ns, k):
    """(frames dict, meta) of an entry, or None."""
    d = _dir(ns, k)
    mp = os.path.join(d, "meta.json")
    if not os.path.exists(mp):
        return None
    meta = json.load(open(mp))
    frames = {n: pd.read_parquet(os.path.join(d, n + ".parquet")) for n in meta["frames"]}
    for n, attrs in meta.get("attrs", {}).items():
        z = np.load(os.path.join(d, n + ".attrs.npz"))
        frames[n].attrs.update({a: z[a] for a in attrs})
    return frames, meta.get("meta", {})


def put(ns, k, frames, meta=None):
    os.makedirs(os.path.join(ROOT, ns), exist_ok=True)
    tmp = tempfile.mkdtemp(prefix=".tmp-", dir=os.path.join(ROOT, ns))
    attrs = {}
    for n, f in frames.items():
        g = f.copy(deep=False)
        g.attrs = {}   # attrs go to their own npz (exact arrays), not the parquet metadata
        g.to_parquet(os.path.join(tmp, n + ".parquet"))
        if f.attrs:
            np.savez(os.path.join(tmp, n + ".attrs.npz"), **{a: np.asarray(v) for a, v in f.attrs.items()})
            attrs[n] = sorted(f.attrs)
    json.dump({"frames": list(frames), "attrs": attrs, "meta": meta or {}}, open(os.path.join(tmp, "meta.json"), "w"))
    d = _dir(ns, k)
    try:
        os.rename(tmp, d)
    except OSError:   # a concurrent writer got there first: same key, same content
        shutil.rmtree(tmp, ignore_errors=True)
