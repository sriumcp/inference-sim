"""Derive the kernel names and selected vLLM linear-kernel classes of InferenceX OperatorX rows at
vLLM 8ca76632 (names and class words only; no timing values).

    python3 -I substrate/registry/scripts/derive_operatorx_selections.py <operatorx-gh dir> <out.json.gz>

Each output row is one (gpu, op, backend, quant method, selected classes) with the union of the
kernel names it launched. engines/vllm/kernel_coverage_test.go resolves every name to a coverage
row and checks every class against the pin's candidate lists, so a selection the pin cannot make
is a failing test. The per-row delta between 8ca76632 and the pin is in triton_names.json.gz
(compare.rows), from gen_kernel_impls.py coverage.

Untrusted inputs: run with python3 -I from outside the data directory.
"""

import glob
import gzip
import hashlib
import json
import os
import sys
import zipfile

OPX_COMMIT = "8ca766326652caf4b8e50d1b9118d8a22f6adc73"


def sha256(path):
    h = hashlib.sha256()
    with open(path, "rb") as f:
        for b in iter(lambda: f.read(1 << 20), b""):
            h.update(b)
    return h.hexdigest()


def main(opx_dir, out):
    groups, zips = {}, []
    for zp in sorted(glob.glob(os.path.join(opx_dir, "*", "*", "a.zip"))):
        used = False
        with zipfile.ZipFile(zp) as z:
            for member in z.namelist():
                if not (member.startswith("results/") and member.endswith(".json")):
                    continue
                d = json.loads(z.read(member))
                run = d.get("run") or {}
                if OPX_COMMIT not in (run.get("container_image") or ""):
                    continue
                gpu = (run.get("cluster") or "")[:4]
                for row in d.get("rows", []):
                    m = row.get("metrics") or {}
                    bm = m.get("backend_meta") or {}
                    ks = [k.get("name") for k in ((m.get("profile") or {}).get("kernels") or [])]
                    for pr in ((m.get("ranks") or {}).get("per_rank") or []):
                        ks += [k.get("name") for k in ((pr.get("profile") or {}).get("kernels") or [])]
                    sel = bm.get("vllm_kernels") or {}
                    key = (gpu, row["op"].get("type") or "", row["op"].get("backend") or "",
                           str(bm.get("vllm_quant_method") or ""), json.dumps(sel, sort_keys=True))
                    groups.setdefault(key, set()).update(k for k in ks if k)
                    used = True
        if used:
            zips.append({"path": os.path.relpath(zp, opx_dir), "sha256": sha256(zp)})
    doc = {
        "comment": "InferenceX OperatorX rows at vLLM 8ca76632: kernel names and selected vLLM classes (derived: names only)",
        "url": "https://api.github.com/repos/SemiAnalysisAI/InferenceX/actions/artifacts/<id>/zip",
        "commit": OPX_COMMIT,
        "artifacts": zips,
        "rows": [{"gpu": g, "op": op, "backend": be, "quant_method": q, "selected": json.loads(s), "names": sorted(n)}
                 for (g, op, be, q, s), n in sorted(groups.items())],
    }
    with open(out, "wb") as raw, gzip.GzipFile(filename="", mode="wb", fileobj=raw, mtime=0, compresslevel=9) as f:
        f.write((json.dumps(doc, indent=0) + "\n").encode())
    print(f"{len(doc['rows'])} rows, {len(zips)} artifacts", file=sys.stderr)


if __name__ == "__main__":
    main(*sys.argv[1:3])
