"""DECODE_GAP §6: t_frame secondary fit (fit set and pass rule declared in DECODE_GAP.md §6 before rescoring).

For each t_frame on a grid, writes a registry overlay setting it, runs `blis score --sims-only --cores layered`
on the gpt-oss and MiniMax-M2.5 TP4 dev cells, and compares with the measured values of the session-3 score
document (w4/score-dev-gptoss-mm25-layered.json). Fits on the fit set only, then reports every held-out group.

python3 attrib/tframe_fit.py - <score.json> <workdir> [baseline-layered.jsonl]
The baseline (layered core before the change under test) defaults to the grid's t_frame = t_pyop run; today's core
is read from the score document (sims, or measured x (1 + ungated error) where the cell is ungated).     (run from the repository root)
"""
import json, os, re, subprocess, sys
blis, score_path, work = sys.argv[1:4]
R = "substrate/registry/experiments/invariance"
score = json.load(open(score_path))
meas = {c["id"]: c["measured"] for c in score["cells"]}
cells = [i for i in meas if re.match(r"ix-(gpt-oss-120b|minimax-m2.5-v0\.2[12]\.0-tp4-)", i)]
FIT = ["ix-minimax-m2.5-v0.22.0-tp4-1024x1024-c2", "ix-minimax-m2.5-v0.22.0-tp4-1024x1024-c4",
       "ix-minimax-m2.5-v0.22.0-tp4-8192x1024-c2"]
GROUPS = {"FIT": lambda i: i in FIT,
          "H1 MiniMax v0.21.0": lambda i: "minimax-m2.5-v0.21.0" in i,
          "H2 MiniMax v0.22.0 rest": lambda i: "minimax-m2.5-v0.22.0" in i and i not in FIT,
          "H3 gpt-oss": lambda i: "gpt-oss" in i}
MS = ["median_ttft_ms", "median_itl_ms", "median_tpot_ms", "output_tput_per_gpu"]


def sims(tf):
    out = os.path.join(work, f"sims-{tf}.jsonl")
    if not os.path.exists(out):
        # The registry overlay does not reach the layered sets in `blis score`, so the embedded entry is
        # set, a binary built, and the entry restored.
        src = "substrate/registry/coefficients/layered/h200-tframe.yaml"
        orig = open(src).read()
        open(src, "w").write(re.sub(r"value: [0-9.]+", f"value: {tf}", orig, count=1))
        b = os.path.join(work, f"blis-{tf}")
        try:
            subprocess.run(["go", "build", "-o", b, "."], check=True)
        finally:
            open(src, "w").write(orig)
        r = subprocess.run([b, "score", "--cells", f"{R}/e2e/cells_dev.yaml", "--derived", f"{R}/e2e/derived_settings.yaml",
                            "--server-logs", os.path.expanduser("~/.cache/blis-invariance/e2e/inferencex/serverlogs_dev"),
                            "--cores", "standard,layered", "--only", ",".join(cells), "--sims-only"], capture_output=True, text=True)
        if r.returncode:
            sys.exit(r.stderr[-2000:])
        with open(out, "w") as f:
            for l in r.stdout.splitlines():
                d = json.loads(l)
                if d.get("core") != "layered":
                    continue
                f.write(json.dumps({"id": d["id"], "m": (d.get("sim") or {}).get("metrics")}) + "\n")
    return {d["id"]: d["m"] for d in map(json.loads, open(out)) if d["m"]}


def errs(s, f, m):
    return [s[i][m] / meas[i][m] - 1 for i in s if f(i) and s[i].get(m) and meas[i].get(m)]


grid = [2.9565130727421596, 2.0, 1.5, 1.25, 1.0, 0.75, 0.5, 0.25, 0.1]
res = {tf: sims(tf) for tf in grid}
base = res[grid[0]]
if len(sys.argv) > 4:
    base = {d["id"]: d["m"] for d in map(json.loads, open(sys.argv[4])) if d["m"]}
today = {}
for c in score["cells"]:
    s_ = (c["sims"] or {}).get("standard")
    if not s_:
        e = (c.get("ungated_err") or {}).get("standard") or {}
        s_ = {m: c["measured"][m] * (1 + e[m]) for m in MS if e.get(m) is not None}
    today[c["id"]] = s_
import math
obj = {tf: sum(abs(math.log(1 + e)) for e in errs(res[tf], GROUPS["FIT"], "median_itl_ms")) / 3 for tf in grid}
best = min(obj, key=obj.get)
print("fit objective (mean |log ITL ratio| on the fit set):", {k: round(v, 4) for k, v in obj.items()})
print(f"best t_frame on the grid: {best} us\n")
print("| group | n | metric | today | layered before | layered after (t_frame = %s) | delta pp | pass |" % best)
print("|---|---|---|---|---|---|---|---|")
ok = True
for g, f in GROUPS.items():
    for m in MS:
        b, a, t = errs(base, f, m), errs(res[best], f, m), errs(today, f, m)
        if not b:
            continue
        mb, ma = 100 * sum(map(abs, b)) / len(b), 100 * sum(map(abs, a)) / len(a)
        p = g == "FIT" or ma <= mb + 0.5
        ok &= p
        mt = 100 * sum(map(abs, t)) / max(len(t), 1)
        print(f"| {g} | {len(b)} | {m} | {mt:.1f}% | {mb:.1f}% ({100*sum(b)/len(b):+.1f}) | {ma:.1f}% ({100*sum(a)/len(a):+.1f}) | {ma-mb:+.1f} | {'yes' if p else 'NO'} |")
print(f"\nheld-out pass: {ok}; plausibility [0.05, 2.0] us and < t_pyop: {0.05 <= best <= 2.0}")
