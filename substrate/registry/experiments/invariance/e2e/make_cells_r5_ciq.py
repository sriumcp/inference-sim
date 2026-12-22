#!/usr/bin/env python3
"""Round-5 ConfigIQ development cells (PREREG4 section 2). Metadata only: reads no measured value.

Input: the committed ledger's configiq unit list (substrate/catalog/ledger/units/configiq.jsonl.gz), whose
units are the revision 9a3f3cc summary rows of the three H200 development pairs, by identifying fields
(the recorded runtime_args and env_vars among them). Nothing is read from the dataset's files.
Run: python3 -I make_cells_r5_ciq.py        (writes cells_r5_ciq_dev.yaml)

One cell per unit: a GuideLLM concurrent run of one configuration at one concurrency, replayed closed-loop
with constant nominal lengths. Each recorded launch setting becomes a cell setting, named by vLLM's own
argument; the scorer classifies each against the engine's field list (expressed, or irrelevant with the
field list's evidence), and derived_settings.yaml classifies the ones the port has no field for, by code
analysis. A unit whose isl or osl is 0 states no workload and has no cell (counted in the output). A workload shape this cell form cannot state (multi-turn, shared prefix) is built as a cell
that derived_settings.yaml marks not scoreable, with its reason, so the coverage gap is counted.
"""
import collections, gzip, json, os, re, sys

HERE = os.path.dirname(os.path.abspath(__file__))
UNITS = os.path.join(HERE, "..", "..", "..", "..", "catalog", "ledger", "units", "configiq.jsonl.gz")

# pair id -> the catalog's model name
MODEL = {"deepseek_ai_deepseek_v4_pro__h200": "deepseek-v4-pro",
         "google_gemma_4_31b_it__h200": "gemma-4-31b-it",
         "nvidia_nvidia_nemotron_3_super_120b_a12b_fp8__h200": "nemotron-3-super-120b-a12b-fp8"}
SHORT = {"deepseek-v4-pro": "dsv4pro", "gemma-4-31b-it": "gemma31b", "nemotron-3-super-120b-a12b-fp8": "nemo120b"}

# recorded runtime_args (vLLM CLI names) -> (cell setting, value coercion). tensor-parallel-size is the cell's
# tp and enable-expert-parallel its enable_expert_parallel; both are checked, not duplicated.
SETTING = {
    "gpu-memory-utilization": ("gpu_memory_utilization", float),
    "kv-cache-dtype": ("kv_cache_dtype", str),
    "max-model-len": ("max_model_len", int),
    "dtype": ("dtype", str),
    "trust-remote-code": ("trust_remote_code", lambda v: v == "True"),
    "uvicorn-log-level": ("uvicorn_log_level", str),
    "reasoning-parser": ("reasoning_parser", str),
    "tool-call-parser": ("tool_call_parser", str),
    "enable-auto-tool-choice": ("enable_auto_tool_choice", lambda v: v == "True"),
    "tokenizer-mode": ("tokenizer_mode", str),
    "enable-prefix-caching": ("enable_prefix_caching", lambda v: v == "True"),
    "no-enable-prefix-caching": ("enable_prefix_caching", lambda v: v != "True"),
    "no-enable-log-requests": ("enable_log_requests", lambda v: v != "True"),
    "disable-log-requests": ("disable_log_requests", lambda v: v == "True"),
}


def cell_for(u):
    idt = u["identity"]
    pair = idt["pair_id"]
    model = MODEL[pair]
    ver = idt["version"]
    m = re.fullmatch(r"vLLM-(\d+\.\d+\.\d+)", ver)
    if not m:
        raise SystemExit("version %r is not a plain upstream release label" % ver)
    ver = m.group(1)
    tp = idt["tp"]
    args = json.loads(idt["runtime_args"] or "{}")
    if json.loads(idt["env_vars"] or "{}"):
        raise SystemExit("unit %s records env_vars: translate them before building cells" % u["unit_id"])
    settings, ep = {}, False
    for k, v in sorted(args.items()):
        if k == "tensor-parallel-size":
            if int(v) != tp:
                raise SystemExit("unit %s: tensor-parallel-size %s but tp %s" % (u["unit_id"], v, tp))
        elif k == "enable-expert-parallel":
            ep = v == "True"
        elif k in SETTING:
            name, conv = SETTING[k]
            settings[name] = conv(v)
        else:
            raise SystemExit("unit %s: runtime_args %r has no translation: add it to SETTING with its source" % (u["unit_id"], k))
    dp, pp = idt["dp"] or 1, idt["pp"] or 1
    conc, isl, osl = idt["concurrency"], idt["isl"], idt["osl"]
    turns, ptok, pcount = idt["turns"], idt["prefix_tokens"], idt["prefix_count"]
    shape = ""
    if turns and turns > 1:
        shape = "-mt%d" % turns
    elif ptok:
        shape = "-pfx%dx%d" % (ptok, pcount or 0)
    cid = "r5ciq-%s-v%s-tp%d-%dx%d-c%d%s-%s" % (SHORT[model], ver, tp, isl, osl, conc, shape, u["unit_id"][:8])
    unexpressed = [
        "guidellm client: GuideLLM %s concurrent profile; duration, warm-up and ramp-up are not recorded in the dataset" % idt["guidellm_version"],
        "client lengths: nominal isl %d / osl %d, request type %s" % (isl, osl, idt["request_type"] or "unrecorded"),
        "engine defaults of vLLM %s differ from the pin's for every knob the run did not state" % ver,
    ]
    cell = {
        "id": cid, "model": model, "engine": "vllm", "version": ver, "hardware": "h200", "gpus_per_node": 8,
        "tp": tp, "dp": dp, "pp": pp, "enable_expert_parallel": ep,
        "isl": isl, "osl": osl, "concurrency": conc, "num_prompts": max(25, 10 * conc),
        "seed": 0, "lengths": "constant", "warmup": "none", "gpus": tp * dp * pp,
        "settings": settings, "env": {}, "unexpressed": unexpressed,
        "measured": {
            "source": "configiq", "client": "GuideLLM %s" % idt["guidellm_version"],
            "records": [x["record"] for x in u["measurements"]],
            "ledger_units": [u["unit_id"]], "ledger_role_key12": u["role_key"][:12],
            "ledger_role": "dev (round 5, PREREG4 section 2)",
            "image": "vLLM-%s (upstream release label; the dataset records no image)" % ver,
        },
        "split": {"role": "dev", "gated": True, "family": model},
    }
    return cid, cell


def main():
    cells, notbuilt = {}, {}
    for line in gzip.open(UNITS, "rt"):
        u = json.loads(line)
        idt = u["identity"]
        if idt["pair_id"] not in MODEL:
            raise SystemExit("unit %s is of pair %s, not a round-5 development pair" % (u["unit_id"], idt["pair_id"]))
        if idt["measurement_kind"] != "aggregate":
            raise SystemExit("unit %s is not a summary row" % u["unit_id"])
        if not idt["isl"] or not idt["osl"]:
            notbuilt[u["unit_id"]] = "isl %s, osl %s: the workload is not stated" % (idt["isl"], idt["osl"])
            continue
        cid, c = cell_for(u)
        if cid in cells:
            raise SystemExit("duplicate cell id " + cid)
        cells[cid] = c
    order = sorted(cells)
    import yaml
    with open(os.path.join(HERE, "cells_r5_ciq_dev.yaml"), "w") as f:
        f.write("# Round-5 development cells: ConfigIQ revision 9a3f3cc, H200 pairs deepseek-v4-pro, gemma-4-31b-it and\n"
                "# nemotron-3-super-120b-a12b-fp8 (PREREG4 section 2). Metadata only; generated by make_cells_r5_ciq.py.\n")
        yaml.safe_dump([cells[k] for k in order], f, sort_keys=False, width=120)
    by = collections.Counter(c["model"] for c in cells.values())
    print(len(cells), "cells", dict(by), "; no cell for %d units:" % len(notbuilt), dict(collections.Counter(notbuilt.values())))


if __name__ == "__main__":
    main()
