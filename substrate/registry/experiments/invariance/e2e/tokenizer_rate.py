#!/usr/bin/env python3
"""One-thread encode time per prompt token (PREREG4.md, amendments DD and EE).

usage: RAYON_NUM_THREADS=1 tokenizer_rate.py REPO_ROOT TOKENIZER.json...
Encodes this repository's own Go source, code like the agentic client's prompts, at three lengths. CPU only.
"""
import glob, os, sys, time
from tokenizers import Tokenizer
root, *files = sys.argv[1:]
src = "".join(open(f, errors="ignore").read() for f in sorted(glob.glob(os.path.join(root, "**/*.go"), recursive=True))[:900])
for p in files:
    t = Tokenizer.from_file(p)
    for n in (30_000, 300_000, 900_000):
        r = []
        for k in range(3):
            x = src[k * 1_200_000:k * 1_200_000 + n]
            s = time.perf_counter(); ids = t.encode(x).ids; r.append((time.perf_counter() - s) / len(ids) * 1e6)
        print(p, len(ids), "tokens, us/token", [round(z, 2) for z in r])
