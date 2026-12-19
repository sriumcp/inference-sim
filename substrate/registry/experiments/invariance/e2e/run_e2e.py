#!/usr/bin/env python3
"""SUPERSEDED by `blis score` (cmd/score_*.go, sim/score): the Go e2e driver runs and scores every cell
in-process, with no Python. This script is kept only to lower round-3 step IRs (--mode hook: step/stepir.py)
for the expstep core (`blis score --cores expstep --step-ir`), until W4 moves lowering to Go; its baseline
mode and its metric extraction are no longer used.

Run BLIS on a list of end-to-end cells (PREREG2.md), in two modes, and extract the clients' metrics.

Experiment-only (amendment 7, e2e). It reads no measured value: it builds each cell's scenario and
workload documents, runs BLIS, and writes what BLIS predicts. Scoring is a separate step. A cell's
`measured` block is read for its `source` (and `repetitions_per_row`) only.

Modes
  baseline  BLIS as built: the kernel prices every step.
  hook      the step model prices every step; memory and KV stay BLIS's
            (engines/vllm/vllmengine/exp_stepcost.go). The step model reaches BLIS as a step IR: the cell's
            deployment is lowered once (step/stepir.py, cached under e2e/results/stepir/) and BLIS runs
            `--exp-step-ir <file>`, pure Go, with no Python at simulation time and no fallback to it. A cell
            with an op that has no Go closed form yet (stepir.py exit status 3) is reported "not yet ported"
            and not run. The IR refuses dp > 1, so a DP cell is skipped in hook mode and flagged
            "baseline-only". The init document the IR is lowered from comes from one
            `blis --exp-step-ir-init` run of the cell's documents with a 1 s horizon.
  --check   build every cell's documents and run `blis replay|run --check` on them (start-up rules,
            catalog, capacity, engine build), without simulating.

Cells file: YAML (PyYAML), JSON or JSONL list; one object per cell:
  id, model (catalog short name), engine ("vllm"), version (the measured engine's; compared with the
  pin), hardware, gpus_per_node, tp, dp, pp, enable_expert_parallel, isl, osl, concurrency (closed
  loop, all ready at t0) or rate (open loop, lengths "blis" only), num_prompts (default 10*conc),
  range_ratio, seed, lengths ("numpy-legacy" | "constant" | "blis"), protocol (for "blis"), warmup,
  gpus (the per-GPU divisor), settings (engine-block keys; aliases below), env (engine.env),
  unexpressed (deviations the cells file names), scenario (an existing file instead of generating).
  Setting aliases: speculative {method, num_spec_tokens} -> speculative_config {method,
  num_speculative_tokens}; cudagraph_mode -> compilation_config.cudagraph_mode.

Client protocols
  closed (InferenceX benchmark_serving.py): num_prompts requests, the exact numpy-legacy targets
    (np.random.seed(seed); randint(int(L*r), L+1, n) for inputs then outputs) in request order,
    replayed through `blis replay` with a closed-loop pool of `concurrency` sessions, all ready at t0.
    Its 2*conc warm-ups of request 0 run with prefix caching off and leave no state BLIS models, so
    they are not simulated.
  repetitions (vLLM CI, measured.source == vllm-ci-perf; PREREG2 section 2): ONE `blis replay` of a
    phased trace on one deployment with prefix caching on: for each of R = repetitions_per_row (3)
    repetitions, a phase of W = 128 warm-ups (request 0's lengths, each a fresh prompt: the
    unique cache_salt means no hit, but they occupy and evict blocks) at concurrency `concurrency`,
    then, after that drains, the main phase: the num_prompts requests at concurrency `concurrency`,
    drained. Main request i of every repetition is prefix group i with its whole prompt as the
    group's prefix, so repetitions 2..R resend repetition 1's prompt token for token and hit what
    the cache kept of it. Each metric is computed per main phase and the cell's value is the median
    over the R phases (aggregate_perf.py takes the median of each field).

Metrics (benchmark_serving.py calculate_metrics; vllm bench serve is the same)
  median_ttft_ms   median over requests of row ttft_us (admission = send, to the first token).
  median_tpot_ms   median over requests with out > 1 of row tpot_us = (latency to the last content
                   chunk - ttft)/(out - 1) (row e2e_us also holds the post-decode overhead, which the
                   client's latency does not).
  median_itl_ms    median of every chunk-to-chunk gap, pooled over the phase's requests: from the
                   per-request gaps BLIS writes under --exp-gaps-file (sim/exp_gaps.go; the same
                   Request.ClientITL the Result's icl_* pools), with numpy's median rule. Chunks
                   follow stream_interval and, under speculation, carry a step's tokens.
  output_tput_per_gpu  sum(output tokens) / (last completion - first send) / gpus, per phase; last
                   completion = max(arrival_us + e2e_us).
Hosts: each repeat's serving host (cluster, CPU, partial-node threads) from e2e/hardware_map.json is
recorded per cell (`hosts`). In hook mode the cell runs once per distinct host_key, with
--exp-host-key / --exp-host-cpu so the init document carries settings.host_key and settings.host_cpu; `runs` holds each, and `metrics` is the host most repeats ran on. Baseline runs
once (BLIS's pricing does not read the host).
Speculative cells: --speculative-category coding --speculative-thinking off (the registry's
existing profile; never fit to these rows).
Outputs (default e2e/results/<mode>/): <cell>.result.json.gz, <cell>.gaps.jsonl.gz, summary.json
(per-cell metrics, per-phase metrics, wall time, document sha256, deviations), docs/<cell>/.
"""

import argparse
import concurrent.futures as cf
import copy
import csv
import fcntl
import gzip
import hashlib
import json
import os
import shutil
import statistics
import subprocess
import sys
import tempfile
import time

import re

import yaml

E2E = os.path.dirname(os.path.abspath(__file__))
EXP = os.path.dirname(E2E)
REPO = os.path.abspath(os.path.join(EXP, "..", "..", "..", ".."))
GAPS_FLAG = "--exp-gaps-file"
# Settings only the step recipe reads (derived_settings.yaml): BLIS has no engine field for them (it refuses
# engine.sampling), so they never enter the scenario; they reach the recipe's init document (settings.<key>)
# through BLIS's experimental flag, stated by BLIS in the init of both pricers (IR init, step-cost server).
RECIPE_SETTINGS = {"sampling": "--exp-sampling"}
BLIS_FLAGS = set()   # the experimental flags the binary accepts (main)
DP_ROUTER = os.path.join(REPO, "tools", "harness", "vllm-dp-lb.epp.yaml")
COEFFICIENTS = ["cost-model-primitives", "cost-model-collectives", "cost-model-host-overheads",
                "cost-model-attention", "cost-model-recurrent", "cost-model-memory"]
TRACE_COLUMNS = ("request_id,client_id,tenant_id,slo_class,session_id,round_index,prefix_group,prefix_length,"
                 "streaming,input_tokens,output_tokens,text_tokens,image_tokens,audio_tokens,video_tokens,"
                 "reason_ratio,model,deadline_us,arrival_time_us,first_chunk_time_us,last_chunk_time_us,status").split(",")
VLLM_CI_WARMUPS = 128  # perf-eval run_vllm_bench.sh --num-warmups (PREREG2 section 2)
IMPLEMENTED = ("3 repetitions on one server", "128 warm-ups per rep")


# ---------------------------------------------------------------- cells

def load_cells(path):
    text = open(path).read()
    if path.endswith((".yaml", ".yml")):
        cells = yaml.safe_load(text)
    elif path.endswith(".jsonl"):
        cells = [json.loads(l) for l in text.splitlines() if l.strip()]
    else:
        cells = json.loads(text)
    derived = yaml.safe_load(open(DERIVED)) if os.path.exists(DERIVED) else {}
    out, seen = [], set()
    for c in cells:
        c = copy.deepcopy(c)
        for k in ("engine", "tp", "isl", "osl"):
            if k not in c:
                raise SystemExit(f"cell {c.get('id')}: missing {k}")
        if ("concurrency" in c) == ("rate" in c):
            raise SystemExit(f"cell {c.get('id')}: state exactly one of concurrency, rate")
        for k, v in (("dp", 1), ("pp", 1), ("gpus_per_node", 8), ("range_ratio", 0.8), ("seed", 0),
                     ("lengths", "numpy-legacy"), ("warmup", "none"), ("settings", {}), ("env", {}),
                     ("unexpressed", []), ("measured", {})):
            c.setdefault(k, v)
        c.setdefault("gpus", c["tp"] * c["dp"] * c["pp"])
        if "concurrency" in c:
            c.setdefault("num_prompts", 10 * c["concurrency"])
        elif "num_prompts" not in c or c["lengths"] != "blis":
            raise SystemExit(f"cell {c.get('id')}: a rate cell needs num_prompts and lengths: blis")
        c["client_protocol"] = protocol_of(c)
        if "id" not in c:
            load = f"c{c['concurrency']}" if "concurrency" in c else f"r{c['rate']}"
            c["id"] = f"{c.get('model', 'scn')}-{c['engine']}-tp{c['tp']}-{c['isl']}x{c['osl']}-{load}"
        if c["id"] in seen:
            raise SystemExit(f"duplicate cell id {c['id']}")
        apply_derived(c, derived)
        seen.add(c["id"])
        out.append(c)
    return out


DERIVED = os.path.join(E2E, "derived_settings.yaml")


def apply_derived(c, derived):
    """Settings derived from the vLLM code that ran (derived_settings.yaml), and cells not scoreable."""
    c.setdefault("notes", [])
    for rule in derived.get("block_size", []):
        if c.get("model") == rule["model"] and re.search(rule["id_regex"], c["id"]) \
                and "block_size" not in c["settings"]:
            c["settings"]["block_size"] = rule["block_size"]
            c["notes"].append({"block_size": rule["block_size"], "backend": rule.get("backend"),
                               "derivation": rule["derivation"], "citations": rule["citations"]})
            if rule.get("pin_differs"):
                c["unexpressed"] = c["unexpressed"] + [f"block_size {rule['block_size']} is the run's; "
                                                       f"the pin would resolve {rule.get('pin_block_size')}"]
    # Engine keys the run resolved and recorded in its own server.log (CONFIG_AUDIT.md); stated only
    # where the cell does not state the key. expressible() still drops and names any BLIS cannot state.
    for rule in derived.get("settings", []):
        if rule.get("model") in (None, c.get("model")) and re.search(rule["id_regex"], c["id"]):
            added = {k: v for k, v in rule["settings"].items() if k not in c["settings"]}
            if added:
                c["settings"].update(added)
                c["notes"].append({"settings": added, "derivation": rule["derivation"], "citations": rule["citations"]})
    # Facts of the run that BLIS has no field for: named in the cell's deviations, never approximated.
    for rule in derived.get("named_deviations", []):
        if re.search(rule["id_regex"], c["id"]):
            notes = [u["note"] if isinstance(u, dict) else u for u in rule["unexpressed"]]  # blis score's classified form
            c["unexpressed"] = c["unexpressed"] + [f"derived_settings.yaml: {u}" for u in notes
                                                   if f"derived_settings.yaml: {u}" not in c["unexpressed"]]
    for rule in derived.get("not_scoreable", []):
        if re.search(rule["id_regex"], c["id"]):
            c["not_scoreable"] = {"reason": rule["reason"], "derivation": rule["derivation"],
                                  "citations": rule["citations"]}
    c["recipe_settings"] = {k: c["settings"].pop(k) for k in RECIPE_SETTINGS if k in c["settings"]}


def recipe_args(c):
    """BLIS flags that carry the cell's recipe-only settings into the init document (empty if none)."""
    out = []
    for k, v in (c.get("recipe_settings") or {}).items():
        if RECIPE_SETTINGS[k] in BLIS_FLAGS:
            out += [RECIPE_SETTINGS[k], json.dumps(v, sort_keys=True)]
    return out


def recipe_settings_check(c, cmd, env):
    """--check: every recipe-only setting of the cell must arrive in the init document the recipe reads."""
    want = c.get("recipe_settings") or {}
    if not want:
        return {"ok": True, "settings": {}}
    missing = [RECIPE_SETTINGS[k] for k in want if RECIPE_SETTINGS[k] not in BLIS_FLAGS]
    if missing:
        return {"ok": False, "why": f"this BLIS has no {missing}: {sorted(want)} cannot reach the recipe"}
    d = tempfile.mkdtemp(prefix="recipe-check-")
    init = os.path.join(d, "init.jsonl")
    p = subprocess.run(cmd + recipe_args(c) + ["--exp-step-ir-init", init, "--horizon", "1000000"],
                       capture_output=True, cwd=REPO, env=env)
    if not os.path.exists(init):
        return {"ok": False, "why": "init run wrote nothing: " + p.stderr.decode(errors="replace")[-400:]}
    got = [json.loads(x) for x in open(init).read().splitlines() if x.strip()]
    shutil.rmtree(d, ignore_errors=True)
    bad = {}
    for g in got:
        st = (g.get("init", g).get("settings") or {})
        for k, v in want.items():
            if json.loads(json.dumps(st.get(k))) != json.loads(json.dumps(v)):
                bad[k] = {"want": v, "init_states": st.get(k)}
    return {"ok": not bad and bool(got), "settings": want, **({"mismatch": bad} if bad else {})}


def protocol_of(c):
    if c["lengths"] == "blis":
        return "blis"
    if c["measured"].get("source") == "vllm-ci-perf":
        return "repetitions"
    return "closed"


def repetitions_of(c):
    return int(c.get("repetitions", c["measured"].get("repetitions_per_row", 3)))


# ---------------------------------------------------------------- documents

ALIASES = {"cudagraph_mode": "compilation_config.cudagraph_mode"}


def normalize_settings(settings):
    """The cells file's settings as dotted engine-block paths."""
    flat = {}
    for k, v in settings.items():
        if k == "speculative" and isinstance(v, dict):
            for sk, sv in v.items():
                flat["speculative_config." + {"num_spec_tokens": "num_speculative_tokens"}.get(sk, sk)] = sv
        elif isinstance(v, dict):
            for sk, sv in v.items():
                flat[f"{k}.{sk}"] = sv
        else:
            flat[ALIASES.get(k, k)] = v
    return flat


def nest(flat):
    out = {}
    for k, v in flat.items():
        d = out
        parts = k.split(".")
        for p in parts[:-1]:
            d = d.setdefault(p, {})
        d[parts[-1]] = v
    return out


def scenario_doc(c, engine_paths, env, router_file):
    scn = {"kind": "Scenario", "name": c["id"], "engine": {"kind": c["engine"]}, "model": c["model"],
           "coefficients": COEFFICIENTS,
           "cluster": {"hardware": c["hardware"], "nodes": 1, "gpus_per_node": c["gpus_per_node"]}}
    engine = nest(engine_paths)
    if env:
        engine["env"] = {k: str(v) for k, v in env.items()}
    pool = {"role": "colocated", "nodes": 1,
            "parallel": {"tp": c["tp"], "pp": c["pp"], "dp": c["dp"],
                         "enable_expert_parallel": bool(c.get("enable_expert_parallel", False))},
            "engine": engine}
    dep = {"kind": "Deployment", "name": c["id"], "pools": [pool]}
    if router_file:
        dep["router"] = {"endpoint_picker_config": router_file}
    return ("# GENERATED by e2e/run_e2e.py from the cells file; experiment-only.\n"
            + yaml.safe_dump(scn, sort_keys=False) + "---\n" + yaml.safe_dump(dep, sort_keys=False))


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


def _row(rid, session, a, b, phase=None, group="", plen=0):
    row = [rid, "client", "t", "batch", session, 0, group, plen, "true", a, b, 0, 0, 0, 0, 0, "", 0, 0, 0, 0, "ok"]
    return row + ([phase] if phase is not None else [])


def write_trace(c, header, data):
    """Returns {request_id: (phase, index, input, output)} for the scored requests."""
    ins, outs = client_lengths(c)
    scored = {}
    rows = []
    if c["client_protocol"] == "closed":
        hdr = "trace_version: 4\ntime_unit: microseconds\nmode: generated\n"
        for i, (a, b) in enumerate(zip(ins, outs)):
            rows.append(_row(i, f"main-{i}", a, b))
            scored[i] = ("main", i, a, b)
        cols = TRACE_COLUMNS
    else:  # repetitions
        R, W, C = repetitions_of(c), int(c.get("num_warmups", VLLM_CI_WARMUPS)), c["concurrency"]
        phases = []
        rid = 0
        for k in range(1, R + 1):
            phases += [{"name": f"warmup{k}", "start": "after_drain", "concurrency": C},
                       {"name": f"main{k}", "start": "after_drain", "concurrency": C}]
            for j in range(W):  # request 0 with a unique cache_salt: a fresh prompt
                rows.append(_row(rid, f"w{k}-{j}", ins[0], outs[0], f"warmup{k}"))
                rid += 1
            for i, (a, b) in enumerate(zip(ins, outs)):
                # The whole prompt is prefix group i: repetition k resends repetition 1's prompt.
                rows.append(_row(rid, f"m{k}-{i}", 0, b, f"main{k}", f"prompt-{i}", a))
                scored[rid] = (f"main{k}", i, a, b)
                rid += 1
        hdr = ("trace_version: 4\ntime_unit: microseconds\nmode: generated\n"
               + yaml.safe_dump({"phases": phases}, sort_keys=False))
        cols = TRACE_COLUMNS + ["phase"]
    with open(header, "w") as f:
        f.write(hdr)
    with open(data, "w", newline="") as f:
        w = csv.writer(f)
        w.writerow(cols)
        w.writerows(rows)
    return scored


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


# ---------------------------------------------------------------- hosts

HW_MAP = os.path.join(E2E, "hardware_map.json")
_HW = None


def _short_cpu(model):
    return model.split(" (")[0].strip()


def hosts_of(c):
    """The serving host of each of the cell's measured repeats (e2e/hardware_map.json; metadata only):
    [{record, host_key, host_cpu, basis}]. host_key is the cluster label (several when the map only
    narrows it to a pool), with "@<n>t" for a partial-node allocation (torch default threads < 64)."""
    global _HW
    if _HW is None:
        _HW = json.load(open(HW_MAP)) if os.path.exists(HW_MAP) else {}
    m = c["measured"]
    if m.get("source") == "vllm-ci-perf":
        ci = _HW.get("vllm_ci_perf", {})
        return [{"record": None, "host_key": "vllm-ci-nebius-gpu-h200-sxm",
                 "host_cpu": "Intel Xeon Platinum 8468, 128 vCPU" if ci else "unknown",
                 "basis": ci.get("confidence", "no hardware map")[:120]}]
    ix = _HW.get("inferencex", {})
    clusters, points, runs = ix.get("clusters", {}), ix.get("points", {}), ix.get("runs", {})
    recs = m.get("records", [])
    run_ids = [u.split("/runs/")[1].split("/")[0] for u in m.get("runs", [])]
    out = []
    for j, rec in enumerate(recs):
        p = points.get(str(rec))
        threads = None
        if p is not None:
            cl = p["cluster"] if isinstance(p["cluster"], list) else [p["cluster"]]
            threads, basis = p.get("torch_default_threads"), p.get("cluster_basis", "")
        else:
            rid = run_ids[j] if len(run_ids) == len(recs) else (run_ids[0] if run_ids else None)
            pool = set()
            for k in (runs.get(rid, {}).get("points_by_cluster") or {}):
                v = json.loads(k.split(" | ")[0])
                pool.update(v if isinstance(v, list) else [v])
            cl, basis = sorted(pool) or ["unknown"], f"run {rid} pool only: the point's runner is not recorded"
        key = "|".join(sorted(cl))
        if threads and "h200-cw" in cl and threads < 64:
            key += f"@{threads}t"
        cpus = sorted({_short_cpu(clusters[x]["cpu_model"]) for x in cl if x in clusters}) or ["unknown"]
        cpu = " | ".join(cpus) + (f", {threads} torch threads" if threads else "")
        out.append({"record": rec, "host_key": key, "host_cpu": cpu, "basis": basis})
    return out


# ---------------------------------------------------------------- deviations

def pinned_version(engine):
    for e in json.load(open(os.path.join(REPO, "stack.json")))["engines"]:
        if e["kind"] == engine:
            return e["version"]
    return None


_FIELDS_CACHE = {}


def blis_fields(blis, scn_name, scn_dir, key):
    if key in _FIELDS_CACHE:
        return _FIELDS_CACHE[key]
    p = subprocess.run([blis, "fields", "--scenario", scn_name, "--scenarios", scn_dir],
                       capture_output=True, text=True, cwd=REPO)
    if p.returncode != 0:
        raise RuntimeError(f"blis fields: {p.stderr.strip()[-800:]}")
    _FIELDS_CACHE[key] = json.loads(p.stdout)["fields"]
    return _FIELDS_CACHE[key]


def expressible(fields, flat, env):
    """Split the settings and env into what BLIS can state and the named deviations: a key `blis
    fields` does not know, cannot write, or reports neither modelled nor proven inert is left out of
    the scenario (BLIS refuses a stated unmodelled key) and named."""
    by_path, by_name = {}, {}
    for f in fields:
        w = f.get("write_as") or {}
        if w.get("in") in ("engine", "engine.env") and w.get("path"):
            by_path[(w["in"], w["path"])] = f
        by_name[f.get("name")] = f
    kept, dev = {"engine": {}, "engine.env": {}}, []
    for where, keys in (("engine", flat), ("engine.env", env)):
        for k, v in keys.items():
            f = by_path.get((where, k))
            if f is None:
                g = by_name.get(k) or by_name.get(k.split(".")[-1])
                dev.append(f"{where}.{k}={v}: " + ("not a field BLIS knows" if g is None else
                           f"BLIS cannot state it (status {g.get('status')}, write_as {g.get('write_as')})"))
            elif f.get("status") not in ("modelled", "proven_inert"):
                dev.append(f"{where}.{k}={v}: status {f.get('status')}, left unstated")
            else:
                kept[where][k] = v
    return kept["engine"], kept["engine.env"], dev


def forwarded_settings(c, flat, stated, stated_env):
    """The recipe-only settings of a cell (stepir.py --recipe-settings): every engine key and env var of the cell
    that BLIS did not state, plus the cells file's recipe-only settings (RECIPE_SETTINGS, e.g. sampling). Nested
    as the init document's settings are ({"env": {...}, "compilation_config": {...}, "moe_backend": ...})."""
    out = nest({k: v for k, v in flat.items() if k not in stated})
    env = {k: str(v) for k, v in (c.get("env") or {}).items() if k not in stated_env}
    if env:
        out["env"] = env
    out.update(c.get("recipe_settings") or {})
    return out


def cell_deviations(c):
    out = []
    pin = pinned_version(c["engine"])
    if c.get("version") and pin and not pin.startswith(str(c["version"]).lstrip("v")):
        out.append(f"engine version: measured {c['version']}, BLIS runs the pin {pin}")
    for u in c["unexpressed"]:
        if c["client_protocol"] == "repetitions" and u.startswith(IMPLEMENTED):
            continue  # simulated (see the module docstring)
        out.append(f"named by the cells file: {u}")
    if c["client_protocol"] == "repetitions":
        out.append("vLLM CI: the salted ready-check request before each repetition's warm-ups is not simulated")
        out.append("vLLM CI: the 3 repetitions run back-to-back with no idle gap (BLIS carries no time-dependent state)")
    if c["lengths"] == "blis":
        out.append("lengths: drawn by BLIS's RNG, not the client's numpy stream (same distribution)")
    elif c["lengths"] == "numpy-legacy":
        out.append("lengths: the client's numpy TARGETS; the sent prompt can differ by the tokenizer's "
                   "decode/re-encode residual and server-added special tokens, not modelled")
    if c["dp"] > 1:
        out.append("dp > 1: ranks are replicas behind the llm-d router placing by requests in flight "
                   "(tools/harness/vllm-dp-lb.epp.yaml), as vLLM's internal DP balancer; its KV-pressure term is not modelled")
    return out


# ---------------------------------------------------------------- metrics

def median(xs):
    return statistics.median(xs) if xs else None


def phase_metrics(rows, gaps, gpus):
    ttft = [r["ttft_us"] / 1e3 for r in rows if r.get("ttft_us") is not None]
    tpot = [r["tpot_us"] / 1e3 for r in rows if r["output_tokens"] > 1 and r.get("tpot_us") is not None]
    t0 = min(r["arrival_us"] for r in rows)
    t1 = max(r["arrival_us"] + r["e2e_us"] for r in rows)
    out_tok = sum(r["output_tokens"] for r in rows)
    pooled = [g / 1e3 for r in rows for g in gaps.get(r["id"], [])]
    return {"median_ttft_ms": median(ttft), "median_tpot_ms": median(tpot), "median_itl_ms": median(pooled),
            "output_tput_per_gpu": out_tok / ((t1 - t0) / 1e6) / gpus, "requests": len(rows),
            "output_tokens": out_tok, "itl_gaps": len(pooled), "duration_s": (t1 - t0) / 1e6,
            "cached_tokens": sum(r.get("cached_local_tokens") or 0 for r in rows),
            "prompt_tokens": sum(r["prompt_tokens"] for r in rows)}


def metrics_of(res, c, scored, gaps):
    rows = res["request_rows"]
    q = res["requests"]
    problems = []
    expected = len(scored) if scored is not None else c["num_prompts"]
    if q["completed"] != q["generated"] or q.get("length_capped"):
        problems.append(f"requests {q}: not every request completed")
    done = {r["id"]: r for r in rows if r["fate"] == "completed"}
    by_phase = {}
    if scored is None:
        by_phase["main"] = list(done.values())
    else:
        for rid, (phase, i, a, b) in scored.items():
            r = done.get(f"request_{rid}")
            if r is None:
                problems.append(f"request_{rid} ({phase} #{i}) did not complete")
                continue
            if r["prompt_tokens"] != a or r["output_tokens"] != b:
                problems.append(f"request_{rid} ran {r['prompt_tokens']}/{r['output_tokens']}, targets {a}/{b}")
            by_phase.setdefault(phase, []).append(r)
    if sum(len(v) for v in by_phase.values()) != expected:
        problems.append(f"{sum(len(v) for v in by_phase.values())} scored requests completed, want {expected}")
    if gaps is None:
        problems.append("no gaps file: median_itl_ms falls back to the Result's icl_p50_ms")
    per = {ph: phase_metrics(rs, gaps or {}, c["gpus"]) for ph, rs in sorted(by_phase.items()) if rs}
    keys = ("median_ttft_ms", "median_tpot_ms", "median_itl_ms", "output_tput_per_gpu")
    out = {k: median([p[k] for p in per.values() if p[k] is not None]) for k in keys}
    if gaps is None:
        out["median_itl_ms"] = res["metrics"].get("icl_p50_ms", {}).get("value")
    m = res["metrics"]
    out.update({"phases": per, "problems": problems,
                "blis_result": {k: m[k]["value"] for k in ("ttft_p50_ms", "tpot_p50_ms", "icl_p50_ms",
                                                            "itl_p50_ms", "output_tok_s_per_gpu", "preemptions")
                                if k in m}})
    return out


# ---------------------------------------------------------------- run

def build_blis():
    d = tempfile.mkdtemp(prefix="blis-e2e-")
    out = os.path.join(d, "blis")
    subprocess.run(["go", "build", "-buildvcs=false", "-o", out, "."], cwd=REPO, check=True)
    return out


def cell_recipe(c):
    """The step recipe for the cell's measured engine version. BLIS's init line carries BLIS's pin
    (s.UpstreamVersion), not the measured one, so the cell's version is passed as --recipe:
    '0.22.0' -> vllm-0.22.0; '0.35.0-dev+g<sha> (...)' -> vllm-0.35.0 (stepmodel.recipe_for's rule);
    the custom 'minimax-m3' image has no release number -> vllm-0.35.0, the only recipe with the
    MiniMax-M3 layers (named a deviation)."""
    v = str(c.get("version") or "")
    if not re.match(r"^v?\d", v):
        return "vllm-0.35.0", f"engine version {v!r} has no release number: step recipe vllm-0.35.0"
    v = v.split()[0].split("+")[0].replace("-dev", "").lstrip("v")
    name = f"vllm-{v}"
    if not os.path.exists(os.path.join(EXP, "step", "recipes", name + ".py")):
        return "vllm-0.35.0", f"no step recipe for {v}: vllm-0.35.0"
    return name, None


def prepare(c, args, blis):
    """Write the cell's documents; return (command, scored, record)."""
    docs = os.path.join(args.out, "docs", c["id"])
    os.makedirs(docs, exist_ok=True)
    rec = {"id": c["id"], "mode": args.mode, "client_protocol": c["client_protocol"],
           "cell": {k: v for k, v in c.items() if k != "measured"}}
    field_dev = []
    if c.get("scenario"):
        scn_dir, scn_name = os.path.dirname(os.path.abspath(c["scenario"])), os.path.basename(c["scenario"])
    else:
        scn_dir, scn_name = docs, c["id"] + ".yaml"
        router = None
        if c["dp"] > 1:
            router = "vllm-dp-lb.epp.yaml"
            shutil.copy(DP_ROUTER, os.path.join(docs, router))
        flat = normalize_settings(c["settings"])
        # Ask BLIS which of the cell's settings it can state: `blis fields` on the deployment with
        # every setting and no env (an env var BLIS does not model is refused at load), else on the
        # bare deployment.
        path = os.path.join(scn_dir, scn_name)
        fields, err = None, None
        for trial in (flat, {}):
            with open(path, "w") as f:
                f.write(scenario_doc(c, trial, {}, router))
            try:
                fields = blis_fields(blis, scn_name, scn_dir, sha256_file(path))
                break
            except RuntimeError as e:
                err = err or e  # report the full deployment's refusal
        if fields is None:
            raise err
        settings, envs, field_dev = expressible(fields, flat, c["env"])
        with open(path, "w") as f:
            f.write(scenario_doc(c, settings, envs, router))
        # What BLIS could not state still reaches the step recipe (hook mode): the run's own engine keys and env,
        # forwarded to stepir.py --recipe-settings, so the recipe resolves the kernels the run dispatched (e.g.
        # VLLM_MXFP4_USE_MARLIN -> Marlin MXFP4 MoE) instead of its defaults. BLIS's scenario and init are unchanged.
        rec["recipe_settings"] = forwarded_settings(c, flat, settings, envs)
    common = ["--scenario", scn_name, "--scenarios", scn_dir, "--seed", str(c["seed"]),
              "--timeout", "-1", "--log", "error", "--format", "json"]
    spec_dev = []
    if any(k.startswith("speculative_config.") for k in normalize_settings(c["settings"])):
        # BLIS's existing acceptance default (PREREG2 section 5): the registry profile, which
        # publishes the coding category only, thinking off (the client sends raw /v1/completions
        # text, no chat template). Never fit to these rows.
        common += ["--speculative-category", "coding", "--speculative-thinking", "off"]
        spec_dev.append("speculative acceptance: the registry's coding/thinking-off profile; acceptance on "
                        "random-token prompts is unknown")
    scored = None
    if c["client_protocol"] == "blis":
        spec = os.path.join(docs, "workload.yaml")
        with open(spec, "w") as f:
            f.write(workload_spec_doc(c))
        cmd = [blis, "run", "--workload-spec", spec] + common
        rec["workload"] = {"workload_spec": spec, "sha256": sha256_file(spec)}
    else:
        h, d = os.path.join(docs, "trace.yaml"), os.path.join(docs, "trace.csv")
        scored = write_trace(c, h, d)
        cmd = [blis, "replay", "--trace-header", h, "--trace-data", d]
        if c["client_protocol"] == "closed":
            cmd += ["--session-mode", "closed-loop", "--concurrent-sessions", str(c["concurrency"]),
                    "--total-sessions", str(c["num_prompts"])]
        else:  # phased: the header's drain-gated phases gate it (a phased trace is not pooled)
            cmd += ["--session-mode", "fixed"]
        cmd += common
        rec["workload"] = {"trace_header": h, "trace_data": d, "sha256": sha256_file(d)}
    rec["scenario"] = os.path.join(scn_dir, scn_name)
    rec["scenario_sha256"] = sha256_file(rec["scenario"])
    rec["deviations"] = cell_deviations(c) + field_dev + spec_dev
    rec["hosts"] = hosts_of(c)
    return cmd, scored, rec


def run_cell(c, args, blis):
    t_start = time.time()
    if c.get("not_scoreable"):
        return {"id": c["id"], "mode": args.mode, "skipped": c["not_scoreable"]["reason"],
                "not_scoreable": c["not_scoreable"], "wall_s": 0.0}
    try:
        cmd, scored, rec = prepare(c, args, blis)
    except RuntimeError as e:
        return {"id": c["id"], "mode": args.mode, "error": str(e), "wall_s": time.time() - t_start}
    env = dict(os.environ)
    env["GOMAXPROCS"] = str(args.gomaxprocs)
    env.setdefault("OMP_NUM_THREADS", "1")
    if args.check:
        p = subprocess.run(cmd + ["--check"], capture_output=True, cwd=REPO, env=env)
        try:
            chk = json.loads(p.stdout)
        except ValueError:
            chk = {"valid": False, "refusals": [p.stderr.decode(errors="replace")[-1500:]]}
        chk["recipe_settings"] = recipe_settings_check(c, cmd, env)
        rec.update(check=chk, wall_s=time.time() - t_start)
        return rec
    if args.mode == "hook" and c["dp"] > 1:
        rec.update(skipped="baseline-only: the step IR refuses dp > 1", wall_s=time.time() - t_start)
        return rec
    rec["command"] = cmd
    if args.mode == "baseline":
        # BLIS's own pricing does not read the host: one run serves every repeat's host.
        runs = {"all": None}
    else:
        _, dev = cell_recipe(c)
        if dev:
            rec.setdefault("deviations", []).append(dev)
        runs = {}
        for h in rec["hosts"]:
            runs.setdefault(h["host_key"], h["host_cpu"])
    rec["runs"] = {}
    for key, cpu in runs.items():
        e = dict(env)
        ccmd = list(cmd)
        if args.mode == "hook":
            host = (["--exp-host-key", key, "--exp-host-cpu", cpu] if key else []) + recipe_args(c)
            lost = [k for k in (c.get("recipe_settings") or {}) if RECIPE_SETTINGS[k] not in BLIS_FLAGS
                    and k not in (rec.get("recipe_settings") or {})]
            if lost and f"recipe settings {lost} not forwarded" not in " ".join(rec.get("deviations", [])):
                rec.setdefault("deviations", []).append(
                    f"recipe settings {lost} not forwarded: this BLIS has no {[RECIPE_SETTINGS[k] for k in lost]} "
                    "(the recipe prices its generation_config default)")
            ir = cell_ir(c, cmd + host, env, args, rec)
            if ir is None:
                if "not_ported" not in rec:
                    rec["error"] = rec.get("ir_error", "no step IR")
                break
            ccmd = cmd + host + ["--exp-step-ir", ir]
            rec.setdefault("step_ir", {})[key] = ir
            rec.setdefault("step_pricer", {})[key] = "ir"
        tag = c["id"] if key == "all" else c["id"] + "." + key.replace("|", "+").replace("@", "-")
        old = None
        if c["id"] in args.reuse_ids or os.path.exists(os.path.join(args.out, tag + ".done")):
            old = reuse_run(args.out, tag, c, scored)
        rec["runs"][key] = old or simulate(ccmd, e, args.out, tag, c, scored)
    if not rec["runs"]:
        rec["wall_s"] = time.time() - t_start
        return rec
    first = next(iter(rec["runs"].values()))
    if "error" in first:
        rec["error"] = first["error"]
    else:
        # The cell's metrics: the run for the host most of its repeats ran on (all hosts, baseline).
        if args.mode == "hook":
            top = max(runs, key=lambda k: sum(h["host_key"] == k for h in rec["hosts"]))
            first = rec["runs"][top]
            if "error" in first:
                rec["error"] = first["error"]
        rec["metrics"] = first.get("metrics")
        rec["revisions"] = first.get("revisions")
    rec["wall_s"] = time.time() - t_start
    return rec


_IRX = {}


def _ir_index(c, blis, recipe, ep, theta):
    """The cell's entry in the IR index (<ir-dir>/cells/): a hash of everything the cell's IR is a function of
    (the cell, this runner, the blis binary, every experiment source, the theta, the MoE draws), so a cell whose
    IR exists starts BLIS at once, with no init run and no Python."""
    if not _IRX:
        sys.path.insert(0, os.path.join(EXP, "step"))
        import stepir
        h = lambda p: hashlib.sha256(open(p, "rb").read()).hexdigest()
        _IRX.update(stepir=stepir, tree=stepir._tree_digest(), blis=h(blis), self=h(os.path.abspath(__file__)))
    th = hashlib.sha256(open(theta, "rb").read()).hexdigest() if theta else None
    return hashlib.sha256(json.dumps(dict(cell=c, recipe=recipe, ep=ep, theta=th, tree=_IRX["tree"], blis=_IRX["blis"],
                                          runner=_IRX["self"], draws=_IRX["stepir"]._draws(), ir=_IRX["stepir"].IR_VERSION),
                                     sort_keys=True, default=str).encode()).hexdigest()[:24]


def cell_ir(c, cmd, env, args, rec):
    """The cell's step IR path (built or reused), or None when the deployment has an op with no Go closed form.
    The init document is the one BLIS states: one `--exp-step-ir-init` run with a 1 s horizon (skipped when the
    IR index already holds the cell)."""
    t0 = time.time()
    recipe, _ = cell_recipe(c)
    ep = c["tp"] if c.get("enable_expert_parallel") else 1
    theta = os.path.abspath(args.theta) if args.theta else None
    idx = os.path.join(args.ir_dir, "cells", _ir_index(c, cmd[0], recipe, ep, theta))
    if os.path.exists(idx):
        ir = open(idx).read().strip()
        if os.path.exists(ir):
            rec.setdefault("ir_build_s", 0.0)
            rec["ir_build_s"] += time.time() - t0
            return ir
    d = tempfile.mkdtemp(prefix="stepir-init-")
    init = os.path.join(d, "init.jsonl")
    p = subprocess.run(cmd + ["--exp-step-ir-init", init, "--horizon", "1000000"], capture_output=True, cwd=REPO, env=env)
    if p.returncode != 0 or not os.path.exists(init):
        rec["ir_error"] = "init run: " + p.stderr.decode(errors="replace")[-1500:]
        return None
    lines = sorted(set(open(init).read().splitlines()))
    if len(lines) != 1:
        rec["ir_error"] = f"init run: {len(lines)} distinct init documents (one deployment expected)"
        return None
    gen = [sys.executable, "-I", os.path.join(EXP, "step", "stepir.py"), "--init-file", init, "--ep", str(ep),
           "--recipe", recipe, "--out-dir", args.ir_dir]
    if theta:
        gen += ["--theta", theta]
    rs = rec.get("recipe_settings") or {}
    if rs:
        gen += ["--recipe-settings", json.dumps(rs, sort_keys=True)]
    # Cells that share a configuration key share one IR (stepir.py's --out-dir cache key: the priced init, i.e. the
    # init without the serving host, plus ep, recipe, theta and the sources): the first builds it under a lock and
    # the others, whatever their host, ISL, OSL or concurrency, wait and reuse it instead of lowering it again.
    # (max_model_len stays in the key: stepir reads it, e.g. the prep_mrv1 template's mml.)
    doc = json.loads(lines[0])
    doc = doc.get("init", doc)
    doc = dict(doc, settings={k: v for k, v in (doc.get("settings") or {}).items() if k not in ("host_cpu", "host_key")})
    lk = hashlib.sha256(json.dumps([doc, ep, recipe, theta] + ([rs] if rs else []), sort_keys=True).encode()).hexdigest()[:24]
    os.makedirs(os.path.join(args.ir_dir, "locks"), exist_ok=True)
    with open(os.path.join(args.ir_dir, "locks", lk), "w") as lf:
        fcntl.flock(lf, fcntl.LOCK_EX)
        q = subprocess.run(gen, capture_output=True, cwd=REPO, env=env)
    rec.setdefault("ir_build_s", 0.0)
    rec["ir_build_s"] += time.time() - t0
    if q.returncode == 3:
        rec["not_ported"] = q.stderr.decode(errors="replace").strip().splitlines()[-1][-600:]
        return None
    if q.returncode != 0:   # a generator crash fails this cell (reported), never the whole run
        err = q.stderr.decode(errors="replace").strip().splitlines()
        rec["ir_error"] = f"stepir.py exit {q.returncode}: " + " | ".join(err[-3:])[-1500:]
        return None
    ir = q.stdout.decode().strip().splitlines()[-1]
    os.makedirs(os.path.dirname(idx), exist_ok=True)
    with open(idx + f".tmp{os.getpid()}", "w") as f:
        f.write(ir + "\n")
    os.replace(idx + f".tmp{os.getpid()}", idx)
    shutil.rmtree(d, ignore_errors=True)
    return ir


def reuse_run(out_dir, tag, c, scored):
    """A finished run's metrics from its saved Result and gaps (--reuse), or None."""
    rp, gp = os.path.join(out_dir, tag + ".result.json.gz"), os.path.join(out_dir, tag + ".gaps.jsonl.gz")
    if not (os.path.exists(rp) and os.path.exists(gp)):
        return None
    res = json.loads(gzip.open(rp).read())
    gaps = {}
    for line in gzip.open(gp).read().splitlines():
        g = json.loads(line)
        gaps[g["id"]] = g["gaps_us"]
    return {"reused": True, "metrics": metrics_of(res, c, scored, gaps), "revisions": res.get("revisions")}


def simulate(cmd, env, out_dir, tag, c, scored):
    gaps_path = os.path.join(out_dir, tag + ".gaps.jsonl")
    if os.path.exists(gaps_path):
        os.remove(gaps_path)
    t_sim = time.time()
    p = subprocess.run(cmd + [GAPS_FLAG, gaps_path], capture_output=True, cwd=REPO, env=env)
    out = {"sim_wall_s": time.time() - t_sim}
    if p.returncode != 0:
        out["error"] = p.stderr.decode(errors="replace")[-2000:]
        return out
    res = json.loads(p.stdout)
    with open(os.path.join(out_dir, tag + ".result.json.gz"), "wb") as raw, \
            gzip.GzipFile(fileobj=raw, mode="wb", mtime=0) as f:
        f.write(p.stdout)
    gaps = None
    done = os.path.join(out_dir, tag + ".done")
    if os.path.exists(gaps_path):
        gaps = {}
        with open(gaps_path, "rb") as f:
            blob = f.read()
        for line in blob.splitlines():
            g = json.loads(line)
            gaps[g["id"]] = g["gaps_us"]
        with open(gaps_path + ".gz", "wb") as raw, gzip.GzipFile(fileobj=raw, mode="wb", mtime=0) as f:
            f.write(blob)
        os.remove(gaps_path)
        open(done, "w").close()
    out["metrics"] = metrics_of(res, c, scored, gaps)
    out["revisions"] = res.get("revisions")
    return out


def fmt(r):
    if "error" in r:
        return f"{r['id']}: ERROR {r['error'][-400:]}"
    if "not_ported" in r:
        return f"{r['id']}: NOT YET PORTED ({r['not_ported']})"
    if "skipped" in r:
        return f"{r['id']}: SKIPPED ({r['skipped']})"
    if "check" in r:
        ch = r["check"]
        rs = ch.get("recipe_settings") or {}
        return (f"{r['id']}: check valid={ch.get('valid')}" + ("" if ch.get("valid") else f" {ch.get('refusals')}")
                + (f", recipe settings {'reach the recipe' if rs.get('ok') else 'LOST: ' + str(rs.get('why') or rs.get('mismatch'))}"
                   if rs.get("settings") or not rs.get("ok", True) else ""))
    m = r["metrics"]

    def f(v, spec):
        return "-" if v is None else format(v, spec)
    return (f"{r['id']}: ttft {f(m['median_ttft_ms'], '.2f')} ms, tpot {f(m['median_tpot_ms'], '.3f')} ms, "
            f"itl {f(m['median_itl_ms'], '.3f')} ms, {f(m['output_tput_per_gpu'], '.1f')} tok/s/gpu, "
            f"{r['wall_s']:.1f}s, hosts {sorted({h['host_key'] for h in r.get('hosts', [])})}" + (f"  PROBLEMS {m['problems']}" if m["problems"] else ""))


def main():
    ap = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    ap.add_argument("--cells", required=True, nargs="+")
    ap.add_argument("--mode", choices=["baseline", "hook"], default="baseline")
    ap.add_argument("--check", action="store_true", help="build documents and run the start-up checks only")
    ap.add_argument("--theta", help="theta JSON passed to stepir.py (default: its own default)")
    ap.add_argument("--ir-dir", default=os.path.join(E2E, "results", "stepir"), help="step IR cache directory")
    ap.add_argument("--blis", help="a built blis binary (default: build one)")
    ap.add_argument("--out", help="output directory (default e2e/results/<mode>)")
    ap.add_argument("--only", help="comma-separated cell ids")
    ap.add_argument("--jobs", type=int, default=max(1, (os.cpu_count() or 2) // 3))
    ap.add_argument("--gomaxprocs", type=int, default=2)
    ap.add_argument("--reuse-log", nargs="*", default=[],
                    help="logs of an interrupted run: cells they list as finished are reused from their saved "
                         "Result and gaps (runs that wrote a .done marker are always reused)")
    ap.add_argument("--wall-hints", nargs="*", default=[],
                    help="summary.json files of earlier runs: cells start longest-first by their recorded wall_s "
                         "(cells without a hint first), so the slowest cell never starts last. Order changes no "
                         "result: each cell is its own BLIS run")
    args = ap.parse_args()
    args.reuse_ids = set()
    for lp in args.reuse_log:
        for line in open(lp):
            m = re.match(r"^(\S+): ttft ", line)
            if m:
                args.reuse_ids.add(m.group(1))
    args.out = os.path.abspath(args.out or os.path.join(E2E, "results", args.mode + ("-check" if args.check else "")))
    os.makedirs(args.out, exist_ok=True)
    cells = [c for path in args.cells for c in load_cells(path)]
    if args.only:
        want = set(args.only.split(","))
        cells = [c for c in cells if c["id"] in want]
    # Cells whose step model shares an op-cache key (code/theta/graph/config) run next to each other.
    cells.sort(key=lambda c: (c["model"], cell_recipe(c)[0], c["tp"], c["dp"], bool(c.get("enable_expert_parallel")),
                              json.dumps(c.get("settings") or {}, sort_keys=True), c["isl"], c["osl"], c["concurrency"]))
    if args.wall_hints:
        hint = {}
        for hp in args.wall_hints:
            if os.path.exists(hp):
                for r in json.load(open(hp)).get("cells", []):
                    w = max([r.get("wall_s") or 0] + [x.get("sim_wall_s") or 0 for x in (r.get("runs") or {}).values()])
                    if w > 0:
                        hint[r["id"]] = max(hint.get(r["id"], 0), w)
        cells.sort(key=lambda c: -hint.get(c["id"], float("inf")))   # stable: ties keep the cache-sharing order
    blis = os.path.abspath(args.blis) if args.blis else build_blis()
    hp = subprocess.run([blis, "run", "--help"], capture_output=True, text=True).stdout
    BLIS_FLAGS.update(f for f in set(RECIPE_SETTINGS.values()) | {GAPS_FLAG, "--exp-step-ir", "--exp-step-ir-init"}
                      if f in hp)
    # One `blis fields` per deployment shape, done serially before the pool so the cache is shared.
    recs, t0 = [], time.time()
    with cf.ThreadPoolExecutor(args.jobs) as ex:
        futs = [ex.submit(run_cell, c, args, blis) for c in cells]
        for fu in cf.as_completed(futs):
            r = fu.result()
            recs.append(r)
            print(fmt(r), flush=True)
    # A run over some cells (--only) updates their records in an existing summary, keeping the rest.
    spath = os.path.join(args.out, "summary.json")
    if os.path.exists(spath):
        old = json.load(open(spath))
        if old.get("mode") == args.mode and old.get("check") == args.check:
            done = {r["id"] for r in recs}
            recs += [r for r in old["cells"] if r["id"] not in done]
    recs.sort(key=lambda r: r["id"])
    summary = {"mode": args.mode, "check": args.check,
               "cells_files": {os.path.abspath(p): sha256_file(p) for p in args.cells},
               "blis": blis, "wall_s": time.time() - t0,
               "pinned_engines": json.load(open(os.path.join(REPO, "stack.json")))["engines"], "cells": recs}
    with open(os.path.join(args.out, "summary.json"), "w") as f:
        json.dump(summary, f, indent=1)
    if args.check:
        bad = [r["id"] for r in recs if "error" in r or ("check" in r and not r["check"].get("valid"))]
        # assertion: every cell's recipe-only settings (sampling) reach the recipe's init document
        lost = [r["id"] for r in recs if "check" in r and not (r["check"].get("recipe_settings") or {}).get("ok", True)]
        if lost:
            why = next(r["check"]["recipe_settings"].get("why") or r["check"]["recipe_settings"].get("mismatch")
                       for r in recs if r["id"] == lost[0])
            print(f"ASSERTION FAILED: recipe settings do not reach the recipe for {len(lost)} cells (e.g. {lost[0]}: {why})")
            bad += [i for i in lost if i not in bad]
    else:
        bad = [r["id"] for r in recs if "error" in r or ("metrics" in r and r["metrics"]["problems"])]
    print(f"{len(recs)} cells -> {args.out}/summary.json in {time.time() - t0:.0f}s"
          + (f"; FAILED/PROBLEMS ({len(bad)}): {bad}" if bad else ""))
    return 1 if bad else 0


if __name__ == "__main__":
    sys.exit(main())
