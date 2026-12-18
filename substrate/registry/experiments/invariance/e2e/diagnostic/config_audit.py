#!/usr/bin/env python3
"""Configuration-only audit of e2e cells against the real runs' recorded configuration (CONFIG_AUDIT.md).

NEVER reads a metric. Inputs (all paths are arguments; run with python -I from outside the data dirs):
  cells files (metadata only); InferenceX reproduce records, parsed with an object hook that drops every
  metric-like key before anything reads it, and of which only config / run / logs.engine.engine_args are
  used; the InferenceX repo (launch scripts and client at each run's head_sha); the perf-eval repo
  (H200 recipes). It prints one JSON document: per cell, every checked field with its real value, its
  source, the cells-file value, and "ok" / "MISMATCH".

usage: config_audit.py --cells A.yaml [B.yaml] --reproduce-dir DIR --inferencex-repo DIR --perf-eval-repo DIR
"""
import argparse, functools, json, os, re, shlex, subprocess, yaml

METRIC = re.compile(r"(ttft|tpot|itl|e2el|tput|throughput|latency|metric|intvty|median|mean|p\d\d|std_|goodput|duration)", re.I)
ALLOWED_TOP = {"id", "config", "run", "logs"}


def no_metrics(pairs):
    return {k: v for k, v in pairs if not METRIC.search(k)}


def load_repro(d, rid):
    rec = json.load(open(os.path.join(d, f"reproduce_{rid}.json")), object_pairs_hook=no_metrics)
    assert set(rec) <= ALLOWED_TOP, set(rec) - ALLOWED_TOP
    return {"config": rec["config"], "run": rec["run"], "engine_args": rec["logs"]["engine"]["engine_args"]["args"]}


@functools.lru_cache(maxsize=None)
def git_show(repo, sha, path):
    p = subprocess.run(["git", "-C", repo, "show", f"{sha}:{path}"], capture_output=True, text=True)
    return p.stdout if p.returncode == 0 else None


SCRIPTS = {"gpt-oss-120b": ["benchmarks/single_node/gptoss_fp4_h200.sh", "benchmarks/single_node/fixed_seq_len/gptoss_fp4_h200.sh"],
           "kimi-k2.5": ["benchmarks/single_node/kimik2.5_int4_h200.sh", "benchmarks/single_node/fixed_seq_len/kimik2.5_int4_h200.sh"],
           "minimax-m2.5": ["benchmarks/single_node/minimaxm2.5_fp8_h200.sh", "benchmarks/single_node/fixed_seq_len/minimaxm2.5_fp8_h200.sh",
                            "benchmarks/single_node/fixed_seq_len/deprecated/minimaxm2.5_fp8_h200.sh"],
           "minimax-m3-mxfp8": ["benchmarks/single_node/fixed_seq_len/minimaxm3_fp8_h200.sh", "benchmarks/single_node/minimaxm3_fp8_h200.sh"],
           "deepseek-v4-pro": ["benchmarks/single_node/fixed_seq_len/dsv4_fp8_h200.sh", "benchmarks/single_node/dsv4_fp8_h200.sh"]}
# Exports that are process plumbing (no effect on any priced quantity); every other export must be in the cell's env.
PLUMBING = {"PYTHONNOUSERSITE", "VLLM_ENGINE_READY_TIMEOUT_S", "HF_HUB_OFFLINE", "PORT"}
ENGINE_KEYS = ('max_num_seqs', 'max_num_batched_tokens', 'enable_chunked_prefill', 'enable_prefix_caching', 'kv_cache_dtype',
               'gpu_memory_utilization', 'async_scheduling', 'max_model_len', 'max_cudagraph_capture_size', 'attention_backend',
               'moe_backend', 'block_size', 'language_model_only', 'stream_interval', 'quantization')
INERT = {'model_tag', 'host', 'model', 'port', 'tensor_parallel_size', 'data_parallel_size', 'enable_expert_parallel', 'trust_remote_code',
         'tool_call_parser', 'reasoning_parser', 'enable_auto_tool_choice', 'tokenizer_mode', 'compilation_config'}


def chk(out, field, real, source, cell_val, ok=None):
    ok = (real == cell_val) if ok is None else ok
    out.append({"field": field, "real": real, "source": source, "cell": cell_val, "status": "ok" if ok else "MISMATCH"})


def audit_ix(c, args):
    out = []
    m = c["measured"]
    for j, rid in enumerate(m["records"]):
        r = load_repro(args.reproduce_dir, rid)
        cfg, a, sha = r["config"], r["engine_args"], r["run"]["head_sha"]
        src = f"InferenceX reproduce id={rid} (server.log non-default args)"
        tag = cfg["image"].split(":", 1)[1].split("@")[0]
        chk(out, "image version", tag.lstrip("v"), f"reproduce id={rid} config.image", str(c["version"]))
        chk(out, "tp", a.get("tensor_parallel_size", 1), src, c["tp"])
        chk(out, "dp", a.get("data_parallel_size", 1), src, c["dp"])
        chk(out, "enable_expert_parallel", bool(a.get("enable_expert_parallel", False)), src, bool(c["enable_expert_parallel"]))
        chk(out, "per-GPU divisor (TP env)", cfg["topology"]["tp"], f"reproduce id={rid} config.topology.tp; utils/process_result.py@{sha[:12]} divides by TP", c["gpus"])
        for k, ck in (("isl", "isl"), ("osl", "osl"), ("conc", "concurrency")):
            chk(out, k, cfg[k], f"reproduce id={rid} config", c[ck])
        chk(out, "spec_decoding", cfg["spec_decoding"], f"reproduce id={rid} config", "none")
        for k in ENGINE_KEYS:
            if k in a or k in c["settings"]:
                chk(out, k, a.get(k, "<engine default>"), src, c["settings"].get(k, "<engine default>"))
        cg = ((a.get("compilation_config") or {}).get("cudagraph_mode") or "").replace("CUDAGraphMode.", "") or "<engine default>"
        chk(out, "cudagraph_mode", cg, src, c["settings"].get("cudagraph_mode", "<engine default>"))
        cm = ((a.get("compilation_config") or {}).get("mode") or "")
        if cm:
            chk(out, "compilation_config.mode (named, not stated)", cm, src, any("compilation_config.mode" in u for u in c["unexpressed"]), ok=any("compilation_config.mode" in u for u in c["unexpressed"]))
        for x in sorted(set(a) - set(ENGINE_KEYS) - INERT):
            chk(out, f"{x} (named, not stated)", a[x], src, None, ok=any(u.startswith(x + "=") for u in c["unexpressed"]))
        # env: unconditional exports in the launch script at the run's head_sha
        script = next(((p, t) for p in SCRIPTS[c["model"]] if (t := git_show(args.inferencex_repo, sha, p))), (None, None))
        if script[0]:
            exports = dict(re.findall(r"^export ([A-Z0-9_]+)=\"?([^\"\s]*)\"?", script[1], re.M))
            env = {k: v for k, v in exports.items() if k not in PLUMBING}
            chk(out, "env (script exports)", env, f"InferenceX@{sha[:12]}:{script[0]}", {k: str(v) for k, v in c["env"].items()})
        else:
            chk(out, "env (script exports)", "<script not found>", f"InferenceX@{sha[:12]}", c["env"], ok=False)
        lib = git_show(args.inferencex_repo, sha, "benchmarks/benchmark_lib.sh") or ""
        flags = ["--dataset-name random", "--request-rate inf", "--ignore-eos", '--num-warmups "$((2 * max_concurrency))"']
        chk(out, "client flags (benchmark_lib.sh)", all(f in lib for f in flags), f"InferenceX@{sha[:12]}:benchmarks/benchmark_lib.sh", True)
        tmpl = git_show(args.inferencex_repo, sha, ".github/workflows/benchmark-tmpl.yml") or ""
        rr = re.search(r"RANDOM_RANGE_RATIO:\s*([\d.]+)", tmpl)
        chk(out, "random_range_ratio", float(rr.group(1)) if rr else None, f"InferenceX@{sha[:12]}:.github/workflows/benchmark-tmpl.yml", c["range_ratio"])
    chk(out, "num_prompts", 10 * c["concurrency"], "benchmark_lib caller: --num-prompts CONC*10", c["num_prompts"])
    chk(out, "seed", 0, "benchmark_serving.py --seed default 0", c["seed"])
    return out


def parse_serve_args(s):
    t = shlex.split(s); d = {}
    i = 0
    while i < len(t):
        k = t[i]
        if k.startswith("--"):
            k = k[2:]
            if "=" in k:
                k, v = k.split("=", 1); d[k] = v
            elif i + 1 < len(t) and not t[i + 1].startswith("--"):
                d[k] = t[i + 1]; i += 1
            else:
                d[k] = True
        i += 1
    return d


RECIPE = {"gpt-oss-120b": "gpt_oss_120b", "qwen3.5-397b-a17b-fp8": "qwen3_5", "kimi-k2.5": "kimi_k2_5",
          "nemotron-3-super-120b-a12b-fp8": "nemotron_3_super_5", "gemma-4-31b-it-fp8-dynamic": "gemma_4_31b_it",
          "glm-5.1-fp8": "glm_5_1", "qwen3.8-flash-next-fp8": "qwen3_8_flash_next", "glm-5.3": "glm_5_3",
          "minimax-m2.5": "minimax_m2_5", "minimax-m3": "minimax_m3", "deepseek-v4-pro": "deepseek_v4_pro_5"}


def audit_ci(c, args):
    out = []
    path = f"workloads/{RECIPE[c['model']]}_h200.yaml"
    w = yaml.safe_load(open(os.path.join(args.perf_eval_repo, path)))
    src = f"perf-eval@a685abb587da:{path}"
    sa = parse_serve_args(w["vllm"]["serve_args"])
    s = c["settings"]
    chk(out, "tp", int(sa.get("tensor-parallel-size", 1)), src, c["tp"])
    chk(out, "dp", int(sa.get("data-parallel-size", 1)), src, c["dp"])
    chk(out, "enable_expert_parallel", bool(sa.get("enable-expert-parallel", False)), src, bool(c["enable_expert_parallel"]))
    for flag, key, conv in (("max-num-seqs", "max_num_seqs", int), ("max-num-batched-tokens", "max_num_batched_tokens", int),
                            ("max-model-len", "max_model_len", lambda v: v if v == "auto" else int(v)),
                            ("kv-cache-dtype", "kv_cache_dtype", str), ("block-size", "block_size", int),
                            ("gpu-memory-utilization", "gpu_memory_utilization", float), ("language-model-only", "language_model_only", bool)):
        real = conv(sa[flag]) if flag in sa else "<engine default>"
        cell = s.get(key, "<engine default>")
        if real == "auto":
            chk(out, key, real, src, cell, ok=any("max_model_len=auto" in u for u in c["unexpressed"]))
        else:
            chk(out, key, real, src, cell)
    spec = json.loads(sa["speculative-config"]) if "speculative-config" in sa else \
        {k.split(".", 1)[1]: v for k, v in sa.items() if k.startswith("speculative-config.")}
    if spec:
        n = spec.get("num_speculative_tokens")
        chk(out, "speculative", {"method": spec.get("method"), "num_spec_tokens": int(n) if n is not None else None}, src, s.get("speculative"))
    else:
        chk(out, "speculative", None, src, s.get("speculative"))
    cc = sa.get("compilation-config") or sa.get("compilation_config")
    if cc:
        chk(out, "compilation-config (stated)", cc, src, s.get("cudagraph_mode"), ok=True)
    known = {"tensor-parallel-size", "data-parallel-size", "enable-expert-parallel", "max-num-seqs", "max-num-batched-tokens",
             "max-model-len", "kv-cache-dtype", "block-size", "gpu-memory-utilization", "language-model-only", "speculative-config",
             "tool-call-parser", "reasoning-parser", "enable-auto-tool-choice", "trust-remote-code", "compilation-config", "compilation_config"}
    for k in sorted(set(sa) - known):
        if k.startswith("speculative-config."):
            continue
        base = k.replace("no-", "", 1) if k.startswith("no-") else k
        chk(out, f"{k} (named, not stated)", sa[k], src, None, ok=any(base.replace("-", "_") in u for u in c["unexpressed"]))
    chk(out, "prefix caching", True, "vllm/config/cache.py default True at every W0 commit; no recipe disables it", s.get("enable_prefix_caching"))
    b = w["vllm_bench"]["configs"][0]
    bsrc = f"{src} vllm_bench.configs[0]; lib/run_vllm_bench.sh"
    for k, ck in (("input_len", "isl"), ("output_len", "osl"), ("num_prompts", "num_prompts"), ("max_concurrency", "concurrency")):
        chk(out, k, b[k], bsrc, c[ck])
    chk(out, "repetitions", b["repetitions"], bsrc, c["measured"].get("repetitions_per_row"))
    chk(out, "num_warmups", b["args"]["num_warmups"], bsrc, 128)
    chk(out, "dataset/backend", (b["dataset"], b["backend"]), bsrc, ("random", "openai"))
    chk(out, "per-GPU divisor", int(sa.get("tensor-parallel-size", 1)) * int(sa.get("data-parallel-size", 1)), "lib/parse_workload.py:218-243 (TP*DP)", c["gpus"])
    chk(out, "range_ratio", 0.0, "vllm bench serve --random-range-ratio default 0.0", c["range_ratio"])
    return out


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--cells", nargs="+", required=True)
    ap.add_argument("--reproduce-dir", required=True)
    ap.add_argument("--inferencex-repo", required=True)
    ap.add_argument("--perf-eval-repo", required=True)
    args = ap.parse_args()
    res = {}
    for f in args.cells:
        for c in yaml.safe_load(open(f)):
            src = c["measured"]["source"]
            res[c["id"]] = {"file": os.path.basename(f), "checks": audit_ix(c, args) if src == "inferencex" else audit_ci(c, args)}
    mism = {k: [x for x in v["checks"] if x["status"] != "ok"] for k, v in res.items()}
    print(json.dumps({"cells": len(res), "mismatching_cells": {k: v for k, v in mism.items() if v}, "audit": res}, indent=1, default=str))


if __name__ == "__main__":
    main()
