# Extract vLLM's own config/capacity lines from InferenceX DEV server logs and join BLIS's predicted capacity.
import sys, re, json, gzip, os, yaml, statistics
cells_path, logdir, resdir, out = sys.argv[1:5]
cells = yaml.safe_load(open(cells_path))
GiB = 1 << 30
def floats(pat, txt): return [float(x.replace(',', '')) for x in re.findall(pat, txt)]
def one(pat, txt):
    m = re.search(pat, txt); return m.group(1) if m else None
rows = []
for c in cells:
    if c["measured"].get("source") != "inferencex": continue
    blis = {}
    rp = os.path.join(resdir, c["id"] + ".result.json.gz")
    if os.path.exists(rp):
        r = json.loads(gzip.open(rp).read())
        mem = r["reports"]["kernel"]["colocated"]["memory"]; pg = mem["per_gpu"]
        blis = {"kv_tokens_per_replica": r["reports"]["engine"]["cluster"]["kv_capacity_tokens_per_replica"],
                "num_gpu_blocks": mem.get("num_gpu_blocks"), "block_size": mem.get("block_size_tokens"),
                "kv_pool_gib_per_gpu": pg["kv_pool_bytes"] / GiB, "weights_gib_per_gpu": pg["weights_bytes"] / GiB,
                "cuda_graph_gib_per_gpu": pg["cuda_graph_bytes"] / GiB, "activation_gib_per_gpu": pg["activation_peak_bytes"] / GiB,
                "non_torch_gib_per_gpu": pg.get("non_torch_in_budget_bytes", 0) / GiB, "device_gib": pg["device_total_bytes"] / GiB}
    for rec in c["measured"]["records"]:
        p = os.path.join(logdir, f"server_{rec}.log")
        t = open(p, errors="replace").read().replace("\r", "\n") if os.path.exists(p) else ""
        init = one(r"Initializing a V1 LLM engine \(([^)]*)\) with config: (?:.*)", t)
        cfgline = one(r"(Initializing a V1 LLM engine .*)", t) or ""
        def cf(k):
            m = re.search(k + r"=([^,]+(?:\[[^\]]*\])?)", cfgline); return m.group(1) if m else None
        caps = one(r"'cudagraph_capture_sizes': \[([^\]]*)\]", cfgline)
        capl = [int(x) for x in caps.split(",") if x.strip()] if caps else []
        stats = re.findall(r"Running: (\d+) reqs, Waiting: (\d+) reqs, GPU KV cache usage: ([\d.]+)%", t)
        row = {"cell": c["id"], "record": rec, "log_bytes": len(t),
               "version": one(r"version\s+(\S+)", t),
               "engine_cfg": {k: cf(k) for k in ("dtype", "quantization", "kv_cache_dtype", "max_seq_len", "tensor_parallel_size",
                                                 "data_parallel_size", "enable_prefix_caching", "enable_chunked_prefill", "enforce_eager")},
               "cudagraph_mode": one(r"'cudagraph_mode': <CUDAGraphMode\.(\w+)", cfgline),
               "capture_sizes_n": len(capl), "capture_sizes_max": max(capl) if capl else None,
               "max_cudagraph_capture_size": one(r"'max_cudagraph_capture_size': (\d+)", cfgline),
               "async_scheduling": "Asynchronous scheduling is enabled" in t,
               "chunked_prefill_mnbt": one(r"Chunked prefill is enabled with max_num_batched_tokens=(\d+)", t),
               "backends": sorted(set(re.findall(r"\] (Using [^\n]{0,90}(?:backend|Backend|kernel|Kernel|Experts)[^\n]{0,40})", t)) |
                                  set(re.findall(r"\] (Selected \S+ for \S+)", t)))[:12],
               "avail_kv_gib": sorted(set(floats(r"Available KV cache memory: ([\d.]+) GiB", t))),
               "kv_tokens": sorted(set(int(x.replace(',', '')) for x in re.findall(r"GPU KV cache size: ([\d,]+) tokens", t))),
               "max_concurrency": sorted(set(floats(r"Maximum concurrency for [\d,]+ tokens per request: ([\d.]+)x", t))),
               "model_load_gib": sorted(set(floats(r"Model loading took ([\d.]+) GiB", t))),
               "graph_capture_gib": sorted(set(floats(r"Graph capturing finished in [\d.]+ secs, took ([\d.-]+) GiB", t))),
               "cg_pool_actual_est_gib": sorted(set(re.findall(r"CUDA graph pool memory: ([\d.]+) GiB \(actual\), ([\d.]+) GiB \(estimated\)", t))),
               "est_cg_gib": sorted(set(floats(r"Estimated CUDA graph memory: ([\d.]+) GiB total", t))),
               "stats_lines": len(stats),
               "max_running": max((int(a) for a, b, u in stats), default=None),
               "max_waiting": max((int(b) for a, b, u in stats), default=None),
               "max_kv_usage_pct": max((float(u) for a, b, u in stats), default=None),
               "preempt_lines": len(re.findall(r"(?i)preempt", t)),
               "blis": blis}
        if blis and row["kv_tokens"]:
            real = statistics.median(row["kv_tokens"])
            row["kv_tokens_gap_blis_over_real"] = blis["kv_tokens_per_replica"] / real - 1
        if blis and row["avail_kv_gib"]:
            row["kv_gib_gap_blis_minus_real"] = blis["kv_pool_gib_per_gpu"] - statistics.median(row["avail_kv_gib"])
        rows.append(row)
json.dump(rows, open(out, "w"), indent=1)
print(len(rows))
