#!/usr/bin/env python3
"""Write the sealed InferenceX B200/B300/H200 cells (SEAL_R5_BW.md) from launch settings only; reads no metric.

usage: python -I make_cells_bw.py <ids.json> <dir of /api/v1/reproduce?id= answers> <out.yaml> [seal file]
An identity may name its catalog entry (`catalog`); otherwise MODEL gives it. A speculative run's identity names the
accept length its own server log states (`accept_length`), and its drafter is the one the launch names.
Repeats of one configuration are one cell. The client is InferenceX's (random dataset, range ratio 0.8, 10 x
concurrency prompts, seed 0), as for the H200 and H100 cells.
"""
import collections, json, sys, yaml
MODEL = {("gptoss120b", "fp4"): "gpt-oss-120b", ("dsv4", "fp4"): "deepseek-v4-pro", ("kimik2.5", "int4"): "kimi-k2.5",
         ("kimik2.5", "fp4"): "kimi-k2.5-nvfp4", ("minimaxm2.5", "fp8"): "minimax-m2.5", ("minimaxm2.5", "fp4"): "minimax-m2.5-nvfp4",
         ("qwen3.5", "fp8"): "qwen3.5-397b-a17b-fp8", ("glm5", "fp8"): "glm-5", ("dsr1", "fp4"): "deepseek-r1-0528-fp4-v2",
         ("dsr1", "fp8"): "deepseek-r1-0528"}
VLLM = ("max_num_seqs", "max_num_batched_tokens", "enable_prefix_caching", "gpu_memory_utilization", "max_model_len",
        "max_cudagraph_capture_size", "kv_cache_dtype", "block_size", "stream_interval", "moe_backend", "language_model_only",
        "prefill_schedule_interval", "enable_chunked_prefill", "attention_backend", "enable_flashinfer_autotune", "linear_backend")
SGL = {"mem_fraction_static": "--mem-fraction-static", "chunked_prefill_size": "--chunked-prefill-size",
       "max_prefill_tokens": "--max-prefill-tokens", "max_running_requests": "--max-running-requests",
       "cuda_graph_max_bs": "--cuda-graph-max-bs", "context_length": "--context-length", "quantization": "--quantization",
       "attention_backend": "--attention-backend", "moe_runner_backend": "--moe-runner-backend", "stream_interval": "--stream-interval",
       "kv_cache_dtype": "--kv-cache-dtype", "scheduler_recv_interval": "--scheduler-recv-interval", "ep_size": "--ep-size",
       "disable_radix_cache": "--disable-radix-cache", "enable_flashinfer_allreduce_fusion": "--enable-flashinfer-allreduce-fusion",
       "disable_piecewise_cuda_graph": "--disable-piecewise-cuda-graph",
       "mamba_ssm_dtype": "--mamba-ssm-dtype", "linear_attn_decode_backend": "--linear-attn-decode-backend",
       "linear_attn_prefill_backend": "--linear-attn-prefill-backend", "disable_overlap_schedule": "--disable-overlap-schedule",
       "tokenizer_worker_num": "--tokenizer-worker-num", "nsa_prefill_backend": "--dsa-prefill-backend",
       "nsa_decode_backend": "--dsa-decode-backend", "mamba_full_memory_ratio": "--mamba-full-memory-ratio",
       "schedule_conservativeness": "--schedule-conservativeness", "enable_prefill_delayer": "--enable-prefill-delayer",
       "cuda_graph_max_bs_decode": "--cuda-graph-max-bs-decode",
       "fp8_gemm_runner_backend": "--fp8-gemm-runner-backend",   # "auto" is resolved below
       "speculative_algorithm": "--speculative-algorithm", "speculative_num_steps": "--speculative-num-steps",
       "speculative_eagle_topk": "--speculative-eagle-topk", "speculative_num_draft_tokens": "--speculative-num-draft-tokens"}
DRAFT = {"MiniMax-M3-EAGLE3": "minimax-m3-eagle3", "MiniMax-M3-EAGLE3-GQA": "minimax-m3-eagle3-gqa"}
def from_script(t, x):
    """The engine arguments of InferenceX's launch script at the run's commit, named as the servers log them (records before 2026-02 state none)."""
    a = {("no_enable_prefix_caching" if k == "no-enable-prefix-caching" else k.replace("-", "_")): v for k, v in t.items()}
    if a.pop("no_enable_prefix_caching", None): a["enable_prefix_caching"] = False
    # Not carried: VLLM_USE_FLASHINFER_MOE_MXFP4_MXFP8 (B200), which picks the runner these releases take by default there, and the all-reduce thresholds.
    if x["framework"] == "vllm":
        if isinstance(a.get("compilation_config"), str): a["compilation_config"] = json.loads(a["compilation_config"])
        z = a.pop("cuda_graph_sizes", None)   # one size n is the ladder 1, 2, 4, 8, 16 ... n (vllm/config/__init__.py@v0.10.2 _set_cudagraph_sizes)
        if z: a["max_cudagraph_capture_size"] = z
        if x["version"] in ("0.10.2", "0.11.0"): a.setdefault("max_cudagraph_capture_size", 512)
        if x["version"] == "0.10.2": a["compilation_config"] = dict(a.get("compilation_config") or {}); a["compilation_config"].setdefault("cudagraph_mode", "PIECEWISE")
        return a
    a["tp_size"] = a.pop("tensor_parallel_size"); a["dp_size"] = a.pop("data_parallel_size", 1)
    if a.pop("enable_ep_moe", None): a["ep_size"] = a["tp_size"]   # server_args.py@v0.5.5: the deprecated flags' meaning
    if a.pop("enable_flashinfer_trtllm_moe", None): a["moe_runner_backend"] = "flashinfer_trtllm"
    if (x.get("script_env") or {}).get("SGLANG_ENABLE_FLASHINFER_GEMM") == "true": a["fp8_gemm_runner_backend"] = "flashinfer_trtllm"
    return a
SEAL = sys.argv[4] if len(sys.argv) > 4 else "SEAL_R5_BW.md"
S = json.load(open(sys.argv[1])); cells = collections.OrderedDict()
for n in sorted(S, key=int):
    x = S[n]; d = json.load(open(f"{sys.argv[2]}/{n}.json")); c, t = d["config"], d["config"]["topology"]
    a = from_script(d["script_args"], x) if d.get("script_args") else d["logs"]["engine"]["engine_args"]["args"]; m = x.get("catalog") or MODEL[x["model"], x["precision"]]; f = x["framework"]
    v = x["version"].lstrip("v").replace("-cu130", ""); dp = (a.get("data_parallel_size") or 1) if f == "vllm" else (a.get("dp_size") or 1)
    tp = (a.get("tensor_parallel_size") or 1) if f == "vllm" else a["tp_size"]
    if f == "sglang" and a.get("enable_dp_attention"): tp //= dp
    ep = bool(a.get("enable_expert_parallel")) if f == "vllm" else (a.get("ep_size") or 1) > 1
    i = f"ix{x['hardware']}-{f}-{m}-v{v}-tp{tp}{f'dp{dp}' if dp > 1 else ''}{'ep' if ep else ''}-{c['isl']}x{c['osl']}-c{c['conc']}"
    s = {k: a[k] for k in VLLM if a.get(k) is not None} if f == "vllm" else {"variant": f"TP{tp}DP{dp}"}
    q = a.get("speculative_config") if f == "vllm" else None
    if q: s["speculative_config"] = dict(method=q["method"], **({"model": DRAFT[q["model"].split("/")[-1]]} if q.get("model") else {}), **{k: q[k] for k in ("num_speculative_tokens", "attention_backend") if q.get(k) is not None})
    spec = bool(q or a.get("speculative_algorithm")); i += "-spec" if spec else ""
    if m == "kimi-k2.5-nvfp4": s.setdefault("block_size", 32)   # FlashInfer MLA, the first choice of vLLM's cuda.py on capability 10.x, accepts 32 only
    g = (a.get("compilation_config") or {}).get("cudagraph_mode") if f == "vllm" else None
    if g: s["cudagraph_mode"] = g.split(".")[-1]
    if f == "vllm" and ((a.get("compilation_config") or {}).get("pass_config") or {}).get("fuse_minimax_qk_norm"): s["vllm_build"] = "minimax-m2-v0.22-qk"
    b = (a.get("attention_config") or {}).get("backend") if f == "vllm" else None
    if b: s["attention_backend"] = b.split(".")[-1]
    if s.get("attention_backend"): s["attention_backend"] = s["attention_backend"].split(".")[-1]
    y = dict(id=i, model=m, engine=f, version=v, hardware={"rtx6000pro": "rtx6000pro-server"}.get(x["hardware"], x["hardware"]), gpus_per_node=8, tp=tp, dp=dp, enable_expert_parallel=ep,
             isl=c["isl"], osl=c["osl"], concurrency=c["conc"], num_prompts=10 * c["conc"], range_ratio=0.8, seed=0, lengths="numpy-legacy",
             warmup="none", gpus=tp * dp, settings=s, env={k: v for k, v in x["script_env"].items() if k == "VLLM_USE_DEEP_GEMM" or k == "VLLM_MXFP4_USE_MARLIN"} if "script_env" in x else {"VLLM_MXFP4_USE_MARLIN": "1"} if m == "gpt-oss-120b" and x["hardware"] in ("h100", "h200") else
             {"VLLM_USE_DEEP_GEMM": "0", "VLLM_BLOCKSCALE_FP8_GEMM_FLASHINFER": "0"} if m == "minimax-m2.5" and x["hardware"] == "h200" and "2026-05-26" <= c["date"][:10] <= "2026-06-04" else {},   # minimaxm2.5_fp8_h200.sh
             unexpressed=["client warm-up: 2*conc concurrent copies of request 0 before t0"],
             measured=dict(source="inferencex", image=c.get("image") or x["image"], records=[], dates=[], runs=[], repeats=0),
             split=dict(role="heldout", gated=True, rule=f"B200/B300/H200 end-to-end held-out set ({SEAL})"))
    if spec: y["accept_length"] = x["accept_length"]
    if f == "sglang":
        av = ["--model-path", m, f"--tp={tp}"] + ([f"--dp={dp}", "--enable-dp-attention"] if dp > 1 else [])
        for k, w in SGL.items():
            z = a.get(k)
            if k == "attention_backend": z = {"nsa": "dsa", "compressed": "dsv4"}.get(z, z)   # SGLang 1.0 renamed the same backends
            if k.startswith("speculative_") and not a.get("speculative_algorithm"): continue
            if z == "auto" and k in ("fp8_gemm_runner_backend", "linear_attn_decode_backend", "linear_attn_prefill_backend"): continue
            if k in ("nsa_prefill_backend", "nsa_decode_backend") and x["model"] != "glm5": continue
            if k.startswith("mamba_") and x["model"] != "qwen3.5" or k == "cuda_graph_max_bs_decode" and a.get("cuda_graph_max_bs"): continue
            if z is True: av.append(w)
            elif z not in (None, False): av.append(f"{w}={z}")
        bw, auto = x["hardware"] in ("b200", "b300"), a.get("fp8_gemm_runner_backend") == "auto"
        if auto and bw and m == "deepseek-r1-0528" or auto and x["hardware"] == "b200" and m == "qwen3.5-397b-a17b-fp8" and c["date"][:10] < "2026-05-01":
            # Not in the record: InferenceX's scripts and recipes (dsr1_fp8_b{200,300}.sh, dsr1/sglang/b{200,300}-fp8, and
            # qwen3.5_fp8_b200.sh from 2026-03-03 to April) export SGLANG_ENABLE_FLASHINFER_GEMM=true, which selects this
            # runner (fp8_utils.py initialize_fp8_gemm_config@v0.5.9).
            av.append("--fp8-gemm-runner-backend=flashinfer_trtllm")
        y["server_args"] = dict(source="InferenceX logged server_args", argv=av)
    if f == "vllm" and (a.get("api_server_count") or 1) > 1: y["unexpressed"].append(f"api_server_count={a['api_server_count']}")
    x0 = cells.setdefault(i, y)
    if x0["settings"] != s or x0.get("server_args") != y.get("server_args"):   # repeats under other settings: their own cell
        i += f"-r{n}"; y["id"] = i; x0 = cells.setdefault(i, y)
    M = x0["measured"]; M["records"].append(int(n)); M["repeats"] += 1
    for k, w in (("dates", c["date"]), ("runs", c.get("run_url") or (d.get("run") or {}).get("run_url"))):
        if w not in M[k]: M[k].append(w)
with open(sys.argv[3], "w") as o:
    o.write(f"# InferenceX B200/B300/H200 end-to-end cells, sealed ({SEAL}). Settings only. Generated by make_cells_bw.py.\n")
    yaml.safe_dump(list(cells.values()), o, sort_keys=False, width=4096)
print(len(cells), "cells", sum(c["measured"]["repeats"] for c in cells.values()), "records")
