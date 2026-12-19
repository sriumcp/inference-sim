"""Seed the cuBLAS nvjet candidate set from public kernel-name records (names only).

    python3 -I substrate/registry/scripts/seed_nvjet_candidates.py <kernel_table.json.gz> <operatorx-gh dir> <out.json.gz>

cuBLAS 13.4 does not ship its nvjet kernels as cubins: libcublasLt.so.13 formats their names at
run time ("nvjet_sm%d_%s_%dx%d_%dx%d_%dx%d%s%s%s%s_%c_..." in .rodata) and generates them through
NVRTC, so the candidate set of the closed library is the names profilers recorded under the
pinned cuBLAS:

  - vLLM CI's kernel-recording table at the pin (every GPU-labelled row);
  - InferenceX OperatorX rows at vLLM 8ca76632, whose torch (2.14.0) and image CUDA (13.2.1)
    pins equal the pin's, so the cuBLAS is the same build. Rows of other images (other torch or
    CUDA) are left out.

Untrusted inputs: run with python3 -I from outside the data directories. Only names are read.
"""

import glob
import gzip
import hashlib
import json
import os
import sys
import zipfile

PIN = "3b3ffc977c2acdaebfd3b02ac61ad88584266408"
OPX_COMMIT = "8ca766326652caf4b8e50d1b9118d8a22f6adc73"
KERNREC_URL = f"https://vllm-ci-selector.s3.us-west-2.amazonaws.com/ci/kernrec/{PIN}/kernel_table.json.gz"


def sha256(path):
    h = hashlib.sha256()
    with open(path, "rb") as f:
        for b in iter(lambda: f.read(1 << 20), b""):
            h.update(b)
    return h.hexdigest()


def main(table, opx_dir, out):
    names = {}
    t = json.load(gzip.open(table))
    for label, row in t["rows"].items():
        gpu = next((g for g in ("h200", "h100", "b200") if g in label.lower()), None)
        if gpu is None:
            continue
        for i in row["kernels"]:
            n = t["names"][i]
            if n.startswith("nvjet_"):
                names.setdefault(n, set()).add("kernrec:" + gpu)
    zips = []
    for zp in sorted(glob.glob(os.path.join(opx_dir, "*", "*", "a.zip"))):
        used = False
        with zipfile.ZipFile(zp) as z:
            for member in z.namelist():
                if not (member.startswith("results/") and member.endswith(".json")):
                    continue
                d = json.loads(z.read(member))
                image = (d.get("run") or {}).get("container_image") or ""
                if OPX_COMMIT not in image:
                    continue
                gpu = ((d.get("run") or {}).get("cluster") or "")[:4]
                for row in d.get("rows", []):
                    m = row.get("metrics") or {}
                    ks = [k.get("name") for k in ((m.get("profile") or {}).get("kernels") or [])]
                    for pr in ((m.get("ranks") or {}).get("per_rank") or []):
                        ks += [k.get("name") for k in ((pr.get("profile") or {}).get("kernels") or [])]
                    for n in ks:
                        if n and n.startswith("nvjet_"):
                            names.setdefault(n, set()).add("operatorx:" + gpu)
                            used = True
        if used:
            zips.append({"path": os.path.relpath(zp, opx_dir), "sha256": sha256(zp)})
    doc = {
        "kind": "KernelCandidates",
        "library": "cublas",
        "version": "13.4.0.1",
        "family": "nvjet",
        "note": "runtime-generated (NVRTC) kernels of the closed library; tile, stages and cluster are read "
                "from the name (kernelfacts.ParseNvjet), resources by rule: estimated",
        "sources": [
            {"url": KERNREC_URL, "sha256": sha256(table), "commit": PIN, "delta": "the pin itself"},
            {"url": "https://api.github.com/repos/SemiAnalysisAI/InferenceX/actions/artifacts/<id>/zip",
             "commit": OPX_COMMIT,
             "delta": "1475 commits before the pin; requirements/cuda.txt torch==2.14.0 and docker/Dockerfile "
                      "CUDA_VERSION=13.2.1 are unchanged, so cuBLAS is the same",
             "artifacts": zips},
        ],
        "names": [{"name": n, "seen": sorted(s)} for n, s in sorted(names.items())],
    }
    with open(out, "wb") as raw, gzip.GzipFile(filename="", mode="wb", fileobj=raw, mtime=0, compresslevel=9) as f:
        f.write((json.dumps(doc, indent=0) + "\n").encode())
    print(f"{len(names)} nvjet names", file=sys.stderr)


if __name__ == "__main__":
    main(*sys.argv[1:4])
