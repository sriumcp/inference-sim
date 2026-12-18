#!/usr/bin/env python3
"""Run BLIS on a list of end-to-end cells, in two modes, and extract the client's metrics.

Experiment-only (amendment 7, e2e). It prices nothing from a measurement and reads none: it builds
each cell's scenario and workload documents, runs BLIS, and writes what BLIS predicts. Scoring
against measured values is a separate step.

Modes
  baseline  BLIS as built: the kernel prices every step (BLIS_EXP_STEPCOST_CMD unset).
  hook      BLIS_EXP_STEPCOST_CMD set to the step model's server (default
            `<python> <exp>/step/stepmodel.py --serve`, or --hook-cmd): BLIS sends it every step's
            batch and uses its answer as the step's duration; memory and KV stay BLIS's
            (engines/vllm/vllmengine/exp_stepcost.go has the line protocol).

Cells file (JSON list, or JSONL, or YAML when PyYAML is installed). One object per cell:
  id            unique name (default: derived from the fields below)
  model         catalog short name (substrate/catalog/models/<name>)
  engine        "vllm" (the hook is vLLM-only) or "sglang"
  version       the measured engine's version: recorded, and compared with the pin in stack.json
  hardware      catalog hardware name, e.g. "h200"; gpus_per_node (default 8)
  tp, dp, pp    parallel widths (dp, pp default 1); enable_expert_parallel (default false)
  isl, osl      nominal input / output lengths
  concurrency   closed-loop users (the client's --max-concurrency), all ready at t0; or
  rate          open-loop requests/s (Poisson), only with lengths "blis"
  num_prompts   requests (default 10*concurrency)
  range_ratio   the client's --random-range-ratio (default 0.8)
  seed          the client's --seed (default 0)
  lengths       "numpy-legacy" (default): the exact per-request targets of benchmark_serving.py's
                sample_random_requests -- np.random.seed(seed); randint(int(isl*r), isl+1, n) for
                inputs, then for outputs -- replayed in request order through `blis replay` with a
                closed-loop pool of `concurrency` sessions;
                "blis": `blis run --workload-spec` with the catalog protocol `protocol`
                (default inferencex-serving), lengths drawn by BLIS's seeded RNG;
                "constant": every request exactly isl/osl (replay).
  protocol      catalog protocol for lengths "blis"
  settings      engine-block keys stated on the pool (e.g. max_num_seqs, max_num_batched_tokens,
                enable_chunked_prefill, enable_prefix_caching, kv_cache_dtype,
                gpu_memory_utilization, async_scheduling, max_model_len,
                max_cudagraph_capture_size, enable_extensible_kv_cache)
  env           engine environment variables (engine.env)
  gpus          GPUs the throughput is divided by (default tp*dp*pp)
  scenario      optional: an existing scenario file to use instead of generating one (path);
                settings are then ignored
  warmup        "test-request" (one unscored request before t0) or "none". With prefix caching
                off a drained request leaves no state BLIS models, so it is not simulated; with
                prefix caching on it is reported as a deviation.

Metrics (benchmark_serving.py calculate_metrics; vllm bench serve defines them the same way)
  median_ttft_ms   median over requests of TTFT: BLIS row ttft_us (from the request's admission,
                   which is when the client sends it, to the first token).
  median_tpot_ms   median over requests with out > 1 of (latency - ttft)/(out - 1), latency to the
                   LAST content chunk: BLIS row tpot_us, which is the sum of the request's
                   inter-token intervals over (out - 1). (Row e2e_us also holds the post-decode
                   fixed overhead, which the client's latency does not, so tpot is not derived
                   from e2e.)
  median_itl_ms    median of every chunk-to-chunk gap, pooled over requests. The rows carry no
                   per-token times, so this is the Result's icl_p50_ms (Request.ClientITL, one gap
                   per chunk after the first; equal to itl_p50_ms without speculative decoding).
                   BLIS's percentile rule may differ from numpy's linear interpolation by at most
                   one sample's spacing.
  output_tput_per_gpu  sum(output tokens) / (last completion - first send) / gpus, from the rows:
                   last completion = max(arrival_us + e2e_us). The client's duration ends when
                   gather() returns, after the usage chunk; e2e_us includes BLIS's post-decode
                   overhead, the nearest BLIS instant. BLIS's own output_tok_s_per_gpu is recorded
                   beside it.

Outputs, under --out (default e2e/results/<mode>/): <cell>.result.json.gz (the BLIS Result),
summary.json (per-cell metrics, the documents' sha256, the deviations), and the generated
documents under --out/docs/.

Usage
  venv/bin/python -I e2e/run_e2e.py --cells cells.json --mode baseline
  venv/bin/python -I e2e/run_e2e.py --cells cells.json --mode hook [--hook-cmd "..."]
  options: --blis <binary> (default: build one into a temp dir), --only id,id, --jobs N
"""

import argparse
import concurrent.futures as cf
import csv
import gzip
import hashlib
import json
import os
import shlex
import statistics
import subprocess
import sys
import tempfile

E2E = os.path.dirname(os.path.abspath(__file__))
EXP = os.path.dirname(E2E)
REPO = os.path.abspath(os.path.join(EXP, "..", "..", "..", ".."))
STEPCOST_ENV = "BLIS_EXP_STEPCOST_CMD"
COEFFICIENTS = ["cost-model-primitives", "cost-model-collectives", "cost-model-host-overheads",
                "cost-model-attention", "cost-model-recurrent", "cost-model-memory"]
TRACE_COLUMNS = ("request_id,client_id,tenant_id,slo_class,session_id,round_index,prefix_group,prefix_length,"
                 "streaming,input_tokens,output_tokens,text_tokens,image_tokens,audio_tokens,video_tokens,"
                 "reason_ratio,model,deadline_us,arrival_time_us,first_chunk_time_us,last_chunk_time_us,status").split(",")


# ---------------------------------------------------------------- cells

def load_cells(path):
    text = open(path).read()
    if path.endswith((".yaml", ".yml")):
        import yaml  # optional dependency
        cells = yaml.safe_load(text)
    elif path.endswith(".jsonl"):
        cells = [json.loads(l) for l in text.splitlines() if l.strip()]
    else:
        cells = json.loads(text)
    out, seen = [], set()
    for c in cells:
        c = dict(c)
        for k in ("model", "engine", "tp", "isl", "osl"):
            if k not in c and not (k == "model" and "scenario" in c):
                raise SystemExit(f"cell {c}: missing {k}")
        if ("concurrency" in c) == ("rate" in c):
            raise SystemExit(f"cell {c}: state exactly one of concurrency, rate")
        c.setdefault("dp", 1)
        c.setdefault("pp", 1)
        c.setdefault("gpus_per_node", 8)
        c.setdefault("range_ratio", 0.8)
        c.setdefault("seed", 0)
        c.setdefault("lengths", "numpy-legacy")
        c.setdefault("warmup", "none")
        c.setdefault("settings", {})
        c.setdefault("env", {})
        c.setdefault("gpus", c["tp"] * c["dp"] * c["pp"])
        if "concurrency" in c:
            c.setdefault("num_prompts", 10 * c["concurrency"])
        elif "num_prompts" not in c:
            raise SystemExit(f"cell {c}: a rate cell needs num_prompts")
        if "rate" in c and c["lengths"] != "blis":
            raise SystemExit(f"cell {c}: a rate cell needs lengths: blis")
        if "id" not in c:
            load = f"c{c['concurrency']}" if "concurrency" in c else f"r{c['rate']}"
            c["id"] = f"{c.get('model', 'scn')}-{c['engine']}-tp{c['tp']}-{c['isl']}x{c['osl']}-{load}"
        if c["id"] in seen:
            raise SystemExit(f"duplicate cell id {c['id']}")
        seen.add(c["id"])
        out.append(c)
    return out


# ---------------------------------------------------------------- documents

def yaml_scalar(v):
    if isinstance(v, bool):
        return "true" if v else "false"
    if isinstance(v, (int, float)):
        return repr(v)
    return json.dumps(str(v))


def scenario_doc(c):
    name = c["id"]
    lines = ["# GENERATED by e2e/run_e2e.py from the cells file; experiment-only.",
             "kind: Scenario", f"name: {name}", "engine:", f"  kind: {c['engine']}",
             f"model: {c['model']}", f"coefficients: [{', '.join(COEFFICIENTS)}]",
             "cluster:", f"  hardware: {c['hardware']}", "  nodes: 1", f"  gpus_per_node: {c['gpus_per_node']}",
             "---", "kind: Deployment", f"name: {name}", "pools:", "  - role: colocated", "    nodes: 1",
             "    parallel:", f"      tp: {c['tp']}", f"      pp: {c['pp']}", f"      dp: {c['dp']}",
             f"      enable_expert_parallel: {yaml_scalar(bool(c.get('enable_expert_parallel', False)))}",
             "    engine:"]
    for k, v in c["settings"].items():
        lines.append(f"      {k}: {yaml_scalar(v)}")
    if c["env"]:
        lines.append("      env:")
        for k, v in c["env"].items():
            lines.append(f"        {k}: {yaml_scalar(str(v))}")
    if not c["settings"] and not c["env"]:
        lines[-1] = "    engine: {}"
    return "\n".join(lines) + "\n"


def client_lengths(c):
    """Per-request (input, output) targets, in request order."""
    n, r = c["num_prompts"], c["range_ratio"]
    if c["lengths"] == "constant":
        return [c["isl"]] * n, [c["osl"]] * n
    import numpy as np  # legacy RandomState streams are frozen (NEP 19)
    np.random.seed(c["seed"])
    # sample_random_requests: a prefix draw of size --random-prefix-len (0) consumes no state.
    ins = np.random.randint(int(c["isl"] * r), c["isl"] + 1, size=n).tolist()
    outs = np.random.randint(int(c["osl"] * r), c["osl"] + 1, size=n).tolist()
    return ins, outs


def write_trace(c, header, data):
    ins, outs = client_lengths(c)
    with open(header, "w") as f:
        f.write("trace_version: 4\ntime_unit: microseconds\nmode: generated\n")
    with open(data, "w", newline="") as f:
        w = csv.writer(f)
        w.writerow(TRACE_COLUMNS)
        for i, (a, b) in enumerate(zip(ins, outs)):
            # One-round session per request; the pool, not the trace, decides when it starts.
            w.writerow([i, "client", "t", "batch", f"main-{i}", 0, "", 0, "true", a, b,
                        0, 0, 0, 0, 0, "", 0, 0, 0, 0, "ok"])
    return ins, outs


def workload_spec_doc(c):
    proto = c.get("protocol", "inferencex-serving")
    lines = ['version: "2"', "category: language", f"num_requests: {c['num_prompts']}"]
    if "concurrency" in c:
        lines += [f"protocol: {proto}", f"random_range_ratio: {c['range_ratio']}", "clients:",
                  "  - id: users", "    tenant_id: t", "    slo_class: batch",
                  f"    concurrency: {c['concurrency']}", "    arrival: {process: constant}", "    streaming: true"]
        dist_in = f"{{type: constant, params: {{value: {c['isl']}}}}}"
        dist_out = f"{{type: constant, params: {{value: {c['osl']}}}}}"
    else:
        lo_i, lo_o = int(c["isl"] * c["range_ratio"]), int(c["osl"] * c["range_ratio"])
        lines += [f"aggregate_rate: {c['rate']}", "clients:", "  - id: users", "    tenant_id: t",
                  "    slo_class: batch", "    rate_fraction: 1", "    arrival: {process: poisson}",
                  "    streaming: true"]
        dist_in = f"{{type: uniform, params: {{min: {lo_i}, max: {c['isl']}}}}}"
        dist_out = f"{{type: uniform, params: {{min: {lo_o}, max: {c['osl']}}}}}"
    lines += [f"    input_distribution: {dist_in}", f"    output_distribution: {dist_out}"]
    return "\n".join(lines) + "\n"


def sha256_file(p):
    return hashlib.sha256(open(p, "rb").read()).hexdigest()


# ---------------------------------------------------------------- deviations

def pinned_version(engine):
    stack = json.load(open(os.path.join(REPO, "stack.json")))
    for e in stack["engines"]:
        if e["kind"] == engine:
            return e["version"]
    return None


def blis_fields(blis, scn_name, scn_dir):
    p = subprocess.run([blis, "fields", "--scenario", scn_name, "--scenarios", scn_dir],
                       capture_output=True, text=True, cwd=REPO)
    if p.returncode != 0:
        raise RuntimeError(f"blis fields: {p.stderr.strip()[-500:]}")
    return json.loads(p.stdout)["fields"]


def expressible(fields, c):
    """Split the cell's settings and env into what BLIS can state and the named deviations: a key
    `blis fields` does not know, cannot be written, or reports neither modelled nor proven inert is
    left out of the scenario (BLIS refuses a stated unmodelled key) and named."""
    by_path, by_name = {}, {}
    for f in fields:
        w = f.get("write_as") or {}
        if w.get("in") in ("engine", "engine.env") and w.get("path"):
            by_path[(w["in"], w["path"])] = f
        by_name[f.get("name")] = f
    kept, dev = {"engine": {}, "engine.env": {}}, []
    for where, keys in (("engine", c["settings"]), ("engine.env", c["env"])):
        for k, v in keys.items():
            f = by_path.get((where, k))
            if f is None:
                g = by_name.get(k)
                dev.append(f"{where}.{k}={v}: " + ("not a field BLIS knows" if g is None else
                           f"BLIS cannot state it (status {g.get('status')}, write_as {g.get('write_as')})"))
            elif f.get("status") not in ("modelled", "proven_inert"):
                dev.append(f"{where}.{k}={v}: status {f.get('status')}, left unstated")
            else:
                kept[where][k] = v
    for k in c.get("unexpressed", []):
        dev.append(f"{k}: not expressible in BLIS (named by the cells file)")
    return kept["engine"], kept["engine.env"], dev


def cell_deviations(c):
    out = []
    pin = pinned_version(c["engine"])
    if c.get("version") and pin and not pin.startswith(str(c["version"]).lstrip("v")):
        out.append(f"engine version: measured {c['version']}, BLIS runs the pin {pin}")
    if c["warmup"] == "test-request" and c["settings"].get("enable_prefix_caching", True) is not False:
        out.append("warm-up: the test request leaves request 0's prompt cached; not simulated")
    if c["lengths"] == "blis":
        out.append("lengths: drawn by BLIS's RNG, not the client's numpy stream (same distribution)")
    elif c["lengths"] == "numpy-legacy":
        out.append("lengths: the client's numpy TARGETS; the sent prompt length can differ by the "
                   "tokenizer's decode/re-encode residual and server-added special tokens, not modelled")
    return out


# ---------------------------------------------------------------- run + metrics

def build_blis():
    d = tempfile.mkdtemp(prefix="blis-e2e-")
    out = os.path.join(d, "blis")
    subprocess.run(["go", "build", "-buildvcs=false", "-o", out, "."], cwd=REPO, check=True)
    return out


def default_hook_cmd():
    p = os.path.join(EXP, "step", "stepmodel.py")
    if not os.path.exists(p):
        raise SystemExit(f"{p} does not exist yet; pass --hook-cmd (e.g. a stub) to test the hook mode")
    return f"{shlex.quote(sys.executable)} {shlex.quote(p)} --serve"


def median(xs):
    return statistics.median(xs) if xs else None


def metrics_of(res, c, sent):
    rows = res["request_rows"]
    q = res["requests"]
    problems = []
    if q["completed"] != c["num_prompts"] or q["generated"] != c["num_prompts"] or q.get("length_capped"):
        problems.append(f"requests {q}: not every request completed")
    done = [r for r in rows if r["fate"] == "completed"]
    if sent is not None:
        ins, outs = sent
        for r in done:
            i = int(r["id"].split("_")[-1])
            if r["prompt_tokens"] != ins[i] or r["output_tokens"] != outs[i]:
                problems.append(f"{r['id']} ran {r['prompt_tokens']}/{r['output_tokens']}, targets {ins[i]}/{outs[i]}")
                break
    ttft = [r["ttft_us"] / 1e3 for r in done if r.get("ttft_us") is not None]
    tpot = [r["tpot_us"] / 1e3 for r in done if r["output_tokens"] > 1 and r.get("tpot_us") is not None]
    t0 = min(r["arrival_us"] for r in done)
    t1 = max(r["arrival_us"] + r["e2e_us"] for r in done)
    out_tok = sum(r["output_tokens"] for r in done)
    m = res["metrics"]

    def val(k):
        return m[k]["value"] if k in m else None
    return {
        "median_ttft_ms": median(ttft),
        "median_tpot_ms": median(tpot),
        "median_itl_ms": val("icl_p50_ms"),
        "output_tput_per_gpu": out_tok / ((t1 - t0) / 1e6) / c["gpus"],
        "completed": len(done),
        "output_tokens": out_tok,
        "duration_s": (t1 - t0) / 1e6,
        "blis": {k: val(k) for k in ("ttft_p50_ms", "tpot_p50_ms", "itl_p50_ms", "icl_p50_ms",
                                     "output_tok_s_per_gpu", "preemptions")},
        "problems": problems,
    }


def run_cell(c, args, blis, hook_cmd):
    docs = os.path.join(args.out, "docs", c["id"])
    os.makedirs(docs, exist_ok=True)
    field_dev = []
    if c.get("scenario"):
        scn_dir, scn_name = os.path.dirname(os.path.abspath(c["scenario"])), os.path.basename(c["scenario"])
    else:
        scn_dir, scn_name = docs, c["id"] + ".yaml"
        # First the bare deployment, to ask BLIS which of the cell's settings it can state.
        with open(os.path.join(scn_dir, scn_name), "w") as f:
            f.write(scenario_doc(dict(c, settings={}, env={})))
        try:
            settings, envs, field_dev = expressible(blis_fields(blis, scn_name, scn_dir), c)
        except RuntimeError as e:
            return {"id": c["id"], "cell": c, "mode": args.mode, "error": str(e)}
        with open(os.path.join(scn_dir, scn_name), "w") as f:
            f.write(scenario_doc(dict(c, settings=settings, env=envs)))
    common = ["--scenario", scn_name, "--scenarios", scn_dir, "--seed", str(c["seed"]),
              "--timeout", "-1", "--log", "error", "--format", "json"]
    sent, wl = None, {}
    if c["lengths"] == "blis":
        spec = os.path.join(docs, "workload.yaml")
        with open(spec, "w") as f:
            f.write(workload_spec_doc(c))
        cmd = [blis, "run", "--workload-spec", spec] + common
        wl = {"workload_spec": spec, "sha256": sha256_file(spec)}
    else:
        h, d = os.path.join(docs, "trace.yaml"), os.path.join(docs, "trace.csv")
        sent = write_trace(c, h, d)
        cmd = [blis, "replay", "--trace-header", h, "--trace-data", d, "--session-mode", "closed-loop",
               "--concurrent-sessions", str(c["concurrency"]), "--total-sessions", str(c["num_prompts"])] + common
        wl = {"trace_header": h, "trace_data": d, "sha256": sha256_file(d)}
    env = dict(os.environ)
    env.pop(STEPCOST_ENV, None)
    if args.mode == "hook":
        env[STEPCOST_ENV] = hook_cmd
    p = subprocess.run(cmd, capture_output=True, cwd=REPO, env=env)
    rec = {"id": c["id"], "cell": c, "mode": args.mode, "command": cmd,
           "hook_cmd": hook_cmd if args.mode == "hook" else None,
           "scenario": os.path.join(scn_dir, scn_name), "scenario_sha256": sha256_file(os.path.join(scn_dir, scn_name)),
           "workload": wl, "deviations": cell_deviations(c) + field_dev}
    if p.returncode != 0:
        rec["error"] = p.stderr.decode(errors="replace")[-2000:]
        return rec
    res = json.loads(p.stdout)
    with open(os.path.join(args.out, c["id"] + ".result.json.gz"), "wb") as raw, \
            gzip.GzipFile(fileobj=raw, mode="wb", mtime=0) as f:
        f.write(p.stdout)
    rec["metrics"] = metrics_of(res, c, sent)
    rec["revisions"] = res.get("revisions")
    return rec


def main():
    ap = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    ap.add_argument("--cells", required=True)
    ap.add_argument("--mode", choices=["baseline", "hook"], required=True)
    ap.add_argument("--hook-cmd", help="command for the hook mode (default: step/stepmodel.py --serve)")
    ap.add_argument("--blis", help="a built blis binary (default: build one)")
    ap.add_argument("--out", help="output directory (default e2e/results/<mode>)")
    ap.add_argument("--only", help="comma-separated cell ids")
    ap.add_argument("--jobs", type=int, default=max(1, (os.cpu_count() or 2) // 2))
    args = ap.parse_args()
    args.out = os.path.abspath(args.out or os.path.join(E2E, "results", args.mode))
    os.makedirs(args.out, exist_ok=True)
    cells = load_cells(args.cells)
    if args.only:
        want = set(args.only.split(","))
        cells = [c for c in cells if c["id"] in want]
    hook_cmd = (args.hook_cmd or default_hook_cmd()) if args.mode == "hook" else None
    blis = os.path.abspath(args.blis) if args.blis else build_blis()
    recs = []
    with cf.ThreadPoolExecutor(args.jobs) as ex:
        futs = {ex.submit(run_cell, c, args, blis, hook_cmd): c["id"] for c in cells}
        for fu in cf.as_completed(futs):
            r = fu.result()
            recs.append(r)
            m = r.get("metrics")
            print(f"{r['id']}: " + (f"ttft {m['median_ttft_ms']:.2f} ms, tpot {m['median_tpot_ms']:.3f} ms, "
                                     f"itl {m['median_itl_ms']:.3f} ms, {m['output_tput_per_gpu']:.1f} tok/s/gpu"
                                     + (f"  PROBLEMS {m['problems']}" if m["problems"] else "")
                                     if m else "ERROR " + r["error"][-300:]), flush=True)
    recs.sort(key=lambda r: r["id"])
    summary = {"mode": args.mode, "cells_file": os.path.abspath(args.cells), "cells_sha256": sha256_file(args.cells),
               "blis": blis, "hook_cmd": hook_cmd, "pinned_engines": json.load(open(os.path.join(REPO, "stack.json")))["engines"],
               "cells": recs}
    with open(os.path.join(args.out, "summary.json"), "w") as f:
        json.dump(summary, f, indent=1)
    bad = [r["id"] for r in recs if "error" in r or r["metrics"]["problems"]]
    print(f"{len(recs)} cells -> {args.out}/summary.json" + (f"; FAILED/PROBLEMS: {bad}" if bad else ""))
    return 1 if bad else 0


if __name__ == "__main__":
    sys.exit(main())
