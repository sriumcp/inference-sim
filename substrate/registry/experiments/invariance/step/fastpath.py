"""Speed-ups for stepmodel that do not change a single price (verified by step/verify_fastpath.py).

1. common.chip memoised (lower_gemm re-read the hardware YAML on every GEMM lowering).
2. launch.frame replaced by an equivalent that fills `units` / `l2_bytes` before the DataFrame is built
   (identical columns, dtypes and values; pandas.testing.assert_frame_equal in the verifier).
3. price_rows: the per-op pricing of stepmodel.price_launches (min over alts of G + H, streams > 0 concurrent
   with stream 0) evaluated with numpy group sums for many rows at once, so an op lowered for many keys in one
   vectorised call is priced in one launch_time evaluation.
4. OpCache: a persistent op-price cache (sqlite, shared by concurrent servers) keyed by everything a price
   depends on: the source of stepmodel, the recipes and every lowering module, the theta file's bytes, the
   model's catalog graph and the resolved config. A key's price is a pure function of those, so a hit returns
   the bytes the lowering would have produced.
5. LowerCache: a persistent cache of lowered launches (~/.cache/blis-invariance/lowercache-ir), theta-free for
   every key whose lowering read no theta (THETA_READS), so a refit re-prices from it instead of re-lowering.
6. fast_frame builds one 2-D block per dtype; lower_comm_misc._B.frame skips its DataFrame of row dicts;
   price_rows groups on one integer key; OpCache looks pending writes up by key (same values, less pandas).
"""
from __future__ import annotations

import functools
import hashlib
import json
import os
import pickle
import sqlite3
import sys

import numpy as np
import pandas as pd
import torch

import launch

_INSTALLED = False


def install():
    global _INSTALLED
    if _INSTALLED:
        return
    import common
    memo = functools.lru_cache(maxsize=None)(common.chip)
    common.chip = memo
    import lower_gemm
    lower_gemm._chip = memo
    launch.frame = fast_frame
    import lower_comm_misc
    lower_comm_misc._B.frame = _b_frame
    _INSTALLED = True


def _b_frame(self):
    """lower_comm_misc._B.frame without the intermediate DataFrame of row dicts: per launch field, the values the
    rows give, as pd.DataFrame(rows)[c].astype(float).fillna(default) (numeric) or .fillna(default).astype(object)
    (text) give them (None and NaN -> the default; units / l2_bytes keep NaN for launch.frame's fill)."""
    rows = self.rows
    if not rows:
        return launch.frame(np.zeros(0, dtype=np.int64))
    kw = {}
    for c, dflt in _COLS:
        if not any(c in r for r in rows):
            continue
        vals = [r.get(c) for r in rows]
        if isinstance(dflt, str):
            a = np.empty(len(vals), object)
            a[:] = [dflt if v is None or (isinstance(v, float) and v != v) else v for v in vals]
        else:
            a = np.array([np.nan if v is None else float(v) for v in vals], dtype=np.float64)
            if c not in ("units", "l2_bytes"):
                a[np.isnan(a)] = dflt
        kw[c] = a
    f = launch.frame(np.array([r["row"] for r in rows], dtype=np.int64), **kw)
    for c in ("alt", "persistent", "graph", "guessed"):
        f[c] = f[c].astype(np.int64)
    return f


_COLS = list(launch.COLS.items())


def fast_frame(row, **kw):
    """launch.frame with the two NaN fills done on arrays before the DataFrame is built."""
    row = np.asarray(row)
    n = len(row)
    out = {"row": row.astype(np.int64)}
    for c, d in _COLS:
        v = kw.pop(c, d)
        out[c] = np.broadcast_to(np.asarray(v), (n,)).copy() if not isinstance(v, str) else np.full(n, v, object)
    if kw:
        raise KeyError(f"unknown launch fields {sorted(kw)}")
    u = out["units"]
    out["units"] = np.where(np.isnan(u.astype(float)), out["grid"], u)
    l2 = out["l2_bytes"]
    out["l2_bytes"] = np.where(np.isnan(l2.astype(float)), out["hbm_bytes"], l2)
    f = _blocked_frame(out, n)
    return f if f is not None else pd.DataFrame(out, copy=False)


def _blocked_frame(cols, n):
    """pd.DataFrame(cols, copy=False) built as one 2-D block per dtype (the columns, their order, dtypes and
    values are the same; only pandas' internal block layout differs), so building it and concatenating it
    later cost a few blocks instead of one per column. None (caller falls back) for any column that is not a
    1-D bool/int/uint/float/object array of length n."""
    try:
        from pandas.core.internals import BlockManager
        from pandas.core.internals.api import make_block
    except ImportError:
        return None
    groups = {}
    for i, (c, a) in enumerate(cols.items()):
        if a.ndim != 1 or len(a) != n or a.dtype.kind not in "biufO":
            return None
        groups.setdefault(a.dtype, []).append(i)
    names = list(cols)
    arrs = list(cols.values())
    blocks = [make_block(np.stack([arrs[i] for i in ix]), placement=ix) for dt, ix in groups.items()]
    mgr = BlockManager(blocks, [pd.Index(names), pd.RangeIndex(n)])
    return pd.DataFrame._from_mgr(mgr, axes=mgr.axes)


def _num(L, c):
    return L[c].to_numpy(float)


def _pairs(a, b):
    """np.unique(np.stack([a, b], 1), axis=0, return_inverse=True) for integer a, b: the pairs as one int64 key
    a' * span + b' (same lexicographic order, same groups), so the sort is a 1-D integer sort."""
    a0, b0 = int(a.min()), int(b.min())
    span = int(b.max()) - b0 + 1
    u, inv = np.unique((a - a0) * span + (b - b0), return_inverse=True)
    return np.stack([u // span + a0, u % span + b0], 1), inv.reshape(-1)


def price_rows(L, theta, nrows, e_host, e_py):
    """-> (G, H, n) arrays of length nrows; row r's values equal stepmodel.price_launches(L[L.row == r])."""
    G = np.zeros(nrows)
    H = np.zeros(nrows)
    N = np.zeros(nrows, np.int64)
    if L is None or not len(L):
        return G, H, N
    T = launch.tensors(L)
    t = launch.launch_time(theta, T, launch.Chip(), "waves").numpy()
    h = (1 - _num(L, "graph")) * e_host + _num(L, "host_ops") * e_py
    row = L["row"].to_numpy(np.int64)
    alt = L["alt"].to_numpy(np.int64)
    st = L["stream"].to_numpy(np.int64)
    d = t - h
    # groups (row, alt), sorted by (row, alt) (_pairs: np.unique(axis=0) of the pairs, on one integer key)
    ra, ra_inv = _pairs(row, alt)
    nra = len(ra)
    Hs = np.zeros(nra)
    np.add.at(Hs, ra_inv, h)
    Ns = np.zeros(nra, np.int64)
    np.add.at(Ns, ra_inv, 1)
    # streams within (row, alt)
    rs, rs_inv = _pairs(ra_inv, st)
    Ss = np.zeros(len(rs))
    np.add.at(Ss, rs_inv, d)
    g0 = np.zeros(nra)
    side = np.zeros(nra)
    is0 = rs[:, 1] == 0
    g0[rs[is0, 0]] = Ss[is0]
    if (~is0).any():
        np.maximum.at(side, rs[~is0, 0], Ss[~is0])
    Gs = np.maximum(g0, side)
    tot = Gs + Hs
    # per row: the first alt (ascending) with the least G + H, as price_launches' strict '<' scan picks
    best = np.full(nrows, np.inf)
    pick = np.full(nrows, -1, np.int64)
    for j in range(nra):                      # groups are sorted by (row, alt)
        r = ra[j, 0]
        if tot[j] < best[r]:
            best[r] = tot[j]
            pick[r] = j
    ok = pick >= 0
    G[ok] = Gs[pick[ok]]
    H[ok] = Hs[pick[ok]]
    N[ok] = Ns[pick[ok]]
    return G, H, N


# ------------------------------------------------------------------------------------------ persistent cache
def _src_digest(paths):
    h = hashlib.sha256()
    for p in sorted(set(paths)):
        try:
            with open(p, "rb") as f:
                h.update(p.encode() + b"\0" + f.read())
        except OSError:
            h.update(p.encode() + b"\0missing")
    return h.hexdigest()


def code_digest(exp_dir):
    """Every source a price can depend on: the experiment's Python modules loaded in this process (stepmodel,
    the recipe and its plugins, the lowerings and what they import; unrelated files edited elsewhere in the
    experiment do not move the scope), every recipe file, and the data the lowerings read (lowering/ YAML and
    descriptors)."""
    import glob
    root = os.path.realpath(exp_dir)
    paths = []
    for m in list(sys.modules.values()):
        f = getattr(m, "__file__", None)
        if f and os.path.realpath(f).startswith(root + os.sep):
            paths.append(os.path.realpath(f))
    for pat in ("step/recipes/*.py", "lowering/*.yaml", "lowering/descriptors/**/*"):
        paths += [os.path.realpath(p) for p in glob.glob(os.path.join(exp_dir, pat), recursive=True) if os.path.isfile(p)]
    # loaded third-party-free data the lowerings read at run time (tuned MoE configs cache)
    mc = os.path.expanduser("~/.cache/blis-invariance/moe_triton_configs.json")
    if os.path.exists(mc):
        paths.append(mc)
    return _src_digest(paths)


class OpCache:
    """sqlite op-price cache: (scope, op name, key) -> (G, H, n, guessed share)."""

    def __init__(self, path, scope):
        self.path = path
        self.scope = scope
        os.makedirs(os.path.dirname(path), exist_ok=True)
        self.db = sqlite3.connect(path, timeout=60, isolation_level=None)
        self.db.execute("PRAGMA journal_mode=WAL")
        self.db.execute("CREATE TABLE IF NOT EXISTS op2 (scope TEXT, name TEXT, k BLOB, v BLOB, PRIMARY KEY (scope, k))")
        self.db.execute("CREATE INDEX IF NOT EXISTS op2_name ON op2 (scope, name)")
        self.pending = []
        self._pend = {}          # key blob -> value blob of pending (get_many looks them up without a scan)
        self.last = 0.0

    def due(self):
        """Flush at most every 20 s (or 20k pending), so a server's cache survives a killed run."""
        import time
        return len(self.pending) >= 20000 or (self.pending and time.time() - self.last > 20)

    def get_many(self, ks):
        """{k: v} for the keys of ks the cache holds (one query per 500 keys), pending writes included."""
        out = {}
        if not ks:
            return out
        blobs = {pickle.dumps(k, 4): k for k in ks}
        for kb, k in blobs.items():
            vb = self._pend.get(kb)
            if vb is not None:
                out[k] = pickle.loads(vb)
        bl = list(blobs)
        for c0 in range(0, len(bl), 500):
            chunk = bl[c0:c0 + 500]
            q = "SELECT k, v FROM op2 WHERE scope = ? AND k IN (%s)" % ",".join("?" * len(chunk))
            for kb, vb in self.db.execute(q, [self.scope] + chunk):
                out[blobs[kb]] = pickle.loads(vb)
        return out

    def count(self):
        return self.db.execute("SELECT COUNT(*) FROM op2 WHERE scope = ?", (self.scope,)).fetchone()[0]

    def load_op(self, name):
        """Every cached price of one op (pending writes included): {(name, key): v}."""
        out = {pickle.loads(kb): pickle.loads(vb) for kb, vb in
               self.db.execute("SELECT k, v FROM op2 WHERE scope = ? AND name = ?", (self.scope, name))}
        for _, nm, kb, vb in self.pending:
            if nm == name:
                out[pickle.loads(kb)] = pickle.loads(vb)
        return out

    def put(self, k, v):
        kb, vb = pickle.dumps(k, 4), pickle.dumps(v, 4)
        self.pending.append((self.scope, k[0], kb, vb))
        self._pend.setdefault(kb, vb)

    def flush(self):
        if not self.pending:
            return
        try:
            self.db.execute("BEGIN IMMEDIATE")
            self.db.executemany("INSERT OR IGNORE INTO op2 VALUES (?, ?, ?, ?)", self.pending)
            self.db.execute("COMMIT")
            self.pending = []
            self._pend = {}
            import time
            self.last = time.time()
        except sqlite3.OperationalError as e:       # busy: keep them for the next flush
            try:
                self.db.execute("ROLLBACK")
            except sqlite3.OperationalError:
                pass
            print(f"stepmodel: op cache busy ({e}); retrying later", file=sys.stderr)


def scope_of(code, theta_path, graph_dir, cfg):
    h = hashlib.sha256()
    h.update(code.encode())
    with open(theta_path, "rb") as f:
        h.update(f.read())
    for fn in ("graph.yaml", "config.json"):
        p = os.path.join(graph_dir, fn)
        if os.path.exists(p):
            with open(p, "rb") as f:
                h.update(f.read())
    h.update(json.dumps(cfg, sort_keys=True, default=str).encode())
    return h.hexdigest()


# ------------------------------------------------------------------------------------------ MoE
# PRIME["T"]: during --prime, the token counts about to be asked for; a MoE/GEMM miss lowers all of them in
# one multi-row call (lower_moe_table and lower_gemm lower rows independently: verify_fastpath.py).
PRIME = {"T": None}
_MOE_FRAMES = {}
_MOE_CHUNK = 128


def install_moe(LM):
    """Wrap lower_moe_table (one-row calls, as every recipe makes them) with a frame cache keyed by the row."""
    if getattr(LM, "_fast_moe", False):
        return
    orig = LM.lower_moe_table
    cols = None

    def lower_moe_table(df):
        nonlocal cols
        if len(df) != 1:
            return orig(df)
        df = df.reset_index(drop=True)
        cols = list(df.columns)
        key = tuple(df.iloc[0].tolist())
        hit = _MOE_FRAMES.get(key)
        if hit is None:
            ti = cols.index("num_tokens")
            want = [int(df["num_tokens"].iloc[0])]
            for t in PRIME["T"] or []:
                k2 = key[:ti] + (int(t),) + key[ti + 1:]
                if int(t) != want[0] and k2 not in _MOE_FRAMES:
                    want.append(int(t))
            for c0 in range(0, len(want), _MOE_CHUNK):
                Ts = want[c0:c0 + _MOE_CHUNK]
                big = df.loc[np.zeros(len(Ts), np.int64)].reset_index(drop=True)
                big["num_tokens"] = np.asarray(Ts, dtype=df["num_tokens"].dtype)
                L = orig(big)
                rows = L["row"].to_numpy(np.int64)
                for i, t in enumerate(Ts):
                    f = L[rows == i].reset_index(drop=True)
                    f["row"] = 0
                    _MOE_FRAMES[key[:ti] + (t,) + key[ti + 1:]] = f
            hit = _MOE_FRAMES[key]
        return hit.copy()

    LM.lower_moe_table = lower_moe_table
    LM._fast_moe = True


# MoE routing draws (compose._uniform_random's definition: per-token top-k of distinct experts drawn uniformly,
# the busiest EP rank priced, EPLB off, mean over 5 draws). DRAWS_PREFIX (default, ITERATIONS.md "prefix-consistent
# MoE draws"): draw d of geometry (E, topk, ep) is ONE seeded Tmax x E matrix and token count T reads its first T
# rows, so every T still gets an unbiased 5-draw estimate (now correlated across T) and the whole table over T costs
# O(Tmax E). DRAWS_PER_T: compose.py's per-T seeding (an independent seed per (T, E, topk, ep)).
DRAWS_PREFIX = "prefix-v1"
DRAWS_PER_T = "per-T"
DRAWS = os.environ.get("STEPMODEL_MOE_DRAWS", DRAWS_PREFIX)
if DRAWS not in (DRAWS_PREFIX, DRAWS_PER_T):
    raise SystemExit(f"STEPMODEL_MOE_DRAWS={DRAWS}: one of {DRAWS_PREFIX}, {DRAWS_PER_T}")


def prefix_uniform_random(Tmax, E_, topk, ep, draws=5, chunk=4096):
    """[None] + [stats(T) for T = 1..Tmax]: compose._uniform_random's statistics (same keys, same _stats) with
    prefix-consistent draws. Seed of draw d: crc32(repr((E, topk, ep, d, "urand-prefix"))); the matrix is generated
    row-chunk by row-chunk (numpy's stream is the same as one call), argpartition row-wise as compose does."""
    import zlib
    import lower_moe as LM
    El = E_ // ep
    per = []
    for d in range(draws):
        rng = np.random.default_rng(zlib.crc32(repr((E_, topk, ep, d, "urand-prefix")).encode()))
        cnt = np.zeros(E_, np.int64)
        anyr = np.zeros(ep, np.int64)
        rows = [None]
        done = 0
        while done < Tmax:
            n = min(chunk, Tmax - done)
            sel = np.argpartition(rng.random((n, E_), dtype=np.float32), topk, axis=1)[:, :topk]
            oh = np.zeros((n, E_), np.int64)
            np.add.at(oh, (np.repeat(np.arange(n), topk), sel.ravel()), 1)
            C = cnt[None, :] + np.cumsum(oh, axis=0)                    # counts after each of the n tokens
            hit = np.zeros((n, ep), np.int64)
            rk = sel // El
            for j in range(topk):
                hit[np.arange(n), rk[:, j]] = 1
            A = anyr[None, :] + np.cumsum(hit, axis=0)                  # tokens touching each rank so far
            R = C.reshape(n, ep, El).sum(2)
            r = R.argmax(1)
            for i in range(n):
                cl = C[i, r[i] * El:(r[i] + 1) * El]
                tok0 = int(A[i, r[i]])
                a = LM._stats(cl, tok0, topk)
                c = LM._stats(cl, tok0, topk, clamp_extra=int(tok0 * topk - cl.sum()))
                rows.append((a, c))
            cnt = C[-1].copy()
            anyr = A[-1].copy()
            done += n
        per.append(rows)
    out = [None]
    for T in range(1, Tmax + 1):
        acc_s = [per[d][T][0] for d in range(draws)]
        acc_c = [per[d][T][1] for d in range(draws)]
        o = {k: float(np.mean([a[k] for a in acc_s])) for k in acc_s[0]}
        o.update({k + "_c": float(np.mean([a[k] for a in acc_c])) for k in acc_c[0]})
        out.append(o)
    return out


class StatsMemo:
    """Persistent memo of compose._uniform_random(T, E, topk, ep): a pure function of its arguments and of the
    sources of compose.py / lower_moe.py and numpy's generator (scope), shared by every model and cell."""

    def __init__(self, path, exp_dir):
        import compose
        self.compose = compose
        src = [os.path.join(exp_dir, "step", "compose.py"), os.path.join(exp_dir, "breadth", "lower_moe.py")]
        self.scope = _src_digest(src) + ":" + np.__version__
        os.makedirs(os.path.dirname(path), exist_ok=True)
        self.db = sqlite3.connect(path, timeout=60, isolation_level=None)
        self.db.execute("PRAGMA journal_mode=WAL")
        self.db.execute("CREATE TABLE IF NOT EXISTS moestats (scope TEXT, k BLOB, v BLOB, PRIMARY KEY (scope, k))")
        self.mem = {pickle.loads(k): pickle.loads(v) for k, v in
                    self.db.execute("SELECT k, v FROM moestats WHERE scope = ?", (self.scope,))}
        self.pending = []
        inner = compose._uniform_random.__wrapped__ if hasattr(compose._uniform_random, "__wrapped__") else compose._uniform_random
        memo = self

        if DRAWS == DRAWS_PREFIX:
            self.scope += ":" + DRAWS_PREFIX
            self.tables = {}

            @functools.lru_cache(maxsize=None)
            def _uniform_random(T, E_, topk, ep, draws=5):
                g = (E_, topk, ep, draws)
                tab = memo.tables.get(g)
                if tab is None or len(tab) <= T:
                    tab = memo._prefix_table(g, T)
                return tab[T]
        else:
            @functools.lru_cache(maxsize=None)
            def _uniform_random(T, E_, topk, ep, draws=5):
                k = (T, E_, topk, ep, draws)
                v = memo.mem.get(k)
                if v is None:
                    v = inner(T, E_, topk, ep, draws)
                    memo.mem[k] = v
                    memo.pending.append((memo.scope, pickle.dumps(k, 4), pickle.dumps(v, 4)))
                return v
        compose._uniform_random = _uniform_random

    def _prefix_table(self, g, T):
        """[None, stats(1), ..., stats(Tmax)] for one expert geometry (prefix_uniform_random), from the store or
        computed (Tmax = the next power of two >= max(T, 8192); a longer table has the same prefix)."""
        Tmax = 1 << max(13, int(T).bit_length())
        k = ("prefix", g)
        v = self.mem.get(k)
        if v is None or len(v) <= T:
            v = prefix_uniform_random(Tmax, *g)
            self.mem[k] = v
            self.pending.append((self.scope, pickle.dumps(k, 4), pickle.dumps(v, 4)))
            self.flush()
        self.tables[g] = v
        return v

    def flush(self):
        if not self.pending:
            return
        try:
            self.db.execute("BEGIN IMMEDIATE")
            self.db.executemany("INSERT OR IGNORE INTO moestats VALUES (?, ?, ?)", self.pending)
            self.db.execute("COMMIT")
            self.pending = []
        except sqlite3.OperationalError:
            try:
                self.db.execute("ROLLBACK")
            except sqlite3.OperationalError:
                pass


# ------------------------------------------------------------------------------------------ lowering cache
# THETA_READS[0]: stepmodel.price_launches calls so far. A lowering that resolves a runtime choice at the theta
# (recipe _cat's cheapest cuBLAS alt, _arch_deepseek_v4's bf16 GEMM) prices through it, so a lowering that leaves
# the count unchanged did not read the theta and its launches are the same at every theta.
THETA_READS = [0]
LOWERCACHE_FORMAT = 1
_LC_INT = ("alt", "stream")


def lowering_digest(exp_dir):
    """Every source a lowering can depend on, by path relative to the experiment dir (a frozen copy of the same
    code has the same digest): the import closure (inv/lowercache.py) of the experiment modules loaded in this
    process (the entry script excepted, also under cProfile: it lowers nothing) and of every recipe, their data dependencies, and the
    lowering data (lowering/ YAML and descriptors)."""
    import glob
    import lowercache
    root = os.path.realpath(exp_dir)
    main = {os.path.realpath(f) for f in (getattr(sys.modules.get("__main__"), "__file__", None), sys.argv[0]) if f}
    paths = set()
    for m in list(sys.modules.values()):
        f = getattr(m, "__file__", None)
        if f and f.endswith(".py"):
            f = os.path.realpath(f)
            if f.startswith(root + os.sep) and f not in main:
                paths.add(f)
    paths |= {os.path.realpath(p) for p in glob.glob(os.path.join(exp_dir, "step", "recipes", "*.py"))}
    if os.environ.get("STEPMODEL_SCOPE_DEBUG"):
        print("LOWERING SOURCES", sorted(os.path.relpath(p, root) for p in paths), file=sys.stderr)
    h = hashlib.sha256(lowercache.sources_digest(sorted(paths), exp_dir).encode())
    for pat in ("lowering/*.yaml", "lowering/descriptors/**/*"):
        for p in sorted(glob.glob(os.path.join(exp_dir, pat), recursive=True)):
            if os.path.isfile(p):
                with open(p, "rb") as f:
                    h.update(os.path.relpath(p, exp_dir).encode() + b"\0" + f.read() + b"\0")
    return h.hexdigest()


class LowerCache:
    """Persistent cache of lowered launches: (scope, op name, key) -> the numeric launch fields pricing reads
    (launch.NUM as float64, alt and stream as int64), in the lowering's launch order. Two scopes: `free` (code,
    graph, resolved config, recipe, MoE draws, library versions) for a key whose lowering read no theta, and
    `theta` (free + the theta file's bytes) for one that did (THETA_READS). A theta-only change therefore
    re-lowers only the keys that resolved a choice at the theta and re-prices the rest from the cache.
    Entries are blocks (one per lowering call), zlib-compressed pickles written to a temporary name and renamed
    into <root>/<scope>/<op>/, so concurrent writers never expose a partial block."""

    def __init__(self, root, free, theta):
        self.root, self.free, self.theta = root, free, theta
        self.num = [c for c in launch.NUM if c not in _LC_INT]
        self.blocks = []
        self.idx = {}          # op name -> {key: (block, start, stop)}
        self.stats = {"hit": 0, "lowered": 0, "theta_keys": 0}

    def _dir(self, scope, name):
        return os.path.join(self.root, scope[:40], hashlib.sha256(name.encode()).hexdigest()[:24])

    def _register(self, name, blk):
        b = len(self.blocks)
        self.blocks.append(blk)
        d = self.idx[name]
        c = blk["cuts"]
        for i, k in enumerate(blk["keys"]):
            d.setdefault(k, (b, int(c[i]), int(c[i + 1])))

    def index(self, name):
        d = self.idx.get(name)
        if d is None:
            import glob
            import zlib
            self.idx[name] = d = {}
            for scope in (self.free, self.theta):
                for p in sorted(glob.glob(os.path.join(self._dir(scope, name), "*.blk"))):
                    try:
                        with open(p, "rb") as f:
                            blk = pickle.loads(zlib.decompress(f.read()))
                    except Exception:      # an unreadable block is a miss, never an error
                        continue
                    if blk.get("format") == LOWERCACHE_FORMAT and blk.get("num_cols") == self.num:
                        self._register(name, blk)
        return d

    def missing(self, name, keys):
        d = self.index(name)
        return [k for k in keys if k not in d]

    def add(self, name, keys, L, used):
        """Store the launches of keys (L row i = keys[i]); used[i]: the lowering of keys[i] read the theta."""
        import uuid
        import zlib
        n = len(keys)
        if L is None or not len(L):
            num = np.zeros((0, len(self.num)))
            ints = np.zeros((0, len(_LC_INT)), np.int64)
            row = np.zeros(0, np.int64)
        else:
            row = L["row"].to_numpy(np.int64)
            order = np.argsort(row, kind="stable")      # each key's launches contiguous, in lowering order
            row = row[order]
            num = np.ascontiguousarray(L[self.num].to_numpy(float)[order])
            ints = np.ascontiguousarray(np.stack([L[c].to_numpy(np.int64) for c in _LC_INT], 1)[order])
        cuts = np.searchsorted(row, np.arange(n + 1))
        used = np.asarray(used, bool)
        self.stats["lowered"] += n
        self.stats["theta_keys"] += int(used.sum())
        for scope, sel in ((self.free, ~used), (self.theta, used)):
            J = np.nonzero(sel)[0]
            if not len(J):
                continue
            lens = cuts[J + 1] - cuts[J]
            take = np.repeat(cuts[J] - np.concatenate([[0], np.cumsum(lens)[:-1]]), lens) + np.arange(lens.sum())
            blk = dict(format=LOWERCACHE_FORMAT, num_cols=self.num, keys=[keys[j] for j in J],
                       cuts=np.concatenate([[0], np.cumsum(lens)]).astype(np.int64), num=num[take], ints=ints[take])
            self._register(name, blk)
            d = self._dir(scope, name)
            try:
                os.makedirs(d, exist_ok=True)
                p = os.path.join(d, uuid.uuid4().hex + ".blk")
                with open(p + ".tmp", "wb") as f:
                    f.write(zlib.compress(pickle.dumps(blk, 4), 1))
                os.replace(p + ".tmp", p)
            except OSError as e:          # a full or read-only disk costs speed, never a price
                print(f"stepmodel: lowering cache write failed ({e})", file=sys.stderr)

    def frame(self, name, keys):
        """The launches of keys (all held), row i = keys[i]: the numeric fields pricing reads."""
        d = self.idx[name]
        self.stats["hit"] += len(keys)
        by = {}
        for i, k in enumerate(keys):
            b, s, e = d[k]
            if e > s:
                by.setdefault(b, []).append((i, s, e))
        nums, ints, rows = [], [], []
        for b, lst in by.items():
            a = np.asarray(lst, np.int64)
            lens = a[:, 2] - a[:, 1]
            take = np.repeat(a[:, 1] - np.concatenate([[0], np.cumsum(lens)[:-1]]), lens) + np.arange(lens.sum())
            B = self.blocks[b]
            nums.append(B["num"][take])
            ints.append(B["ints"][take])
            rows.append(np.repeat(a[:, 0], lens))
        if nums:
            num, it, row = np.concatenate(nums), np.concatenate(ints), np.concatenate(rows)
        else:
            num, it, row = np.zeros((0, len(self.num))), np.zeros((0, len(_LC_INT)), np.int64), np.zeros(0, np.int64)
        out = {"row": row}
        for j, c in enumerate(self.num):
            out[c] = num[:, j]
        for j, c in enumerate(_LC_INT):
            out[c] = it[:, j]
        return pd.DataFrame(out, copy=False)


def lowercache_root():
    return os.environ.get("STEPMODEL_LOWERCACHE_DIR", os.path.expanduser("~/.cache/blis-invariance/lowercache-ir"))


def lowercache_scopes(exp_dir, recipe_name, theta_path, graph_dir, cfg):
    """(free, theta) scope digests of LowerCache."""
    h = hashlib.sha256()
    h.update(json.dumps([LOWERCACHE_FORMAT, lowering_digest(exp_dir), recipe_name, DRAWS, sys.version,
                         np.__version__, pd.__version__, torch.__version__, os.environ.get("STEPMODEL_SLOW", "")]).encode())
    for fn in ("graph.yaml", "config.json"):
        p = os.path.join(graph_dir, fn)
        if os.path.exists(p):
            with open(p, "rb") as f:
                h.update(fn.encode() + b"\0" + f.read())
    h.update(json.dumps(cfg, sort_keys=True, default=str).encode())
    free = h.hexdigest()
    with open(theta_path, "rb") as f:
        th = hashlib.sha256(f.read()).hexdigest()
    return free, hashlib.sha256((free + th).encode()).hexdigest()
