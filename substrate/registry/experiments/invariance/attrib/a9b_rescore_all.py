"""A9b: every dev cell of both cells files, both cores, layered with moe.MarlinStripes off and on (build
switch). Prints per (source, family) median |err| over the cells the layered core scores, and whether any
Marlin launch is priced (identical sims off/on mean the switch cannot reach the family).

    python3 attrib/a9b_rescore_all.py    (from the repository root; venv python for joint.ix_rows)
"""
import json, os, subprocess, sys, statistics as st
from collections import defaultdict

R = "substrate/registry/experiments/invariance"
sys.path.insert(0, os.path.join(R, "r4fit"))
import joint as J  # noqa: E402
H = os.path.expanduser("~/.cache/blis-invariance/e2e")
LD = "-X github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/moe.marlinStripesBuild=0"
M = ["median_ttft_ms", "median_itl_ms", "median_tpot_ms", "output_tput_per_gpu"]
fams = sorted({l.split(":")[1].strip() for f in J.CELLS.values() for l in open(os.path.join(J.REPO, f)) if l.startswith("  model:")})
ixf = sorted({l.split("- id: ix-")[1].split("-v0.")[0] for l in open(os.path.join(J.REPO, J.CELLS["cells_dev"]))
              if l.startswith("- id: ix-") and "-v0." in l} - set(J.HELDOUT["vllm"]))
ix = J.ix_rows(ixf)   # InferenceX dev rows of the non-held-out families (vLLM CI rows come from the raw directory)
res = {}
for tag, flags in (("off", ["-ldflags", LD]), ("on", [])):  # on is the default since DECODE_GAP §12
    subprocess.run(["go", "build", *flags, "-o", f"/tmp/go/blis-{tag}", "."], check=True)
    res[tag] = []
    for k, f in J.CELLS.items():
        out = f"/tmp/go/all-{k}-{tag}.json"
        if not os.path.exists(out):
            p = subprocess.run([f"/tmp/go/blis-{tag}", "score", "--cells", f, "--derived", f"{R}/e2e/derived_settings.yaml",
                                "--server-logs", f"{H}/inferencex/serverlogs_dev", "--measured", f"{H}/vllm-perf-eval/raw",
                                "--measured", ix, "--cores", "standard,layered"], capture_output=True, text=True)
            if p.returncode:
                sys.exit(p.stderr[-2000:])
            open(out, "w").write(p.stdout)
        res[tag] += json.load(open(out))["cells"]
g = defaultdict(lambda: defaultdict(list))
for tag in ("off", "on"):
    for c in res[tag]:
        e = (c["err"] or {}).get("layered") or {}
        if not any(v is not None for v in e.values()):
            continue
        key = (c["source"], c["model"])
        g[key][tag].append(c)
        if tag == "off":
            g[key]["today"].append(c)
print("| source | family | n | today | layered stripes off | layered stripes on | moved |\n|---|---|---|---|---|---|---|")
for key in sorted(g):
    row = []
    for tag, core in (("today", "standard"), ("off", "layered"), ("on", "layered")):
        cs = g[key][tag]
        row.append(" / ".join("%.1f" % (100 * st.median([abs(c["err"][core][m]) for c in cs if c["err"][core].get(m) is not None]))
                              if any(c["err"][core].get(m) is not None for c in cs) else "-" for m in M))
    moved = sum(1 for a, b in zip(g[key]["off"], g[key]["on"]) if a["sims"]["layered"] != b["sims"]["layered"])
    print(f"| {key[0]} | {key[1]} | {len(g[key]['off'])} | " + " | ".join(row) + f" | {moved} |")
