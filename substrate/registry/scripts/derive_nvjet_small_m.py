"""Derive the small-M nvjet launch table (layered dispatch/cublas testdata) from public OperatorX timelines.

    python3 -I substrate/registry/scripts/derive_nvjet_small_m.py <operatorx-gh dir> <out.json.gz>

Reads every OperatorX artifact (InferenceX GitHub Actions, <run>/<artifact>/a.zip) and keeps the H200
gemm rows of the vLLM backend with bf16 operands and output, replayed in a CUDA graph, M <= 64, whose
kernels are cuBLAS's alone (nvjet, its splitKreduce). Images: vLLM 8ca76632 (torch 2.14.0, CUDA 13.2.1:
the pin's cuBLAS, seed_nvjet_candidates.py), and the 39983a5e and minimax-m31-flash nightlies (torch
2.14.0+cu130), kept because on every shape the three record the same nvjet kernel. Per shape, the
most common launch sequence; derived per shape: the main kernel's name and CTA count (product of its
grid), whether a split-K reduction ran, and the median gpu_us_per_call. Untrusted input: run with
python3 -I from outside the data directory; only these fields are read.
"""
import collections, glob, gzip, hashlib, json, os, re, statistics, sys

OK = re.compile(r"^(nvjet_|void cublasLt::splitKreduce)")


def sha256(path):
    h = hashlib.sha256()
    with open(path, "rb") as f:
        for b in iter(lambda: f.read(1 << 20), b""):
            h.update(b)
    return h.hexdigest()


def main(opx, out):
    import zipfile
    by, used = collections.defaultdict(list), {}
    for zp in sorted(glob.glob(os.path.join(opx, "*", "*", "a.zip"))):
        with zipfile.ZipFile(zp) as z:
            for m in z.namelist():
                if not (m.startswith("results/") and m.endswith(".json")):
                    continue
                d = json.loads(z.read(m))
                run = d.get("run") or {}
                img = run.get("container_image") or ""
                if not (run.get("cluster") or "").startswith("h200"):
                    continue
                if not any(t in img for t in ("8ca766326652caf4b8e50d1b9118d8a22f6adc73", "39983a5e7a5a575a7829f5d5ada50a33d9337ec1", "minimax-m31-flash")):
                    continue
                for r in d.get("rows", []):
                    op, me = r.get("op") or {}, r.get("metrics") or {}
                    a = op.get("args") or {}
                    if op.get("type") != "gemm" or op.get("backend") != "vllm" or not me.get("cuda_graph"):
                        continue
                    if (a.get("a") or {}).get("dtype") != "bf16" or a.get("out") != "bf16" or a.get("m", 0) > 64:
                        continue
                    ks = [k for k in (me.get("profile") or {}).get("kernels", []) if k.get("cat") == "kernel"]
                    if not ks or not all(OK.match(k["name"]) for k in ks) or not ks[0]["name"].startswith("nvjet_") and not any(k["name"].startswith("nvjet_") for k in ks):
                        continue
                    by[(a["m"], a["n"], a["k"])].append((tuple(k["name"] for k in ks), ks, me["profile"]["gpu_us_per_call"]))
                    used[os.path.relpath(zp, opx)] = zp
    rows = []
    for (m, n, k), rs in sorted(by.items()):
        seq = collections.Counter(x[0] for x in rs).most_common(1)[0][0]
        rs = [x for x in rs if x[0] == seq]
        nv = next(kk for kk in rs[0][1] if kk["name"].startswith("nvjet_"))
        g = nv["grid"]
        rows.append({"m": m, "n": n, "k": k, "kernel": nv["name"], "ctas": g[0] * g[1] * g[2],
                     "split_reduce": any("splitKreduce" in s for s in seq),
                     "gpu_us": statistics.median(x[2] for x in rs), "replays": len(rs)})
    doc = {"kind": "NvjetSmallMLaunches", "library": "cublas", "version": "13.4.0.1", "gpu": "h200",
           "note": "derived from public OperatorX timelines; untrusted, names and counts only",
           "source": {"url": "https://api.github.com/repos/SemiAnalysisAI/InferenceX/actions/artifacts/<id>/zip",
                      "script": "substrate/registry/scripts/derive_nvjet_small_m.py",
                      "artifacts": [{"path": p, "sha256": sha256(z)} for p, z in sorted(used.items())]},
           "rows": rows}
    with open(out, "wb") as raw, gzip.GzipFile(filename="", mode="wb", fileobj=raw, mtime=0, compresslevel=9) as f:
        f.write((json.dumps(doc, indent=0) + "\n").encode())
    print(f"{len(rows)} shapes from {len(used)} artifacts", file=sys.stderr)


if __name__ == "__main__":
    main(*sys.argv[1:3])
