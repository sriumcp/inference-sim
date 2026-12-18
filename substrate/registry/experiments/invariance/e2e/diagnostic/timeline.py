# Per-record vLLM scheduler timeline from the periodic stats lines (10 s), InferenceX DEV logs only.
import json, sys, os, re
rows = json.load(open(sys.argv[1])); logdir = sys.argv[2]
pat = re.compile(r"INFO (\d\d-\d\d \d\d:\d\d:\d\d) \[loggers\.py:\d+\] Engine (\d+): Avg prompt throughput: ([\d.]+) tokens/s, Avg generation throughput: ([\d.]+) tokens/s, Running: (\d+) reqs, Waiting: (\d+) reqs, GPU KV cache usage: ([\d.]+)%")
out = {}
for r in rows:
    t = open(os.path.join(logdir, f"server_{r['record']}.log"), errors="replace").read().replace("\r", "\n")
    out[str(r["record"])] = {"cell": r["cell"], "cols": ["time", "engine", "prompt_tok_s", "gen_tok_s", "running", "waiting", "kv_pct"],
                             "rows": [[m[0], int(m[1]), float(m[2]), float(m[3]), int(m[4]), int(m[5]), float(m[6])] for m in pat.findall(t)]}
json.dump(out, open(sys.argv[3], "w"))
print(sum(len(v["rows"]) for v in out.values()), sum(1 for v in out.values() if not v["rows"]))
