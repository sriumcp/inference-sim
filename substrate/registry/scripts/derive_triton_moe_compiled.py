"""Commit the compiled facts of vLLM's block-FP8 Triton fused_moe_kernel (Layer 2 data, DESIGN_R4 §2).

    <venv>/bin/python -I substrate/registry/scripts/derive_triton_moe_compiled.py <cubin_facts.yaml> <engine> <compiler> <out.json.gz>

Reads the jit.kernels.moe_triton_fp8_block entries of round 3's compiled-facts file
(substrate/registry/experiments/invariance/lowering/cubin_facts.yaml: sm_90a cubins built on the fork's CI through
the engine's own launch code, runs 50378783672 and 50395682447) for one engine build and Triton compiler, and writes,
per configuration (BLOCK_SIZE_M/N/K, num_warps, num_stages, GEMM w13 or w2), the registers, shared memory (static +
dynamic), the MMA kind and the k-loop's SASS instructions by issue pipe. Registers and the k-loop depend on the
config's constexprs, not the shape (N, K and the strides are runtime integers), so a configuration compiled at
several shapes keeps, per field, the largest value (round 3's _jit_moe_facts, breadth/lower_moe.py:656-680 at
88021c79a). Development time only.
"""

import gzip
import hashlib
import json
import sys

import yaml

PIPES = ("wgmma", "mma_sync", "fp32", "lds", "sts", "ldg", "ldgsts", "sync", "imad", "int_alu", "uniform", "branch",
         "convert", "move")


def main(src, engine, compiler, out):
    raw = open(src, "rb").read()
    y = yaml.safe_load(raw)
    merged = {}
    for e in y["jit"]["kernels"]["moe_triton_fp8_block"]:
        if e.get("engine") != engine or e.get("compiler") != compiler or "regs" not in e:
            continue
        c, ml = e["config"], e.get("mma_loop") or {}
        pipes = ml.get("pipes") or {}
        unknown = set(pipes) - set(PIPES)
        if unknown:
            raise SystemExit(f"{e['label']}: unknown pipes {sorted(unknown)}")
        if sum(pipes.values()) != ml["instructions"] or pipes.get("wgmma", 0) + pipes.get("mma_sync", 0) != ml["mma"]:
            raise SystemExit(f"{e['label']}: pipes do not sum to the k-loop's instructions")
        key = (c["BLOCK_SIZE_M"], c["BLOCK_SIZE_N"], c["BLOCK_SIZE_K"], c["num_warps"], c["num_stages"], e["shape"]["gemm"])
        v = {"bm": key[0], "bn": key[1], "bk": key[2], "warps": key[3], "stages": key[4], "gemm": key[5],
             "regs": e["regs"], "smem": e.get("smem_static", 0) + e.get("smem_dynamic", 0),
             "mma": "mma.sync" if "mma.sync" in str(e.get("mma_kind", "")) else "wgmma",
             "loop": {p: pipes.get(p, 0) for p in PIPES}, "labels": [e["label"]], "cubins": [e["cubin_sha256"]],
             "runs": [e["run"]]}
        old = merged.get(key)
        if old is None:
            merged[key] = v
            continue
        if old["mma"] != v["mma"]:
            raise SystemExit(f"{key}: two MMA kinds")
        for f in ("regs", "smem"):
            old[f] = max(old[f], v[f])
        if sum(v["loop"].values()) > sum(old["loop"].values()):
            old["loop"] = v["loop"]
        for f in ("labels", "cubins", "runs"):
            old[f] = sorted(set(old[f] + v[f]))
    doc = {"kind": "CompiledTritonKernels", "engine": engine, "compiler": compiler, "arch": "sm_90a",
           "kernel": "fused_moe_kernel (Triton JIT), fp8_w8a8 block-scaled",
           "source": "substrate/registry/experiments/invariance/lowering/cubin_facts.yaml jit.kernels.moe_triton_fp8_block",
           "source_sha256": hashlib.sha256(raw).hexdigest(),
           "merge": "per configuration and GEMM, the largest registers and shared memory and the longest k-loop over the shapes compiled",
           "kernels": [merged[k] for k in sorted(merged)]}
    with open(out, "wb") as f, gzip.GzipFile(filename="", mode="wb", fileobj=f, mtime=0, compresslevel=9) as z:
        z.write((json.dumps(doc, indent=0) + "\n").encode())
    print(f"{len(merged)} configurations", file=sys.stderr)


if __name__ == "__main__":
    main(*sys.argv[1:5])
