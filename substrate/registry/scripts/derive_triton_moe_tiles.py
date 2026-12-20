"""Derive the tiles of an engine's tuned Triton fused-MoE configs for one device (estimated L2
facts of JIT kernels that ship no cubin).

    python3 -I substrate/registry/scripts/derive_triton_moe_tiles.py <engine> <checkout> <commit> <dir> <device> <out.json.gz>

Reads every <dir>/**/E=..,N=..,device_name=<device>[,dtype=...].json at <commit> from git objects
(no checkout state is used) and writes, per (file, batch size M), the tile Triton compiles:
BLOCK_SIZE_M/N/K, num_warps, num_stages and the operand widths of the dtype. Resources are not
in the configs; kernelfacts.TritonTile.EstimatedSmem derives shared memory by rule, so every
entry is estimated. Each file is cited by its git blob id at the commit.
"""

import gzip
import json
import re
import subprocess
import sys

# Operand widths in bytes (activation A, weight B) of the fused_moe dtype tag of a config name.
WIDTHS = {None: (2, 2), "fp8_w8a8": (1, 1), "int8_w8a8": (1, 1), "int8_w8a16": (2, 1)}


def git(root, *args):
    return subprocess.run(["git", "-C", root, *args], capture_output=True, text=True, check=True).stdout


def main(engine, root, commit, base, device, out):
    entries, files = [], []
    for ln in git(root, "ls-tree", "-r", commit, "--", base).splitlines():
        meta, path = ln.split("\t", 1)
        name = path.rsplit("/", 1)[1]
        if not re.match(r"^E=\d+,N=\d+,device_name=%s(,|\.json$)" % re.escape(device), name):
            continue
        oid = meta.split()[2]
        m = re.search(r",dtype=([a-z0-9_]+)", name)
        dtype = m.group(1) if m else None
        if dtype not in WIDTHS:
            raise SystemExit(f"{path}: dtype {dtype} has no operand widths")
        a, b = WIDTHS[dtype]
        files.append({"path": path, "blob": oid})
        for mm, c in json.loads(git(root, "cat-file", "blob", oid)).items():
            if not isinstance(c, dict) or "num_stages" not in c:
                continue
            entries.append({"file": path, "m": int(mm), "dtype": dtype or "bf16", "a_bytes": a, "b_bytes": b,
                            "bm": c["BLOCK_SIZE_M"], "bn": c["BLOCK_SIZE_N"], "bk": c["BLOCK_SIZE_K"],
                            "warps": c["num_warps"], "stages": c["num_stages"]})
    entries.sort(key=lambda e: (e["file"], e["m"]))
    doc = {"kind": "EstimatedKernelTiles", "engine": engine, "commit": commit, "device": device,
           "kernel": "fused_moe_kernel (Triton JIT)", "estimated": True,
           "rule": "kernelfacts.TritonTile.EstimatedSmem", "files": files, "tiles": entries}
    with open(out, "wb") as raw, gzip.GzipFile(filename="", mode="wb", fileobj=raw, mtime=0, compresslevel=9) as f:
        f.write((json.dumps(doc, indent=0) + "\n").encode())
    print(f"{len(files)} files, {len(entries)} tiles", file=sys.stderr)


if __name__ == "__main__":
    main(*sys.argv[1:7])
