#!/usr/bin/env python3
"""W5: the SGLang static-batch dev cells' measured rows, in `blis score --measured`'s own form.

usage: sgl_rows.py CELLS_YAML DATA_DIR OUT_JSON

Reads only the *dev* SGLang cells of CELLS_YAML (a held-out cell is never opened) and, per row the
cell lists, the value of that exact case:
  - sglang-nightly: DATA_DIR/sglang-nightly/<run>/<artifact>/a.zip, consolidated-metrics-<run>.json,
    the result with gpu_config 8-gpu-h200, the cell's HF model and variant, and the benchmark with
    the cell's batch_size/input_len/output_len (substrate/ledger/sglangnightly reads the same form);
  - sglang-weekly: DATA_DIR/sglang-weekly/<run>/job_*.log, the `[METRIC] bench_<k>=<v> test=...
    labels={...}` lines the nightly runner prints (python/sglang/test/nightly_utils.py) whose labels
    are the cell's model, run_name (variant), batch size, lengths and gpu_config. The job is found by
    its lines, not by the cells file's job id.
Units are the tool's (PREREG3 2.2): last_ttft_s, latency_s (s), output/input_throughput (tok/s).
acc_length (tokens per verify, bonus included; -1 when not speculative) is carried as a metric the
scorer reads as the run's acceptance input (PREREG3 4.4); it is not scored.
No value is printed; the output is written under /tmp (X12: never committed).
"""
import glob, json, os, re, statistics, sys, zipfile
import yaml

HF = {  # catalog name -> the HF id the runs label
    "nemotron-3-super-120b-a12b-bf16": "nvidia/NVIDIA-Nemotron-3-Super-120B-A12B-BF16",
    "kimi-k2.5": "moonshotai/Kimi-K2.5",
    "glm-4.6": "zai-org/GLM-4.6",
    "longcat-flash-lite-fp8": "meituan-longcat/LongCat-Flash-Lite-FP8",
    # round 5: the round-4 held-out roles, dev from round 5
    "glm-5.2-fp8": "zai-org/GLM-5.2-FP8",
    "minimax-m2.5": "MiniMaxAI/MiniMax-M2.5",
    # amendment 3 hardware cells (cells_r4_hw_dev.yaml)
    "nemotron-3-super-120b-a12b-nvfp4": "nvidia/NVIDIA-Nemotron-3-Super-120B-A12B-NVFP4",
    "laguna-xs-2.1-nvfp4": "poolside/Laguna-XS-2.1-NVFP4",
    "inkling-nvfp4": "thinkingmachines/Inkling-NVFP4",
}


def gpu_config(c):
    """The runner's gpu_config label of the cell: the job named in measured.test ("4-gpu-b200 job",
    "weekly-test-8-gpu-b200 job", "8-gpu-h200 perf job"), else <gpus_per_node>-gpu-<hardware>."""
    m = re.search(r"(\d+-gpu-[a-z0-9]+)", str(c["measured"].get("test", "")))
    return m.group(1) if m else f"{c.get('gpus_per_node', 8)}-gpu-{c['hardware']}"
METRIC = re.compile(r"\[METRIC\] bench_(\w+)=(\S+) test=\S+ labels=(\{.*\})\s*$")
WEEKLY_KEYS = {"last_ttft": "last_ttft_s", "latency": "latency_s", "output_throughput": "output_throughput",
               "input_throughput": "input_throughput", "acc_length": "acc_length"}


def nightly_row(c, r, data):
    z = os.path.join(data, "sglang-nightly", str(r["run"]), str(r["artifact"]), "a.zip")
    with zipfile.ZipFile(z) as zf:
        name = [n for n in zf.namelist() if n.endswith(".json")][0]
        doc = json.loads(zf.read(name))
    if not doc.get("commit_sha", "").startswith(r["commit"][:8]):
        raise SystemExit(f"{c['id']}: artifact {z} is commit {doc.get('commit_sha')}, the cell says {r['commit']}")
    hits = []
    for res in doc["results"]:
        if res["gpu_config"] != gpu_config(c) or res["model"] != HF[c["model"]] or res["variant"] != c["settings"]["variant"]:
            continue
        for b in res["benchmarks"]:
            if (b["batch_size"], b["input_len"], b["output_len"]) == (c["batch_size"], c["isl"], c["osl"]):
                hits.append(b)
    if len(hits) != 1:
        raise SystemExit(f"{c['id']}: {len(hits)} benchmark rows in {z}")
    b = hits[0]
    return {"last_ttft_s": b["ttft_ms"] / 1e3, "latency_s": b["latency_ms"] / 1e3,
            "output_throughput": b["output_throughput"], "input_throughput": b["input_throughput"],
            "acc_length": b.get("acc_length")}


def weekly_row(c, r, data):
    got = {}
    logs = sorted(glob.glob(os.path.join(data, "sglang-weekly", str(r["run"]), "job_*.log")))
    # B200/B300 weekly jobs are kept apart, one log per job (the survey's bw-sglang directory)
    logs += sorted(glob.glob(os.path.join(data, "bw-sglang", "job_%s.log" % r.get("job"))))
    for log in logs:
        with open(log, errors="replace") as f:
            for line in f:
                m = METRIC.search(line)
                if not m or m.group(1) not in WEEKLY_KEYS:
                    continue
                lab = json.loads(m.group(3))
                # The weekly runner labels a non-speculative variant "<variant>+none" for some tests.
                run_name = re.sub(r"\+none$", "", str(lab.get("run_name")))
                if (lab.get("model"), run_name, lab.get("batch_size"), lab.get("input_len"), lab.get("output_len"),
                        lab.get("gpu_config")) != (HF[c["model"]], c["settings"]["variant"], c["batch_size"], c["isl"], c["osl"], gpu_config(c)):
                    continue
                k = WEEKLY_KEYS[m.group(1)]
                if k in got:
                    raise SystemExit(f"{c['id']}: {k} twice in run {r['run']}")
                got[k] = float(m.group(2))
    if set(got) != set(WEEKLY_KEYS.values()):
        raise SystemExit(f"{c['id']}: run {r['run']} has {sorted(got)}")
    return got


def main():
    cells_path, data, out = sys.argv[1:4]
    cells = yaml.safe_load(open(cells_path))
    doc = {"cells": {}}
    for c in cells:
        if c.get("engine") != "sglang" or c["split"]["role"] != "dev":
            continue
        src = c["measured"]["source"]
        rows, seen = [], set()
        for r in c["measured"]["rows"]:
            key = (str(r["run"]), str(r.get("artifact", r.get("job"))))
            if key in seen:  # a row listed twice
                continue
            seen.add(key)
            vals = nightly_row(c, r, data) if src.startswith("sglang-nightly") else weekly_row(c, r, data)
            rows.append({"commit": r["commit"][:12], "date": str(r.get("date", "")), "metrics": vals})
        doc["cells"][c["id"]] = rows
    with open(out, "w") as f:
        json.dump(doc, f, indent=1, sort_keys=True)
    print(f"{len(doc['cells'])} cells, {sum(len(v) for v in doc['cells'].values())} rows -> {out}")


if __name__ == "__main__":
    main()
