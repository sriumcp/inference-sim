#!/usr/bin/env python3
"""Round-4 cell lists (PREREG3.md). Metadata only: reads no measured value.

Inputs:
  - round-3 cells_dev.yaml / cells_heldout.yaml (metadata only; vLLM CI templates per model)
  - ~/.cache/blis-invariance/r4data/vllm-ci/perf_meta_h200.json (metadata-only rows)
  - ~/.cache/blis-invariance/r4data/sglang-nightly/<run>/<artifact>/a.zip, of which only
    commit_sha, branch, model, variant and (batch_size, input_len, output_len) are read
Run: python3 -I make_cells_r4.py   (writes cells_r4_dev.yaml, cells_r4_heldout.yaml)
"""
import collections, copy, glob, json, os, sys, zipfile

import yaml

HERE = os.path.dirname(os.path.abspath(__file__))
R4 = os.path.expanduser("~/.cache/blis-invariance/r4data")

# ---- split (PREREG3 section 3) ----
VLLM_HELDOUT = {"gemma-4-31b-it-fp8-dynamic", "kimi-k2.5", "qwen3.5-397b-a17b-fp8"}
VLLM_SUPPLEMENTARY_HELDOUT = {"glm-5.3-flash"}  # outside the +-300 window: not gated (PREREG3 3.1)
SGL_HELDOUT = {"glm-5.2-fp8", "minimax-m2.5"}

# vLLM commits in the +-300 window of the pin 3b3ffc977c2a (DATA_SURVEY_R4, V1)
VLLM_WINDOW = {"9bf39207": -230, "f8d35134": -148, "c0e35334": -96, "89994346": -62,
               "f07ca063": 61, "2ef14f90": 159, "b6ca270c": 187, "a7969e71": 276}
# GLM-5.3-Flash rows (V2): v0.36.0rc0..rc1
VLLM_V2 = {"89a179d9": 613, "5a6706eb": 696, "12454414": 816, "bbeefbde": 954, "9192bb29": 1008}

HF = {"gpt-oss-120b": "openai/gpt-oss-120b", "qwen3.5-397b-a17b-fp8": "Qwen/Qwen3.5-397B-A17B-FP8",
      "kimi-k2.5": "moonshotai/Kimi-K2.5",
      "nemotron-3-super-120b-a12b-fp8": "nvidia/NVIDIA-Nemotron-3-Super-120B-A12B-FP8",
      "gemma-4-31b-it-fp8-dynamic": "RedHatAI/gemma-4-31B-it-FP8-dynamic",
      "glm-5.1-fp8": "zai-org/GLM-5.1-FP8", "qwen3.8-flash-next-fp8": "Qwen/Qwen3.8-Flash-Next-FP8",
      "glm-5.3": "zai-org/GLM-5.3", "minimax-m2.5": "MiniMaxAI/MiniMax-M2.5",
      "minimax-m3": "MiniMaxAI/MiniMax-M3", "deepseek-v4-pro": "deepseek-ai/DeepSeek-V4-Pro",
      "glm-5.3-flash": "zai-org/GLM-5.3-Flash"}
ARCH = {"gpt-oss-120b": "MoE, GQA", "qwen3.5-397b-a17b-fp8": "MoE, hybrid GDN+GQA",
        "kimi-k2.5": "MoE, MLA", "nemotron-3-super-120b-a12b-fp8": "MoE, hybrid Mamba+GQA",
        "gemma-4-31b-it-fp8-dynamic": "dense, GQA", "glm-5.1-fp8": "MoE, sparse MLA (DSA)",
        "qwen3.8-flash-next-fp8": "MoE, hybrid GDN+sparse GQA", "glm-5.3": "MoE, sparse MLA (DSA)",
        "minimax-m2.5": "MoE, GQA", "minimax-m3": "MoE, GQA", "deepseek-v4-pro": "MoE, sparse MLA",
        "glm-5.3-flash": "MoE, sparse MLA", "glm-5.2-fp8": "MoE, sparse MLA (DSA)",
        "nemotron-3-super-120b-a12b-bf16": "MoE, hybrid Mamba+GQA", "glm-4.6": "MoE, GQA",
        "longcat-flash-lite-fp8": "MoE, MLA"}
ROUND3_OPENED = {"glm-5.3", "minimax-m2.5", "minimax-m3", "deepseek-v4-pro"}


def load(name):
    with open(os.path.join(HERE, name)) as f:
        return yaml.safe_load(f)


def vllm_cells():
    templates = {}
    for c in load("cells_dev.yaml") + load("cells_heldout.yaml"):
        if c["id"].startswith("ci-"):
            templates[c["model"]] = c  # any one commit's cell: settings are per model
    rows = json.load(open(os.path.join(R4, "vllm-ci/perf_meta_h200.json")))["rows"]
    by_model = collections.defaultdict(list)
    inv = {v: k for k, v in HF.items()}
    for r in rows:
        if (r["isl"], r["osl"], r["conc"]) != ("8192", "1024", "128") or r["model"] not in inv:
            continue
        m = inv[r["model"]]
        sha = r["image"].split(":")[1].split("-")[0]
        window = VLLM_V2 if m == "glm-5.3-flash" else VLLM_WINDOW
        if sha[:8] in window:
            by_model[m].append({"commit": sha, "distance_to_pin": window[sha[:8]],
                                "date": r["date"], "image": r["image"]})
    cells = []
    for m in sorted(by_model):
        if m == "glm-5.3-flash":
            t = copy.deepcopy(templates["glm-5.3"])
            t["model"] = m
            t["settings"].pop("max_model_len", None)
            t["settings"].pop("kv_cache_dtype", None)
            t["unexpressed"] = t["unexpressed"] + [
                "serve args from perf-eval a685abb workloads/glm_5_3_flash_h200.yaml; "
                "max_model_len and kv_cache_dtype not stated by the recipe (engine defaults)"]
        else:
            t = copy.deepcopy(templates[m])
        execs = collections.Counter(x["commit"] for x in by_model[m])
        tp = t["tp"]
        ep = "ep" if t.get("enable_expert_parallel") else ""
        dpx = f"dp{t['dp']}" if t.get("dp", 1) > 1 else ""
        t["id"] = f"r4-ci-{m}-tp{tp}{dpx}{ep}-8192x1024-c128"
        t["version"] = "0.35.0 pin 3b3ffc977c2a window" if m != "glm-5.3-flash" else "0.36.0rc0..rc1"
        held = m in VLLM_HELDOUT or m in VLLM_SUPPLEMENTARY_HELDOUT
        t["measured"] = {
            "source": "vllm-ci-perf",
            "hf_model": HF[m],
            "recipes": "vllm-project/perf-eval a685abb587da83c01640e06256ac1c67a8054cc7",
            "client": "vllm bench serve (same image), perf-eval lib/run_vllm_bench.sh",
            "repetitions_per_row": 3,
            "rows": sorted(by_model[m], key=lambda x: (x["distance_to_pin"], x["date"])),
            "commits": len(execs),
            "same_commit_repeats": {k[:12]: v for k, v in sorted(execs.items()) if v > 1},
        }
        t["split"] = {
            "role": ("heldout-supplementary" if m in VLLM_SUPPLEMENTARY_HELDOUT
                     else "heldout" if held else "dev"),
            "gated": m not in VLLM_SUPPLEMENTARY_HELDOUT,
            "architecture": ARCH[m],
            "rule": "whole model per engine, PREREG3 section 3",
        }
        if m in ROUND3_OPENED:
            t["split"]["note"] = "round-3 held-out values opened (results/baseline-heldout-r11a): dev only"
        cells.append(t)
    return cells


SGL_NIGHTLY = {"zai-org/GLM-5.2-FP8": "glm-5.2-fp8",
               "nvidia/NVIDIA-Nemotron-3-Super-120B-A12B-BF16": "nemotron-3-super-120b-a12b-bf16"}
SGL_TESTS = {"glm-5.2-fp8": "test/registered/e2e/models_large/test_glm52_fp8.py",
             "nemotron-3-super-120b-a12b-bf16":
                 "test/registered/e2e/models_large/test_nvidia_nemotron_3_super_nightly.py"}
# +-300 window of SGLang pin c4af57ff93f3 (DATA_SURVEY_R4, S1)
SGL_WINDOW = {"af80e8ce": -233, "0ebfaa35": -18, "c17042d2": 148, "7716b0de": 291, "31694664": None}
WEEKLY = [  # (model, variant, tp, dp, ep, dp_attention) from the weekly job's variant labels
    ("kimi-k2.5", "TP8", 8, 1, False, False), ("kimi-k2.5", "TP8+DP8", 8, 8, False, True),
    ("minimax-m2.5", "TP8+EP8", 8, 1, True, False),
    ("minimax-m2.5", "TP8+DP8+EP8+DPAttn", 8, 8, True, True),
    ("glm-4.6", "TP8", 8, 1, False, False), ("longcat-flash-lite-fp8", "TP8+EP8", 8, 1, True, False)]
WEEKLY_RUNS = [{"commit": "291fbfcc", "distance_to_pin": 917, "date": "2026-12-06",
                "run": 47586346680, "job": 145882332991},
               {"commit": "f157ba0e", "distance_to_pin": 1561, "date": "2026-12-12",
                "run": 49044372148, "job": 150858268262}]
STATIC_UNEXPRESSED = [
    "static batch (sglang.benchmark.one_batch_server at the run's commit): all bs requests sent at t0, "
    "fixed input_len/output_len, ignore_eos; untimed warm-up run first",
    "server args from the test file at the run's commit; resolved to BLIS fields by W5 before dev scoring"]


def static_cell(model, variant, tp, dp, ep, dpa, bs, source, rows, test, heldout, extra=None):
    c = {"id": f"r4-sgl-{source}-{model}-{variant.lower().replace('+', '-')}-bs{bs}-8192x512",
         "model": model, "engine": "sglang", "version": "1.0.0 (pin c4af57ff93f3, +-1 release)",
         "hardware": "h200", "gpus_per_node": 8, "tp": tp, "dp": dp,
         "enable_expert_parallel": ep, "enable_dp_attention": dpa,
         "workload": "static-batch", "batch_size": bs, "isl": 8192, "osl": 512,
         "arrivals": "all at t=0", "settings": {"variant": variant},
         "unexpressed": list(STATIC_UNEXPRESSED) + (extra or []),
         "measured": {"source": f"sglang-{source}", "test": test, "rows": rows,
                      "commits": len({r["commit"] for r in rows})},
         "split": {"role": "heldout" if heldout else "dev", "gated": True,
                   "architecture": ARCH[model], "rule": "whole model per engine, PREREG3 section 3",
                   "scored_when": "W5 static-batch driver lands"}}
    if model == "kimi-k2.5" and variant == "TP8":
        c["split"]["note"] = "bs 1/8/16 values at 291fbfcc seen during the survey: dev only"
    if model == "minimax-m2.5":
        c["split"]["note"] = "held out on SGLang; its vLLM CI values were opened in round 3 (separate engine)"
    if "MTP" in variant:
        c["unexpressed"].append("EAGLE steps 3, topk 1, 4 draft tokens; acceptance from the cell's own "
                                "logged acc_length, read by the scorer as an input (PREREG3 4.4)")
    return c


def sglang_cells():
    rows = collections.defaultdict(list)
    for z in sorted(glob.glob(os.path.join(R4, "sglang-nightly/*/*/a.zip"))):
        run, art = z.split("/")[-3:-1]
        with zipfile.ZipFile(z) as zf:
            for n in zf.namelist():
                if not n.endswith(".json"):
                    continue
                d = json.load(zf.open(n))
                sha = d["commit_sha"][:8]
                if sha not in SGL_WINDOW:
                    continue
                for r in d.get("results", []):
                    if "h200" not in str(r.get("gpu_config")) or r["model"] not in SGL_NIGHTLY:
                        continue
                    for b in r["benchmarks"]:  # only the shape keys are read
                        key = (SGL_NIGHTLY[r["model"]], r["variant"], b["batch_size"])
                        rows[key].append({"commit": d["commit_sha"], "branch": d.get("branch"),
                                          "distance_to_pin": SGL_WINDOW[sha],
                                          "run": int(run), "artifact": int(art)})
    cells = []
    for (m, v, bs), rs in sorted(rows.items()):
        dp = 8 if "DP8" in v else 1
        cells.append(static_cell(m, v, 8, dp, False, dp > 1, bs, "nightly",
                                 sorted(rs, key=lambda x: (x["distance_to_pin"] is None, x["distance_to_pin"] or 0, x["artifact"])),
                                 SGL_TESTS[m], m in SGL_HELDOUT,
                                 ["31694664 is on release/v1.0.0, 7 commits before the tag"]))
    for m, v, tp, dp, ep, dpa in WEEKLY:
        for bs in (1, 8, 16):
            cells.append(static_cell(m, v, tp, dp, ep, dpa, bs, "weekly", copy.deepcopy(WEEKLY_RUNS),
                                     ".github/workflows/weekly-test-nvidia.yml (8-gpu-h200 perf job)",
                                     m in SGL_HELDOUT,
                                     ["values only in job logs (no artifact); 2 commits, both between "
                                      "v1.0.0 and v1.0.1, outside +-300 (PREREG3 2.2)"]))
    return cells


def main():
    allc = vllm_cells() + sglang_cells()
    dev = [c for c in allc if c["split"]["role"] == "dev"]
    held = [c for c in allc if c["split"]["role"] != "dev"]
    hdr = "# Round-4 {} cells (PREREG3.md). Metadata only; generated by make_cells_r4.py.\n"
    for name, cs, kind in (("cells_r4_dev.yaml", dev, "development"),
                           ("cells_r4_heldout.yaml", held, "held-out (scored ONCE, after the freeze)")):
        with open(os.path.join(HERE, name), "w") as f:
            f.write(hdr.format(kind))
            yaml.safe_dump(cs, f, sort_keys=False, width=120)
    cnt = collections.Counter((c["engine"], c["measured"]["source"], c["split"]["role"]) for c in allc)
    for k, v in sorted(cnt.items()):
        print(*k, v)


if __name__ == "__main__":
    sys.exit(main())
