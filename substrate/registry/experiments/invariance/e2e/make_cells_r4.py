#!/usr/bin/env python3
"""Round-4 cell lists (PREREG3.md). Metadata only: reads no measured value.

Inputs:
  - round-3 cells_dev.yaml / cells_heldout.yaml (metadata only; vLLM CI templates per model)
  - ~/.cache/blis-invariance/r4data/vllm-ci/perf_meta_h200.json (metadata-only rows)
  - ~/.cache/blis-invariance/r4data/sglang-nightly/<run>/<artifact>/a.zip, of which only
    commit_sha, branch, model, variant and (batch_size, input_len, output_len) are read
Run: python3 -I make_cells_r4.py        (writes cells_r4_dev.yaml, cells_r4_heldout.yaml)
     python3 -I make_cells_r4.py --hw   (writes cells_r4_hw_dev.yaml, cells_r4_hw_heldout.yaml:
                                         PREREG3 amendment 3, H100 and B200)
--hw inputs, metadata only (DATA_SURVEY_R4_HW.md):
  - ~/.cache/blis-invariance/r4data/hw-vllm-ci/meta.json (allowlisted metadata columns only)
  - the same SGLang nightly zips, of which only commit_sha, gpu_config, model, variant and batch_size
    are read
  - SGLang weekly and H100 job identities from the survey's job lists (job logs are not read)
"""
import collections, copy, glob, hashlib, json, math, os, re, sys, zipfile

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
        # perf-eval a685abb workloads/*_h200.yaml vllm_bench.configs[8k-in-1k-out]: num_warmups 128, repetitions 3
        t["num_warmups"], t["repetitions"] = 128, 3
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


# ================================================================================================
# PREREG3 amendment 3: H100 and B200 (metadata only; no measured value is read)
# ================================================================================================
# Split rule (amendment 3, section A3.5), per engine, by model family:
#   family = catalog id minus a trailing precision suffix
#   1. a family held out on that engine in PREREG3 (H200) is held out here (inherited);
#   2. a family that was dev on that engine in PREREG3, opened in round 3, or exposed, is dev;
#   3. the remaining (new) families are ordered by sha256("PREREG3-A3:<engine>:<family>") and the
#      first ceil(n/2) are held out.
PRECISION_SUFFIX = re.compile(r"-(fp8-dynamic|fp8|nvfp4|mxfp8|fp4|bf16)$")
H200_HELDOUT_FAMILIES = {"vllm": {"gemma-4-31b-it", "kimi-k2.5", "qwen3.5-397b-a17b", "glm-5.3-flash"},
                         "sglang": {"glm-5.2", "minimax-m2.5"}}
H200_DEV_FAMILIES = {"vllm": {"gpt-oss-120b", "glm-5.1", "nemotron-3-super-120b-a12b", "qwen3.8-flash-next",
                              "glm-5.3", "minimax-m2.5", "minimax-m3", "deepseek-v4-pro"},
                     "sglang": {"nemotron-3-super-120b-a12b", "kimi-k2.5", "glm-4.6", "longcat-flash-lite"}}
SPLIT_SALT = "PREREG3-A3"


def family(model):
    return PRECISION_SUFFIX.sub("", model)


def hw_split(cells):
    """Assign split.role per amendment 3, section A3.5. Returns the decision table."""
    table = {}
    for eng in ("vllm", "sglang"):
        fams = sorted({family(c["model"]) for c in cells if c["engine"] == eng and c["hardware"] == "b200"})
        new = [f for f in fams if f not in H200_HELDOUT_FAMILIES[eng] and f not in H200_DEV_FAMILIES[eng]]
        ranked = sorted(new, key=lambda f: hashlib.sha256(f"{SPLIT_SALT}:{eng}:{f}".encode()).hexdigest())
        held_new = set(ranked[:math.ceil(len(ranked) / 2)])
        for f in fams:
            if f in H200_HELDOUT_FAMILIES[eng]:
                table[(eng, f)] = ("heldout", "inherited: held out on this engine in PREREG3 section 3")
            elif f in H200_DEV_FAMILIES[eng]:
                table[(eng, f)] = ("dev", "inherited: dev on this engine in PREREG3 section 3")
            else:
                h = hashlib.sha256(f"{SPLIT_SALT}:{eng}:{f}".encode()).hexdigest()
                table[(eng, f)] = ("heldout" if f in held_new else "dev",
                                   f"new family; sha256 rank {ranked.index(f) + 1} of {len(ranked)} "
                                   f"({h[:12]}); first ceil(n/2) held out")
    for c in cells:
        if c["hardware"] != "b200":
            continue
        role, why = table[(c["engine"], family(c["model"]))]
        c["split"]["role"] = role
        c["split"]["family"] = family(c["model"])
        c["split"]["rule"] = "PREREG3 amendment 3, A3.5: " + why
    return table


# B200 vLLM CI commits within +-300 of the pin (DATA_SURVEY_R4_HW 1.2)
VLLM_B200_WINDOW = {"89994346": -62, "f07ca063": 61, "2ef14f90": 159, "b6ca270c": 187, "a7969e71": 276}
# (catalog model, HF id, tp, ep, concurrency, num_prompts, prefix cache, architecture, MTP)
VLLM_B200 = [
    ("gpt-oss-120b", "openai/gpt-oss-120b", 1, False, 128, 512, False, "MoE, GQA", None),
    ("minimax-m3-nvfp4", "nvidia/MiniMax-M3-NVFP4", 2, False, 16, 512, None, "MoE, GQA", None),
    ("qwen3.5-397b-a17b-nvfp4", "nvidia/Qwen3.5-397B-A17B-NVFP4", 8, True, 128, 256, True,
     "MoE, hybrid GDN+GQA", None),
    ("qwen3.8-flash-next-fp8", "Qwen/Qwen3.8-Flash-Next-FP8", 4, True, 128, 256, None,
     "MoE, hybrid GDN+sparse GQA", 2)]


def vllm_b200_cells():
    rows = json.load(open(os.path.join(R4, "hw-vllm-ci/meta.json")))["rows"]
    cells = []
    for m, hf, tp, ep, conc, n, pc, arch, mtp in VLLM_B200:
        rs = []
        for r in rows:
            if (r["model"], r["device"], r["isl"], r["osl"], r["conc"]) != (hf, "b200", "8192", "1024", str(conc)):
                continue
            sha = r["image"].split(":")[1].split("-")[0]
            if sha[:8] in VLLM_B200_WINDOW:
                rs.append({"commit": sha, "distance_to_pin": VLLM_B200_WINDOW[sha[:8]], "date": r["date"],
                           "image": r["image"]})
        rs.sort(key=lambda x: (x["distance_to_pin"], x["date"]))
        execs = collections.Counter(x["commit"] for x in rs)
        settings = {"enable_prefix_caching": pc} if pc is not None else {}
        unexp = ["serve args, env and repetitions from perf-eval a685abb workloads/*_b200.yaml for this model; "
                 "resolved to BLIS fields from the recipe (configuration, not values) before dev scoring",
                 "3 repetitions on one server, reported value = per-metric median (PREREG3 4.3)"]
        if mtp:
            unexp.append(f"MTP k={mtp}; acceptance not in the API: weight-0 MTP stratum (PREREG3 4.4)")
        cells.append({
            "id": f"r4hw-ci-b200-{m}-tp{tp}{'ep' if ep else ''}-8192x1024-c{conc}",
            "model": m, "engine": "vllm", "version": "0.35.0 pin 3b3ffc977c2a window",
            "hardware": "b200", "gpus_per_node": 8, "tp": tp, "dp": 1, "enable_expert_parallel": ep,
            "isl": 8192, "osl": 1024, "concurrency": conc, "num_prompts": n, "gpus": tp,
            "settings": settings, "unexpressed": unexp,
            "measured": {"source": "vllm-ci-perf-b200", "hf_model": hf,
                         "recipes": "vllm-project/perf-eval a685abb587da83c01640e06256ac1c67a8054cc7",
                         "repetitions_per_row": 3, "rows": rs, "commits": len(execs),
                         "same_commit_repeats": {k[:12]: v for k, v in sorted(execs.items()) if v > 1}},
            "split": {"role": None, "gated": mtp is None, "architecture": arch,
                      **({"stratum": "mtp-unknown-acceptance (weight 0)"} if mtp else {})}})
    return cells


SGL_B200_NIGHTLY = {"nvidia/NVIDIA-Nemotron-3-Super-120B-A12B-BF16": ("nemotron-3-super-120b-a12b-bf16",
                                                                      "MoE, hybrid Mamba+GQA"),
                    "nvidia/NVIDIA-Nemotron-3-Super-120B-A12B-NVFP4": ("nemotron-3-super-120b-a12b-nvfp4",
                                                                       "MoE, hybrid Mamba+GQA"),
                    "thinkingmachines/Inkling-NVFP4": ("inkling-nvfp4", "see catalog graph"),
                    "zai-org/GLM-5.2-FP8": ("glm-5.2-fp8", "MoE, sparse MLA (DSA)"),
                    "poolside/Laguna-S-2.1-NVFP4": ("laguna-s-2.1-nvfp4", "see catalog graph"),
                    "poolside/Laguna-XS-2.1-NVFP4": ("laguna-xs-2.1-nvfp4", "see catalog graph")}
B200_GPU_CONFIGS = {"8-gpu-b200": 8, "4-gpu-b200": 4}   # 4-gpu-gb300 is excluded (amendment 3, A3.6)
# B200 weekly (job logs; labels confirmed from [METRIC] label fields only):
# (model, variant, tp, dp, ep, dp_attention, architecture)
WEEKLY_B200 = [
    ("glm-4.6", "TP8", 8, 1, False, False, "MoE, GQA"),
    ("kimi-k2.5", "TP8", 8, 1, False, False, "MoE, MLA"),
    ("kimi-k2.5", "TP8+DP8", 8, 8, False, True, "MoE, MLA"),
    ("minimax-m2.5", "TP8+EP8", 8, 1, True, False, "MoE, GQA"),
    ("minimax-m2.5", "TP8+DP8+EP8+DPAttn", 8, 8, True, True, "MoE, GQA"),
    ("mistral-large-3-675b-instruct-2512", "TP8", 8, 1, False, False, "see catalog graph"),
    ("mistral-large-3-675b-instruct-2512", "TP8+MTP", 8, 1, False, False, "see catalog graph"),
    ("mistral-large-3-675b-instruct-2512-nvfp4", "NVFP4", 8, 1, False, False, "see catalog graph")]
WEEKLY_B200_RUNS = [{"commit": "291fbfcc", "distance_to_pin": 917, "date": "2026-12-06",
                     "run": 47586346680, "job": 145882332932},
                    {"commit": "f157ba0e", "distance_to_pin": 1561, "date": "2026-12-12",
                     "run": 49044372148, "job": 150858268300}]


def hw_static_cell(hw, model, variant, tp, dp, ep, dpa, bs, isl, osl, source, rows, test, arch, gpn, extra=None):
    c = {"id": f"r4hw-sgl-{hw}-{source}-{model}-{variant.lower().replace('+', '-')}-bs{bs}-{isl}x{osl}",
         "model": model, "engine": "sglang", "version": "1.0.0 (pin c4af57ff93f3, +-1 release)",
         "hardware": hw, "gpus_per_node": gpn, "tp": tp, "dp": dp,
         "enable_expert_parallel": ep, "enable_dp_attention": dpa,
         "workload": "static-batch", "batch_size": bs, "isl": isl, "osl": osl,
         "arrivals": "all at t=0", "settings": {"variant": variant},
         "unexpressed": list(STATIC_UNEXPRESSED) + (extra or []),
         "measured": {"source": f"sglang-{source}-{hw}", "test": test, "rows": rows,
                      "commits": len({r["commit"] for r in rows})},
         "split": {"role": None, "gated": True, "architecture": arch, "scored_when": "W5 static-batch driver lands"}}
    if "MTP" in variant:
        c["unexpressed"].append("EAGLE/MTP draft settings from the test file; acceptance from the cell's own logged "
                                "acc_length, read by the scorer as an input (PREREG3 4.4)")
    return c


def sglang_b200_cells():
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
                    g = str(r.get("gpu_config"))
                    if g not in B200_GPU_CONFIGS or r["model"] not in SGL_B200_NIGHTLY:
                        continue
                    for b in r["benchmarks"]:  # only the shape key is read
                        key = (g, r["model"], r["variant"], b["batch_size"])
                        rows[key].append({"commit": d["commit_sha"], "branch": d.get("branch"),
                                          "distance_to_pin": SGL_WINDOW[sha], "run": int(run), "artifact": int(art)})
    cells = []
    for (g, hf, v, bs), rs in sorted(rows.items()):
        m, arch = SGL_B200_NIGHTLY[hf]
        tp = int(re.match(r"TP(\d+)", v).group(1))
        dp = int(re.search(r"DP(\d+)", v).group(1)) if "DP" in v else 1
        cells.append(hw_static_cell("b200", m, v, tp, dp, False, dp > 1, bs, 8192, 512, "nightly",
                                    sorted(rs, key=lambda x: (x["distance_to_pin"] is None, x["distance_to_pin"] or 0,
                                                              x["artifact"])),
                                    f"nightly consolidated-metrics, {g} job; test file resolved at W5 from the "
                                    "workflow at the run's commit", arch, B200_GPU_CONFIGS[g],
                                    ["31694664 is on release/v1.0.0, 7 commits before the tag; uploaded twice "
                                     "(same-commit pair, F1)"]))
    for m, v, tp, dp, ep, dpa, arch in WEEKLY_B200:
        extra = ["values only in job logs (no artifact); 2 commits, both between v1.0.0 and v1.0.1, "
                 "outside +-300 (PREREG3 2.2)"]
        if v == "NVFP4":
            extra.append("variant label names no parallelism: TP8 on the 8-gpu-b200 job assumed; resolved from the "
                         "test file at W5")
        if m == "kimi-k2.5":
            extra.append("same workflow run (47586346680) as the exposed H200 Kimi-K2.5 TP8 row: dev only")
        for bs in (1, 8, 16):
            cells.append(hw_static_cell("b200", m, v, tp, dp, ep, dpa, bs, 8192, 512, "weekly",
                                        copy.deepcopy(WEEKLY_B200_RUNS),
                                        ".github/workflows/weekly-test-nvidia.yml (weekly-test-8-gpu-b200 job)",
                                        arch, 8, extra))
    return cells


# H100 (amendment 3, A3.2): SGLang only, +-1 release, every cell a held-out DIAGNOSTIC (not gated)
H100_NIGHTLY_RUNS = [  # (commit, distance, date, run, 1-gpu-large job with the Llama pair, 2-gpu-large Mixtral job)
    ("4d2b0aea4a", 891, "2026-12-05", 47528535706, 145700537750, 145700537697),
    ("bdb329b616", 1064, "2026-12-07", 47837992059, 146694274783, 146694274993),
    ("f0707d2d2e", 1259, "2026-12-09", 48320101366, 148360544002, 148360543983),
    ("a9e4548768", 1468, "2026-12-11", 48799079738, 150032249400, 150032249060),
    ("ab05fea254", 1601, "2026-12-13", 49119266302, None, 151096810074),
    ("5cd87a12cb", 1792, "2026-12-15", 49558878812, 152593284446, 152593284604)]
H100_WEEKLY_RUNS = [{"commit": "291fbfccf2", "distance_to_pin": 917, "date": "2026-12-06",
                     "run": 47586346680, "job": 145882332868},
                    {"commit": "f157ba0e4b", "distance_to_pin": 1561, "date": "2026-12-12",
                     "run": 49044372148, "job": 150858268190}]
H100_DIAG = {"role": "heldout-diagnostic", "gated": False,
             "rule": "PREREG3 amendment 3, A3.2: every H100 e2e cell is a held-out diagnostic, scored once"}


def h100_cells():
    cells = []

    def rows_for(idx):
        return [{"commit": c, "distance_to_pin": d, "date": dt, "run": run, "job": jobs[idx]}
                for c, d, dt, run, *jobs in H100_NIGHTLY_RUNS if jobs[idx] is not None]
    serving = [
        ("llama-3.1-8b-instruct", 1, "test_offline_throughput_default", "offline", 500, "inf", 0, "dense, GQA",
         "test/registered/basic_perf/ (TestServingThroughput)"),
        ("llama-3.1-8b-instruct", 1, "test_online_latency_default", "online", 100, "poisson 1/s", 0, "dense, GQA",
         "test/registered/basic_perf/ (TestServingLatency)"),
        ("mixtral-8x7b-v0.1", 2, "test_moe_offline_throughput_default", "offline", 300, "inf", 1, "MoE, GQA",
         "test/registered/basic_perf/ (TestMoEThroughput)")]
    for m, tp, test, kind, n, rate, idx, arch, f in serving:
        cells.append({
            "id": f"r4hw-sgl-h100-nightly-{m}-tp{tp}-{kind}-random-4096x2048-n{n}",
            "model": m, "engine": "sglang", "version": "1.0.0 line (pin c4af57ff93f3, +-1 release only)",
            "hardware": "h100", "gpus_per_node": tp, "tp": tp, "dp": 1, "workload": "serving",
            "isl": 4096, "osl": 2048, "num_prompts": n, "request_rate": rate, "settings": {},
            "unexpressed": ["sglang.bench_serving random dataset with run_bench_server_traffic defaults at the "
                            "run's commit (range ratio, seed, warm-up) resolved from source before scoring",
                            "server args from the test file at the run's commit"] +
                           (["catalog graph mixtral-8x7b-v0.1 stands for Mixtral-8x7B-Instruct-v0.1 "
                             "(same architecture; weights do not enter timing)"] if "mixtral" in m else []),
            "measured": {"source": "sglang-nightly-h100", "test": f"{f}::{test}", "rows": rows_for(idx),
                         "commits": len(rows_for(idx))},
            "split": dict(H100_DIAG, architecture=arch)})
    cells.append({
        "id": "r4hw-sgl-h100-nightly-mixtral-8x7b-v0.1-tp2-bs1-256x256",
        "model": "mixtral-8x7b-v0.1", "engine": "sglang", "version": "1.0.0 line (pin c4af57ff93f3, +-1 release only)",
        "hardware": "h100", "gpus_per_node": 2, "tp": 2, "dp": 1, "workload": "static-batch", "batch_size": 1,
        "isl": 256, "osl": 256, "arrivals": "all at t=0", "settings": {},
        "unexpressed": list(STATIC_UNEXPRESSED) + ["catalog graph mixtral-8x7b-v0.1 stands for Mixtral-8x7B-Instruct-v0.1"],
        "measured": {"source": "sglang-nightly-h100",
                     "test": "test/registered/basic_perf/ (TestMoEThroughput)::test_moe_tp2_bs1",
                     "rows": rows_for(1), "commits": len(rows_for(1))},
        "split": dict(H100_DIAG, architecture="MoE, GQA")})
    for bs in (1, 8, 16, 64):
        cells.append({
            "id": f"r4hw-sgl-h100-weekly-llama-3.1-8b-instruct-tp1-bs{bs}-4096x512",
            "model": "llama-3.1-8b-instruct", "engine": "sglang",
            "version": "1.0.0 line (pin c4af57ff93f3, +-1 release only)", "hardware": "h100", "gpus_per_node": 1,
            "tp": 1, "dp": 1, "workload": "static-batch", "batch_size": bs, "isl": 4096, "osl": 512,
            "arrivals": "all at t=0", "settings": {},
            "unexpressed": list(STATIC_UNEXPRESSED) + (["the first of the test's two bs-1 runs is its warm-up and is "
                                                        "not a cell row"] if bs == 1 else []),
            "measured": {"source": "sglang-weekly-h100",
                         "test": "test/registered/perf/models/test_text_models_perf.py::test_server_batch",
                         "rows": copy.deepcopy(H100_WEEKLY_RUNS), "commits": 2},
            "split": dict(H100_DIAG, architecture="dense, GQA")})
    return cells


def main_hw():
    b200 = vllm_b200_cells() + sglang_b200_cells()
    table = hw_split(b200)
    allc = b200 + h100_cells()
    dev = [c for c in allc if c["split"]["role"] == "dev"]
    held = [c for c in allc if c["split"]["role"] != "dev"]
    hdr = "# Round-4 H100/B200 {} cells (PREREG3 amendment 3). Metadata only; generated by make_cells_r4.py --hw.\n"
    for name, cs, kind in (("cells_r4_hw_dev.yaml", dev, "development"),
                           ("cells_r4_hw_heldout.yaml", held, "held-out (scored ONCE, after the freeze)")):
        with open(os.path.join(HERE, name), "w") as f:
            f.write(hdr.format(kind))
            yaml.safe_dump(cs, f, sort_keys=False, width=120)
    for k, v in sorted(table.items()):
        print("split", *k, *v)
    cnt = collections.Counter((c["hardware"], c["engine"], c["measured"]["source"], c["split"]["role"]) for c in allc)
    for k, v in sorted(cnt.items()):
        print(*k, v)


if __name__ == "__main__":
    sys.exit(main_hw() if "--hw" in sys.argv[1:] else main())
