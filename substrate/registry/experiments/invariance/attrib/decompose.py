#!/usr/bin/env python3
"""decompose: rank the causes of the e2e dev residual (ATTRIBUTION_R4.md). Development cells only.

Reads score_dev.py JSON (e2e/results/score-dev-<tag>.json: per cell measured, hook, baseline and signed errors) and
prints, per mechanism, the cells it covers and its counterfactual gain on each metric's per-source median |err|:

  ideal      the mechanism's cells set to the measured value (err 0) on the metrics it moves: its share of the summed
             |err| per source and metric (additive across disjoint mechanisms; an upper bound on its gain).
  rerun      --after: a second score JSON from a rescore with the mechanism fixed (real counterfactual); the cells
             present in both are compared, every other cell keeps its --before error.

Also prints the step-kind signatures per family: TTFT ratio at low concurrency (prefill-carrying steps, nothing
queues), ITL err at low concurrency (decode-only steps) and TPOT - ITL (the decode requests' time in mixed steps).

    decompose.py --before score-dev-r11a.json [--after score-dev-a1fwd.json.gz] [--md out.md]
"""
import argparse
import gzip
import json
import re
import statistics as st

M = ["median_ttft_ms", "median_itl_ms", "median_tpot_ms", "output_tput_per_gpu"]
SHORT = dict(zip(M, ["TTFT", "ITL", "TPOT", "tput"]))
SRC = {"inferencex": "IX", "vllm-ci-perf": "CI"}


def shape(cid):
    m = re.search(r"(\d+)x(\d+)-c(\d+)", cid)
    return (int(m[1]), int(m[2]), int(m[3])) if m else (0, 0, 0)


def family(c):
    return f"{c['model']} {str(c['version']).split()[0][:6]} tp{c['tp']}"


# Mechanisms: (key, layer, owner, selector(cell) -> bool, metrics moved). Selectors use only cell identity and the
# BEFORE error signature that defines the mechanism (stated in ATTRIBUTION_R4.md with its evidence).
def _id(c):
    return c["id"]


MECH = [
    ("A1 config not forwarded (MoE backend: gpt-oss Marlin MXFP4, M3 Marlin MxFp8)", "L6 config (harness)", "W6a",
     lambda c: re.match(r"ix-(gpt-oss|minimax-m3)", _id(c)), M),
    ("A2 PIECEWISE decode host over-counted (MiniMax-M2.5 TP4)", "L6 host counts (recipe)", "layered core",
     lambda c: re.match(r"ix-minimax-m2\.5-v0\.2[12]\.0-tp4-", _id(c)), ["median_itl_ms", "median_tpot_ms", "output_tput_per_gpu"]),
    ("A3 eager (compile-off) prefill host not counted (DSV4 v0.25.1)", "L6 host counts (recipe)", "layered core",
     lambda c: re.match(r"ix-deepseek-v4-pro-v0\.25\.1-tp8", _id(c)), M),
    ("A4 M3 prefill kernels (guessed MoE/MSA lowerings), after A1", "L3/L4 kernel", "layered core",
     lambda c: re.match(r"ix-minimax-m3", _id(c)), ["median_ttft_ms"]),
    ("A5 TP8 MLA/EP decode over-priced (Kimi-K2.5, DSV4 v0.21 c>=4)", "L3/L4 kernel (or comm)", "layered core",
     lambda c: re.match(r"ix-kimi-k2\.5|ix-deepseek-v4-pro-v0\.21\.0", _id(c)) and shape(_id(c))[2] >= 4,
     ["median_itl_ms", "median_tpot_ms", "output_tput_per_gpu"]),
    ("A6 run artifacts: both pricers miss TTFT by >70% (queue in the run, not in either model)", "client/run (d)", "data (PREREG)",
     lambda c: all(abs((c.get(k) or {}).get("median_ttft_ms", 0)) > 0.7 for k in ("hook_err", "baseline_err")),
     ["median_ttft_ms", "output_tput_per_gpu"]),
    ("A7 Gemma-4 long-context decode at B=128 under-priced (vLLM CI)", "L3/L4 kernel (attention)", "layered core",
     lambda c: re.match(r"ci-gemma", _id(c)), ["median_itl_ms", "median_tpot_ms", "output_tput_per_gpu", "median_ttft_ms"]),
    ("A8 MiniMax-M2.5 TTFT low in both pricers (fixed prefill-side gap)", "L6 host / scheduling (open)", "open",
     lambda c: re.match(r"ix-minimax-m2\.5", _id(c)), ["median_ttft_ms"]),
]


def load(p):
    d = json.load(gzip.open(p, "rt") if p.endswith(".gz") else open(p))
    return {c["id"]: c for c in d["cells"] if c.get("hook_err") and c["hook_err"].get("median_ttft_ms") is not None}


def medians(cells):
    out = {}
    for s in SRC:
        for m in M:
            v = [abs(c["hook_err"][m]) for c in cells.values() if c["source"] == s and c["hook_err"].get(m) is not None]
            out[(s, m)] = (st.median(v), len(v)) if v else (float("nan"), 0)
    return out


def table(rows, head):
    out = ["| " + " | ".join(head) + " |", "|" + "---|" * len(head)]
    out += ["| " + " | ".join(str(x) for x in r) + " |" for r in rows]
    return "\n".join(out)


def signatures(cells):
    fam = {}
    for c in cells.values():
        fam.setdefault(family(c), []).append(c)
    rows = []
    for f, cs in sorted(fam.items()):
        lo = [c for c in cs if shape(c["id"])[2] <= 4]
        r_ttft = [c["hook"]["median_ttft_ms"] / c["measured"]["median_ttft_ms"] for c in lo]
        itl_lo = [c["hook_err"]["median_itl_ms"] for c in lo]
        gap = [c["hook_err"]["median_tpot_ms"] - c["hook_err"]["median_itl_ms"] for c in cs]
        md = lambda v: f"{st.median(v):+.2f}" if v else "-"
        rows.append((f, len(cs), md(r_ttft).lstrip("+"), md(itl_lo), md(gap),
                     md([c["hook_err"]["median_ttft_ms"] for c in cs]), md([c["baseline_err"]["median_ttft_ms"] for c in cs
                                                                            if c.get("baseline_err")])))
    return table(rows, ["family", "n", "TTFT hook/meas (c<=4)", "ITL err (c<=4)", "TPOT-ITL err", "TTFT err hook",
                        "TTFT err BLIS"])


def gains(before, after=None):
    base = medians(before)
    rows = []
    for key, layer, owner, sel, ms in MECH:
        cs = {k: c for k, c in before.items() if sel(c)}
        if not cs:
            continue
        g = []
        for s in SRC:
            for m in ms:
                tot = sum(abs(c["hook_err"][m]) for c in before.values() if c["source"] == s)
                part = sum(abs(c["hook_err"][m]) for c in cs.values() if c["source"] == s)
                if tot and part / tot >= 0.005:
                    g.append(f"{SRC[s]} {SHORT[m]} {100 * part / tot:.0f}%")
        rerun = ""
        if after and key.startswith("A1"):
            mixed = {k: (after[k] if k in after and k in cs else c) for k, c in before.items()}
            mr = medians(mixed)
            rerun = "; ".join(f"{SRC[s]} {SHORT[m]} {100 * base[(s, m)][0]:.1f}->{100 * mr[(s, m)][0]:.1f}"
                              for s in SRC for m in M if abs(base[(s, m)][0] - mr[(s, m)][0]) > 0.0005)
        srcs = sorted({SRC[c["source"]] for c in cs.values()})
        rows.append((key, layer, owner, f"{len(cs)} ({'/'.join(srcs)})", ", ".join(g) or "-", rerun or "-"))
    head = "\n".join(f"- {SRC[s]} {SHORT[m]}: {100 * base[(s, m)][0]:.1f}% (n={base[(s, m)][1]})" for s in SRC for m in M)
    return head, table(rows, ["mechanism", "layer", "owner", "cells", "share of sum |err| (ideal: all of it removed)",
                              "rerun (median |err| %, before->after)"])


def per_cell(before, after):
    rows = []
    for k in sorted(set(before) & set(after)):
        b, a = before[k]["hook_err"], after[k]["hook_err"]
        rows.append((k, *[f"{100 * b[m]:+.0f} -> {100 * a[m]:+.0f}" for m in M]))
    return table(rows, ["cell", "TTFT", "ITL", "TPOT", "tput"])


def main():
    ap = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    ap.add_argument("--before", required=True)
    ap.add_argument("--after")
    ap.add_argument("--md")
    ap.add_argument("--per-cell", action="store_true")
    a = ap.parse_args()
    before = load(a.before)
    after = load(a.after) if a.after else None
    head, g = gains(before, after)
    out = ["## Scored medians (before)", head, "", "## Step-kind signatures by family (before)", signatures(before), "",
           "## Mechanisms: counterfactual gains", g]
    if after:
        out += ["", "## Step-kind signatures by family (after)", signatures({**before, **after})]
        if a.per_cell:
            out += ["", "## Per cell, signed hook err % (before -> after)", per_cell(before, after)]
    text = "\n".join(out) + "\n"
    if a.md:
        open(a.md, "w").write(text)
    print(text)


if __name__ == "__main__":
    main()
