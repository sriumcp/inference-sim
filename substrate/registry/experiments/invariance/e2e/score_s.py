#!/usr/bin/env python3
"""Score the SGLang nightly and weekly part of the third blind test (PREREG4.md, amendment YY).

usage: python -I score_s.py FREEZE.json DIR CI.tar.gz OUT.csv
DIR holds the four frozen files; a file whose hash is not in FREEZE.json is refused. CI.tar.gz holds SGLang's own result files.
A setup's measured value is the median over the commits it covers. OUT.csv holds relative errors only.
last_ttft: when the last request of the batch gets its first token. tpot: from there to the end, over 511 tokens. latency: the batch.
"""
import collections, csv, hashlib, io, json, os, re, statistics as st, sys, tarfile, zipfile
import numpy as np, yaml
freeze, D, tar, out = sys.argv[1:]; F = json.load(open(freeze)); K = ("last_ttft", "tpot", "latency")
def frozen(n):
    b = open(os.path.join(D, n), "rb").read()
    if F["files"][n] != hashlib.sha256(b).hexdigest(): sys.exit(n + " is not the frozen file")
    return b.decode()
C = {c["id"]: c for c in yaml.load(frozen("cells_s.yaml"), yaml.CSafeLoader)}; SIMS = ("tripod", "blis", "aisimulate")
P = {s: {z["id"]: z["sim"]["metrics"] for z in map(json.loads, frozen(f"s-{s}.jsonl").splitlines()) if z["sim"].get("metrics")} for s in SIMS}
vec = lambda ttft, lat, osl: (ttft, (lat - ttft) / (osl - 1), lat)
M = collections.defaultdict(list); T = tarfile.open(tar)   # (kind, run, file, gpu, model, variant, batch, isl) -> values
for m in T:
    p = m.name.split("/")
    if m.name.endswith("a.zip"):
        z = zipfile.ZipFile(io.BytesIO(T.extractfile(m).read()))
        for n in z.namelist():
            if n.endswith(".json"):
                for r in json.loads(z.read(n)).get("results", []):
                    for b in r["benchmarks"]:
                        M["nightly", p[-3], p[-2], r["gpu_config"], r["model"], r["variant"], b["batch_size"], b["input_len"]].append(vec(b["ttft_ms"] / 1e3, b["latency_ms"] / 1e3, b["output_len"]))
    elif m.name.endswith(".log") and "sglang-weekly" in m.name:
        head = None
        for l in T.extractfile(m).read().decode(errors="replace").split("\n"):
            c = re.sub(r"\x1b\[[0-9;]*m", "", l.split("Z ", 1)[-1].rstrip()); h = re.match(r"### (\S+) (?:\((.*?)\) )?\[([\w-]+)\]", c)
            if h: head = h.groups(); continue
            if c.startswith("## "): head = None
            v = [x.strip() for x in c.strip("|").split("|")] if head and re.match(r"\| \d+ \| \d+ \|", c) else None
            if v:
                bs, isl, lat = int(v[0]), int(v[1]), float(v[2]); k = ("weekly", p[-2], p[-1][4:-4], head[2], head[0], head[1], bs, isl)
                if not M[k]: M[k].append(vec(bs * isl / float(v[3]), lat, 512))   # the log prints each table twice
R = []; lost = []
for i, c in C.items():
    me = c["measured"]; kind = me["source"].split("-")[1]; v = []
    for r in me["rows"]:
        for (k, run, f, gpu, mod, var, bs, isl), x in M.items():
            if (k, run, f, mod, var, bs, isl) == (kind, str(r["run"]), str(r["file"]), me["hf_model"], c["settings"]["variant"], c["batch_size"], c["isl"]) and gpu.endswith(c["hardware"]): v += x
    if not v: lost.append(i); continue
    t = [st.median(x) for x in zip(*v)]
    for s in SIMS:
        q = P[s].get(i)
        if q: R.append(dict(sim=s, id=i, source=kind, model=c["model"], hardware=c["hardware"], variant=c["settings"]["variant"], version=c["version"].split()[0], batch=c["batch_size"], runs=len(v), **{k: a / b - 1 for k, a, b in zip(K, vec(q["last_ttft_s"], q["latency_s"], c["osl"]), t)}))
print(len(C), "setups; not measured:", len(lost), lost[:5])
A = {s: {r["id"]: r for r in R if r["sim"] == s} for s in SIMS}; E = lambda s, ids: np.array([[A[s][i][k] for k in K] for i in ids]); med = lambda x: " ".join("%5.1f(%+4.0f)" % z for z in zip(100 * np.median(abs(x), 0), 100 * np.median(x, 0)))
for a, b in (("tripod", "blis"), ("tripod", "aisimulate")):
    ids = sorted(set(A[a]) & set(A[b])); X, Y = E(a, ids), E(b, ids); G = collections.defaultdict(list)
    for n, i in enumerate(ids): r = A[a][i]; G[r["model"], r["hardware"], r["variant"]].append(n)
    G = [np.array(g) for g in G.values()]; rng = np.random.default_rng(0); B = []
    for _ in range(4000): j = np.concatenate([G[t] for t in rng.integers(0, len(G), len(G))]); B.append(np.median(abs(X[j]), 0) - np.median(abs(Y[j]), 0))
    print(f"{a} v {b}: {len(ids)} setups, {len(G)} servers |", *K, "|", med(X), "|", med(Y), "| 95%", (100 * np.percentile(B, [2.5, 97.5], 0)).T.round(1).tolist())
    for by in ("model", "hardware", "batch", "variant"):
        for u in sorted({A[a][i][by] for i in ids}): n = [n for n, i in enumerate(ids) if A[a][i][by] == u]; print("   %-24s %4d  %s | %s" % (u, len(n), med(X[n]), med(Y[n])))
with open(out, "w", newline="") as w:
    f = csv.DictWriter(w, list(R[0]), lineterminator="\n"); f.writeheader()
    for r in R: f.writerow({k: round(v, 4) if isinstance(v, float) else v for k, v in r.items()})
