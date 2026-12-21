"""DECODE_GAP: why the layered core over-predicts decode ITL where BLIS today does not.

1. Runs TestDecodeGapReport (vllm-engine/core/kernelmodel) to price identical uniform decode
   batches with both cores (StepEstimate PerClass/PerResource; layered per-role device/host).
2. Joins every dev cell of the score (gpt-oss TP1-8, MiniMax-M2.5 TP4) with the step priced at
   B = concurrency, context = 0.9 ISL + 0.9 OSL / 2 (numpy-legacy lengths, range_ratio 0.8).
3. Regresses measured median ITL on each core's component vectors (diagnosis, not a θ fit).

python3 attrib/decode_gap.py <score.json> [steps.jsonl]   (run from the invariance directory)
"""
import json, os, re, subprocess, sys
import numpy as np

root = os.path.abspath(os.path.join(os.path.dirname(__file__), *[".."] * 5))

def engine_pkg(suffix):
    """The import path of the one package of this module whose path ends in suffix (found with
    go list, so no path of an engine module is named here)."""
    out = subprocess.run(["go", "list", "./..."], cwd=root, check=True, capture_output=True, text=True).stdout.split()
    hit = [p for p in out if p.endswith(suffix)]
    assert len(hit) == 1, (suffix, hit)
    return hit[0]

score = json.load(open(sys.argv[1]))
steps = sys.argv[2] if len(sys.argv) > 2 else "/tmp/dg/steps.jsonl"
if not os.path.exists(steps):
    os.makedirs(os.path.dirname(steps), exist_ok=True)
    subprocess.run(["go", "test", engine_pkg("/core/kernelmodel"), "-run", "TestDecodeGapReport", "-count=1"],
                   cwd=root, env={**os.environ, "BLIS_DG_REPORT": steps}, check=True, capture_output=True)
R = [json.loads(l) for l in open(steps)]
idx = {(r["model"], r["tp"], r["core"], r["b"], r["ctx"]): r for r in R}
CTX = {1024: 1383, 8192: 7834}


def comps(r):
    """A core's component vector of one step (us)."""
    if r["core"] == "standard":
        c = dict(r["per_class_us"])
        return {"moe": c.get("grouped_moe", 0), "gemm": c.get("dense_gemm", 0),
                "attn": c.get("other_attention", 0), "coll": c.get("collectives", 0),
                "ew": c.get("elementwise", 0), "host": c.get("uncovered_host", 0)}
    ro = {k: v[0] for k, v in r["roles_us"].items()}
    dev = sum(ro.values())
    host = r["per_resource_us"].get("host", 0)
    return {"experts": ro.get("experts", 0), "attn": ro.get("attention", 0),
            "linear": ro.get("linear", 0) + ro.get("lm_head", 0) + ro.get("gate_fp32", 0) + ro.get("router", 0),
            "coll": ro.get("allreduce_norm", 0) + ro.get("logits_gather", 0),
            "other": dev - ro.get("experts", 0) - ro.get("attention", 0) - ro.get("linear", 0) - ro.get("lm_head", 0)
            - ro.get("gate_fp32", 0) - ro.get("router", 0) - ro.get("allreduce_norm", 0) - ro.get("logits_gather", 0),
            "device": dev, "host": host}


rows = []
for c in score["cells"]:
    m = re.match(r"ix-(gpt-oss-120b|minimax-m2.5)-(v[\d.]+)-tp(\d+)-(\d+)x(\d+)-c(\d+)$", c["id"])
    if not m:
        continue
    model, ver, tp, isl, osl, conc = m.group(1), m.group(2), int(m.group(3)), int(m.group(4)), int(m.group(5)), int(m.group(6))
    if conc > 256:
        continue
    ctx = CTX[isl]
    L, S = idx[(model, tp, "layered", conc, ctx)], idx[(model, tp, "standard", conc, ctx)]
    rows.append(dict(id=c["id"][3:], model=model, tp=tp, isl=isl, c=conc, meas=1e3 * c["measured"]["median_itl_ms"],
                     tpot=1e3 * c["measured"]["median_tpot_ms"], L=L, S=S, Lc=comps(L), Sc=comps(S),
                     simL=(c["sims"]["layered"] or {}).get("median_itl_ms"), simS=(c["sims"]["standard"] or {}).get("median_itl_ms")))

print("## Per cell: measured median ITL vs each core's decode step at B=c (us)\n")
print("| cell | meas | layered step | err | dev | host | today step | err | today host |")
print("|---|---|---|---|---|---|---|---|---|")
for r in rows:
    print(f"| {r['id']} | {r['meas']:.0f} | {r['L']['step_us']:.0f} | {r['L']['step_us']/r['meas']-1:+.0%} | {r['Lc']['device']:.0f} | "
          f"{r['Lc']['host']:.0f} | {r['S']['step_us']:.0f} | {r['S']['step_us']/r['meas']-1:+.0%} | {r['Sc']['host']:.0f} |")


def bias(sel, key):
    e = [r[key]["step_us"] / r["meas"] - 1 for r in sel]
    return np.mean(e), np.mean(np.abs(e))


print("\n## Step-price error by group (mean signed / mean |err|)\n")
print("| group | n | layered | today |")
print("|---|---|---|---|")
groups = [("gpt-oss all", lambda r: r["model"].startswith("gpt")), ("MiniMax TP4", lambda r: r["model"].startswith("mini"))]
groups += [(f"gpt-oss TP{t}", (lambda t: lambda r: r["model"].startswith("gpt") and r["tp"] == t)(t)) for t in (1, 2, 4, 8)]
groups += [("gpt-oss c<=8", lambda r: r["model"].startswith("gpt") and r["c"] <= 8),
           ("gpt-oss c>=16", lambda r: r["model"].startswith("gpt") and r["c"] >= 16),
           ("MiniMax c<=4", lambda r: r["model"].startswith("mini") and r["c"] <= 4),
           ("MiniMax c>=64", lambda r: r["model"].startswith("mini") and r["c"] >= 64)]
for name, f in groups:
    sel = [r for r in rows if f(r)]
    (lb, la), (sb, sa) = bias(sel, "L"), bias(sel, "S")
    print(f"| {name} | {len(sel)} | {lb:+.1%} / {la:.1%} | {sb:+.1%} / {sa:.1%} |")


def regress(sel, key, names, const=True, label=""):
    X = np.array([[r[key][n] for n in names] for r in sel])
    if const:
        X = np.c_[X, np.ones(len(sel))]
    y = np.array([r["meas"] for r in sel])
    w = 1 / y  # relative residuals
    coef, *_ = np.linalg.lstsq(X * w[:, None], y * w, rcond=None)
    res = X @ coef / y - 1
    nm = names + (["const"] if const else [])
    print(f"| {label} | " + ", ".join(f"{n} {v:.3g}" for n, v in zip(nm, coef)) +
          f" | {np.mean(np.abs(res)):.1%} | {np.max(np.abs(res)):.1%} |")
    return coef


gpt = [r for r in rows if r["model"].startswith("gpt") and r["c"] <= 64]
mm = [r for r in rows if r["model"].startswith("mini") and r["c"] <= 128]
print("\n## Regressions of measured ITL on component vectors (relative least squares; diagnosis, not a θ fit)\n")
print("| data, core: model | coefficients (const in us) | mean abs res | max |")
print("|---|---|---|---|")
for sel, tag in ((gpt, "gpt-oss c<=64"), (mm, "MiniMax TP4 c<=128")):
    for key, names in (("Lc", ["device"]), ("Lc", ["experts", "attn", "linear", "coll", "other"]),
                       ("Sc", ["moe", "gemm", "attn", "coll", "host"])):
        regress(sel, key, names, const=False, label=f"{tag}, {'layered' if key=='Lc' else 'today'}: {'+'.join(names)}")
    regress(sel, "Lc", ["experts", "attn"], label=f"{tag}, layered: experts+attn+const")
    regress(sel, "Sc", ["moe", "attn"], label=f"{tag}, today: moe+attn+const")
# MiniMax: host-bound regime test (flat in B and context at c<=4)
print("\n## MiniMax TP4 low concurrency: measured vs host and device of the layered step\n")
print("| cell | meas | layered host | layered device | host/meas |")
print("|---|---|---|---|---|")
for r in sorted(mm, key=lambda r: (r["c"], r["isl"])):
    if r["c"] <= 16:
        print(f"| {r['id']} | {r['meas']:.0f} | {r['Lc']['host']:.0f} | {r['Lc']['device']:.0f} | {r['Lc']['host']/r['meas']:.2f} |")

# Counterfactuals (diagnosis only; no price changes): what each named cause would explain.
# (1) gpt-oss: the experts role scaled by a (the TP-proportional Marlin excess, §8.2a);
# (2) MiniMax PIECEWISE: Python frames priced at t_frame instead of t_pyop 2.9565 us
#     (frames per step = 12 per piece x (2 NL + 1) + 21 per layer x NL, NL 62; lowering/forward.go:67-68).
TPYOP, NL = 2.9565130727421596, 62
FRAMES = 12 * (2 * NL + 1) + 21 * NL


def cf_err(sel, f):
    e = [f(r) / r["meas"] - 1 for r in sel]
    return np.mean(e), np.mean(np.abs(e))


print("\n## Counterfactual step prices (mean signed / mean |err| of the decode step vs measured ITL)\n")
print("| family | as priced | counterfactual | after |")
print("|---|---|---|---|")
g = [r for r in rows if r["model"].startswith("gpt")]
base = cf_err(g, lambda r: r["L"]["step_us"])
for a in (0.80, 0.67):
    def f(r, a=a):
        return max(r["Lc"]["device"] - (1 - a) * r["Lc"]["experts"], r["Lc"]["host"])
    print(f"| gpt-oss (43) | {base[0]:+.1%} / {base[1]:.1%} | experts x{a} | {cf_err(g, f)[0]:+.1%} / {cf_err(g, f)[1]:.1%} |")
m = [r for r in rows if r["model"].startswith("mini") and r["id"] != "minimax-m2.5-v0.22.0-tp4-8192x1024-c1"]
base = cf_err(m, lambda r: r["L"]["step_us"])
for tf in (2.0, 1.25, 0.5):
    def f(r, tf=tf):
        return max(r["Lc"]["device"], r["Lc"]["host"] - FRAMES * (TPYOP - tf))
    print(f"| MiniMax TP4 (11, c1 excluded) | {base[0]:+.1%} / {base[1]:.1%} | t_frame {tf} us | {cf_err(m, f)[0]:+.1%} / {cf_err(m, f)[1]:.1%} |")
