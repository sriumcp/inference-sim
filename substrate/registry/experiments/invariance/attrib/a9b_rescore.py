"""A9b rescore (DECODE_GAP §10): layered core with round 3's Marlin schedule vs Marlin's stripes
(moe.MarlinStripes, built in by -ldflags), on the dev cells of every family the switch can reach
(gpt-oss: InferenceX Marlin + vLLM CI OAI; DeepSeek-V4: Marlin). Today's BLIS is the reference column.

    python3 attrib/a9b_rescore.py    (from the repository root; writes /tmp/go/a9b-*.json)
"""
import json, os, subprocess, statistics as st

R = "substrate/registry/experiments/invariance"
H = os.path.expanduser("~/.cache/blis-invariance/e2e")
LD = "-X github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/moe.marlinStripesBuild=1"
M = ["median_ttft_ms", "median_itl_ms", "median_tpot_ms", "output_tput_per_gpu"]
os.makedirs("/tmp/go", exist_ok=True)
for tag, flags in (("waves", []), ("stripes", ["-ldflags", LD])):
    subprocess.run(["go", "build", *flags, "-o", f"/tmp/go/blis-{tag}", "."], check=True)
groups = [("gpt-oss InferenceX (Marlin)", "cells_dev", "ix-gpt-oss"), ("gpt-oss vLLM CI (OAI)", "cells_r4_dev", "r4-ci-gpt-oss"),
          ("DeepSeek-V4 InferenceX (Marlin)", "cells_dev", "ix-deepseek-v4")]
print("| group | n | core | TTFT | ITL | TPOT | tput |  (median abs err %)\n|---|---|---|---|---|---|---|")
for name, f, pre in groups:
    ids = [l.split("id:")[1].strip() for l in open(f"{R}/e2e/{f}.yaml") if l.startswith("- id: " + pre)]
    res = {}
    for tag in ("waves", "stripes"):
        out = f"/tmp/go/a9b-{pre}-{tag}.json"
        cmd = [f"/tmp/go/blis-{tag}", "score", "--cells", f"{R}/e2e/{f}.yaml", "--derived", f"{R}/e2e/derived_settings.yaml",
               "--server-logs", f"{H}/inferencex/serverlogs_dev", "--measured", f"{H}/vllm-perf-eval/raw",
               "--measured", "/tmp/fit/ix-rows-deepseek-v4-pro-gpt-oss-120b-minimax-m2.5.json",
               "--cores", "standard,layered", "--only", ",".join(ids)]
        open(out, "w").write(subprocess.run(cmd, capture_output=True, text=True, check=True).stdout)
        res[tag] = json.load(open(out))["cells"]
    for core, tag in (("standard", "waves"), ("layered", "waves"), ("layered", "stripes")):
        cs = [c for c in res[tag] if any(v is not None for v in ((c["err"] or {}).get("layered") or {}).values())]
        med = [100 * st.median(abs(c["err"][core][m]) for c in cs if c["err"][core][m] is not None) for m in M]
        label = "today" if core == "standard" else f"layered {tag}"
        print(f"| {name} | {len(cs)} | {label} | " + " | ".join(f"{v:.1f}" for v in med) + " |")
