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
    _INSTALLED = True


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
    return pd.DataFrame(out, copy=False)


def _num(L, c):
    return L[c].to_numpy(float)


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
    # groups (row, alt)
    ra, ra_inv = np.unique(np.stack([row, alt], 1), axis=0, return_inverse=True)
    ra_inv = ra_inv.reshape(-1)
    nra = len(ra)
    Hs = np.zeros(nra)
    np.add.at(Hs, ra_inv, h)
    Ns = np.zeros(nra, np.int64)
    np.add.at(Ns, ra_inv, 1)
    # streams within (row, alt)
    rs, rs_inv = np.unique(np.stack([ra_inv, st], 1), axis=0, return_inverse=True)
    rs_inv = rs_inv.reshape(-1)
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
        for _, _, kb, vb in self.pending:
            if kb in blobs:
                out[blobs[kb]] = pickle.loads(vb)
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
        self.pending.append((self.scope, k[0], pickle.dumps(k, 4), pickle.dumps(v, 4)))

    def flush(self):
        if not self.pending:
            return
        try:
            self.db.execute("BEGIN IMMEDIATE")
            self.db.executemany("INSERT OR IGNORE INTO op2 VALUES (?, ?, ?, ?)", self.pending)
            self.db.execute("COMMIT")
            self.pending = []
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
