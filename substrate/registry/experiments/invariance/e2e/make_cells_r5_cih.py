#!/usr/bin/env python3
"""ConfigIQ blind-test cells (PREREG4 amendment II). Reads configuration columns and the client's own token
counts of the three opened pairs, and names no measured column.

Run: python3 -I make_cells_r5_cih.py DATADIR OUT.yaml [--normal]
--normal writes amendment KK's cells instead.
DATADIR holds pairs/<pair>/ground_truth.parquet of redhat-performance/configiq-performance-upstream-data at
revision 9a3f3cc45d7ae846e4613dabc9dcb9a3784a0106. The cells hold third-party rows: do not commit OUT.yaml.

What a run did not state takes its own release's default, read from that release's source:
  block_size 16                    vllm/config/cache.py DEFAULT_BLOCK_SIZE (v0.18.0-v0.33.0); 16 before it
  max_num_seqs 1024                vllm/engine/arg_utils.py, API server, GPUs of 70 GiB and more
  max_num_batched_tokens 8192      the same function; 16384 on a GPU of 160 GiB and more from v0.28.0
  max_cudagraph_capture_size       gpt-oss: 992 in v0.11.0, 1024 from v0.11.2 (models/config.py GptOssForCausalLM*);
                                   others min(2 max_num_seqs, 512) (config/vllm.py)
  async_scheduling false           through v0.13; from v0.14 the engine turns it on by itself (left unstated)
  moe_backend marlin               gpt-oss on v0.11.x: triton_kernels is neither a dependency nor vendored, so
                                   get_mxfp4_backend falls back to Marlin; later releases vendor it (Triton on
                                   compute capability 9, FlashInfer TRT-LLM on 10; both BLIS's own choice)
"""
import collections
import json
import re
import sys

import pyarrow.parquet as pq
import yaml

PAIRS = {"openai_gpt_oss_120b__h200": ("gpt-oss-120b", "h200"), "openai_gpt_oss_120b__b200": ("gpt-oss-120b", "b200"),
         "moonshotai_kimi_k2_5__h200": ("kimi-k2.5", "h200")}
COLUMNS = ["measurement_kind", "version", "isl", "osl", "tp", "dp", "pp", "concurrency", "prompt_token_count_mean",
           "prompt_token_count_p99", "output_token_count_mean", "output_token_count_p99", "runtime_args", "env_vars",
           "guidellm_version", "spec_decoding", "turns", "prefix_tokens", "enable_expert_parallel", "max_seq_len"]
true = lambda v: str(v) in ("True", "1")  # the column says 1 where the argument says True
SETTING = {
    "gpu-memory-utilization": ("gpu_memory_utilization", float), "max-model-len": ("max_model_len", int),
    "kv-cache-dtype": ("kv_cache_dtype", str),
    "max-num-batched-tokens": ("max_num_batched_tokens", int), "max-num-seqs": ("max_num_seqs", int),
    "max-cudagraph-capture-size": ("max_cudagraph_capture_size", int), "moe-backend": ("moe_backend", str),
    "mm-encoder-tp-mode": ("mm_encoder_tp_mode", str), "trust-remote-code": ("trust_remote_code", true),
    "uvicorn-log-level": ("uvicorn_log_level", str), "reasoning-parser": ("reasoning_parser", str),
    "tool-call-parser": ("tool_call_parser", str), "enable-auto-tool-choice": ("enable_auto_tool_choice", true),
    "enable-prefix-caching": ("enable_prefix_caching", true),
    "no-enable-prefix-caching": ("enable_prefix_caching", lambda v: not true(v)),
    "no-enable-log-requests": ("enable_log_requests", lambda v: not true(v)),
    "disable-log-requests": ("disable_log_requests", true),
}


def excluded(r):
    if (r["turns"] or 1) > 1:
        return "multi-turn"
    if r["prefix_tokens"]:
        return "shared prefix"
    if r["spec_decoding"] not in ("", "none", None):
        return "speculative decoding"
    for side in ("prompt", "output"):
        mean, p99 = r[side + "_token_count_mean"], r[side + "_token_count_p99"]
        if not mean:
            return "no token counts"
        if p99 > 1.01 * mean:
            return "variable lengths"
    if json.loads(r["env_vars"] or "{}"):
        return "environment variables"
    return None


def client(minor, guidellm):
    """The client's stop time and ramp-up in seconds, from Red Hat's published recipe (openshift-psap/
    performance-dashboard dashboard.py _render_testing_methodology @39822a0: 275 s with a 35 s ramp-up on GuideLLM 0.8.1,
    450 s before) and, for vLLM up to v0.13, the 600 s every opened row of those releases ran."""
    if guidellm == "0.8.1":
        return 275.0, 35.0
    return (600.0 if minor <= 13 else 450.0), 0.0


def normal_cells(pair, rows):
    """Amendment KK: the 512x2048 rows of variable length. GuideLLM draws lengths from a normal distribution (utils/
    random.py IntegerRangeSampler); the deviations are the profile's, 128 and 512, which the counts' p99 confirm."""
    for i, r in enumerate(rows):
        if r["measurement_kind"] != "aggregate" or (r["isl"], r["osl"]) != (512, 2048) or excluded(r) != "variable lengths":
            continue
        for side, mean, dev in (("prompt", 512, 128), ("output", 2048, 512)):
            got = (r[side + "_token_count_p99"] - mean) / 2.326 / dev
            if not .4 < got < 1.3:  # the stop time cuts long requests, so a finished request's length runs short
                raise SystemExit("row %d of %s: %s deviation is %.2f of the profile's" % (i, pair, side, got))
        if (r["version"], r["tp"], r["concurrency"]) == ("vLLM-0.11.2", 1, 50):
            continue  # its measured columns were printed while the client's setup was studied
        c = cell_for(pair, i, r)
        c.update(id=c["id"].replace("r5cih-", "r5kk-"), isl=512, osl=2048, isl_stdev=128.0, osl_stdev=512.0)
        c["duration_s"], c["ramp_up_s"] = client(int(c["version"].split(".")[1]), r["guidellm_version"])
        c["unexpressed"] = []
        yield c


def cell_for(pair, row, r):
    model, hardware = PAIRS[pair]
    version = re.fullmatch(r"vLLM-(\d+\.\d+\.\d+)", r["version"]).group(1)
    minor = int(version.split(".")[1])
    tp = int(r["tp"])
    s = {"block_size": 16, "max_num_seqs": 1024,
         "max_num_batched_tokens": 16384 if hardware == "b200" and minor >= 28 else 8192}
    if minor <= 13:
        s["async_scheduling"] = False
    if model == "gpt-oss-120b":
        s["max_cudagraph_capture_size"] = 992 if version == "0.11.0" else 1024
        if minor == 11:
            s["moe_backend"] = "marlin"
    else:
        s["max_cudagraph_capture_size"] = 512
    for k, v in sorted(json.loads(r["runtime_args"] or "{}").items()):
        if k == "tensor-parallel-size":
            if int(v) != tp:
                raise SystemExit("row %d of %s: tensor-parallel-size %s but tp %d" % (row, pair, v, tp))
        elif k == "enable-expert-parallel":
            if true(v) != true(r["enable_expert_parallel"]):
                raise SystemExit("row %d of %s: the expert-parallel columns disagree" % (row, pair))
        elif k in SETTING:
            name, conv = SETTING[k]
            s[name] = conv(v)
        else:
            raise SystemExit("row %d of %s: %r has no translation" % (row, pair, k))
    conc, isl, osl = int(r["concurrency"]), round(r["prompt_token_count_mean"]), round(r["output_token_count_mean"])
    cid = "r5cih-%s-%s-v%s-tp%d-%dx%d-c%d-r%d" % (model, hardware, version, tp, isl, osl, conc, row)
    return {
        "id": cid, "model": model, "engine": "vllm", "version": version, "hardware": hardware, "gpus_per_node": 8,
        "tp": tp, "dp": int(r["dp"] or 1), "pp": int(r["pp"] or 1), "enable_expert_parallel": true(r["enable_expert_parallel"]),
        "isl": isl, "osl": osl, "concurrency": conc, "num_prompts": max(25, 10 * conc), "seed": 0, "lengths": "constant",
        "warmup": "none", "gpus": tp, "settings": s, "env": {},
        "unexpressed": ["guidellm client: GuideLLM %s concurrent profile; duration, warm-up and ramp-up are not recorded in the dataset"
                        % r["guidellm_version"]],
        "measured": {"source": "configiq", "client": "GuideLLM %s" % r["guidellm_version"],
                     "records": ["pairs/%s/ground_truth.parquet:%d" % (pair, row)],
                     "image": "vLLM-%s (upstream release label; the dataset records no image)" % version},
        "split": {"role": "heldout", "gated": True, "family": model},
    }


def main():
    cells, out = [], collections.Counter()
    if sys.argv[3:] == ["--normal"]:
        for pair in list(PAIRS)[:2]:
            cells += normal_cells(pair, pq.read_table("%s/pairs/%s/ground_truth.parquet" % (sys.argv[1], pair), columns=COLUMNS).to_pylist())
        with open(sys.argv[2], "w") as f:
            yaml.safe_dump(cells, f, sort_keys=False, width=120)
        return print(len(cells), "cells")
    for pair in PAIRS:
        rows = pq.read_table("%s/pairs/%s/ground_truth.parquet" % (sys.argv[1], pair), columns=COLUMNS).to_pylist()
        for i, r in enumerate(rows):
            if r["measurement_kind"] != "aggregate":
                continue
            why = excluded(r)
            out[pair, why or "kept"] += 1
            if not why:
                cells.append(cell_for(pair, i, r))
    with open(sys.argv[2], "w") as f:
        yaml.safe_dump(cells, f, sort_keys=False, width=120)
    for k, n in sorted(out.items()):
        print(*k, n)


if __name__ == "__main__":
    main()
