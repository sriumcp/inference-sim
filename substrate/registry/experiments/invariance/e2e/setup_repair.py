"""setup_repair.py <cells.yaml> <out.yaml>: the cells whose description lacks something the published records state. Changes the description of a run only, never the simulator (PREREG4, amendment UU, outcome).
Reads the settings cache of make_cells_bw.py and the public server logs. Two repairs: engine flags that the logged arguments hold and the cell does not,
and prompt_token_scale where the server log shows that DeepSeek-R1 prompts reached SGLang v0.5.10 and v0.5.11 as about five times the tokens asked for."""
import collections, glob, json, os, re, sys, urllib.request
import numpy as np, yaml
C = os.path.expanduser("~/.cache/blis-invariance/e2e/inferencex/"); LOGS = C + "server_logs/"; os.makedirs(LOGS, exist_ok=True)
R = {f.split("/")[-1][:-5]: f for f in glob.glob(C + "*/reproduce/*.json")}
SGL = {"fp8_gemm_runner_backend": "--fp8-gemm-runner-backend", "linear_attn_decode_backend": "--linear-attn-decode-backend",
       "linear_attn_prefill_backend": "--linear-attn-prefill-backend", "cuda_graph_max_bs_decode": "--cuda-graph-max-bs-decode"}
VLLM = ("prefill_schedule_interval", "enable_chunked_prefill", "attention_backend", "enable_flashinfer_autotune", "linear_backend")


def release(v): return tuple(int(x) for x in re.findall(r"\d+", v)[:3])


def prompt_scale(c):
    """Prompt tokens the server prefilled over the tokens the client drew (numpy, seed 0, uniform on [0.8 L, L]) and
    those of its warm-up, 2 * concurrency copies of request 0."""
    n = c["measured"]["records"][0]; f = f"{LOGS}{n}.txt"
    if not os.path.exists(f):
        q = urllib.request.Request(f"https://inferencex.semianalysis.com/api/v1/server-log?id={n}", headers={"User-Agent": "python"})
        open(f, "wb").write(urllib.request.urlopen(q, timeout=120).read())
    server = sum(int(m[1]) for m in re.finditer(r"Prefill batch.*?#new-token: (\d+)", open(f, errors="ignore").read()))
    drawn = np.random.RandomState(0).randint(int(c["isl"] * 0.8), c["isl"] + 1, size=c["num_prompts"])
    return server / (drawn.sum() + 2 * c["concurrency"] * drawn[0])


out, why = [], collections.Counter()
for c in yaml.load(open(sys.argv[1]), yaml.CSafeLoader):
    f = R.get(str(c["measured"]["records"][0])); a = {}
    if f: a = (((json.load(open(f)).get("logs") or {}).get("engine") or {}).get("engine_args") or {}).get("args") or {}
    d = dict(c); found = []
    if c["engine"] == "sglang":
        argv = c["server_args"]["argv"]
        for k, w in SGL.items():
            stated = any(x.startswith(w + "=") for x in argv)
            graphs = k == "cuda_graph_max_bs_decode" and (release(c["version"]) < (0, 5, 14) or any(x.startswith("--cuda-graph-max-bs=") for x in argv))
            if a.get(k) not in (None, "auto") and not stated and not graphs: found.append(f"{w}={a[k]}")
        if found: d["server_args"] = dict(c["server_args"], argv=argv + found)
        if c["model"].startswith("deepseek-r1") and release(c["version"]) in ((0, 5, 10), (0, 5, 11)) and "prompt_token_scale" not in c:
            s = prompt_scale(c)
            if s >= 1.3: d["prompt_token_scale"] = round(float(s), 4); found.append("prompt_token_scale")
    else:
        new = {k: a[k] for k in VLLM if a.get(k) is not None and k not in json.dumps(c)}
        if new: d["settings"] = dict(c["settings"], **new); found += [f"{k}={v}" for k, v in new.items()]
    if found:
        out.append(d); why.update((c["engine"], c["model"], x.split("=")[0]) for x in found)
for k, v in sorted(why.items()): print(*k, v)
yaml.dump(out, open(sys.argv[2], "w"), Dumper=yaml.CSafeDumper, sort_keys=False); print(len(out), "cells repaired")
