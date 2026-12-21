#!/usr/bin/env python3
"""full_score: the whole dev score after a partial rerun: --before's cells with --after's replacing them where present.
Prints, per source and metric, median |err| (signed median) for BLIS today and the step model, before and after.
    full_score.py --before score-dev-r11a.json --after score-dev-a1fwd.json.gz
"""
import argparse, gzip, json, statistics as st


def _open(p):
    """A score JSON, plain or gzipped (a committed one of 160000 bytes or more is .json.gz)."""
    return gzip.open(p, "rt") if p.endswith(".gz") else open(p)

M = ["median_ttft_ms", "median_itl_ms", "median_tpot_ms", "output_tput_per_gpu"]
S = {"inferencex": "InferenceX", "vllm-ci-perf": "vLLM CI"}
ap = argparse.ArgumentParser(); ap.add_argument("--before", required=True); ap.add_argument("--after", required=True)
ap.add_argument("--md"); a = ap.parse_args()
ok = lambda c: c.get("hook_err") and c["hook_err"].get("median_ttft_ms") is not None and c.get("baseline_err")
B = {c["id"]: c for c in json.load(_open(a.before))["cells"]}
A = {c["id"]: c for c in json.load(_open(a.after))["cells"]}
after = {k: (A[k] if k in A and ok(A[k]) else c) for k, c in B.items()}
def cell(cs, s, m, key):
    v = [c[key][m] for c in cs.values() if c["source"] == s and ok(c)]
    return f"{100*st.median(map(abs, v)):.1f}% ({100*st.median(v):+.0f}%)" if v else "-"
out = ["| source | metric | BLIS today | step model before (r11a) | step model after (A1) | n |", "|---|---|---|---|---|---|"]
for s, sn in S.items():
    n = sum(1 for c in after.values() if c["source"] == s and ok(c))
    for m in M:
        out.append(f"| {sn} | {m.replace('median_','').replace('_ms','').replace('output_tput_per_gpu','tput/GPU').upper() if m!='output_tput_per_gpu' else 'tput/GPU'} | "
                   f"{cell(B, s, m, 'baseline_err')} | {cell(B, s, m, 'hook_err')} | {cell(after, s, m, 'hook_err')} | {n} |")
out.append(f"\nRerun cells replacing before: {sum(1 for k in A if ok(A[k]) and k in B)}")
t = "\n".join(out); print(t)
if a.md: open(a.md, "w").write(t + "\n")
