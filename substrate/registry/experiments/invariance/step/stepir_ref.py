"""stepir_ref.py: stepmodel.py's reference step prices, the Python side of the Go IR parity check (PORTING.md).

  python stepir_ref.py --init-file init.jsonl --ep EP --recipe R [--theta T] [--batches steps.jsonl] [--synth N] --out ref.jsonl

Writes one {"b": [[new, ctx], ...], "t": seconds} line per distinct batch: the batches of --batches (lines with a
"b" field, e.g. a BLIS steplog), plus N synthetic batches spanning the IR's bounds (stepir.synth_batches, seed 7).
Feed the IR and this file to the Go test: EXPSTEP_PARITY_IR=ir.json EXPSTEP_PARITY_REF=ref.jsonl
go test ./engines/vllm/vllmengine/expstep/ -run TestParityExternal -v."""
import argparse
import json
import os
import sys

sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
import stepmodel as SM  # noqa: E402
import stepir  # noqa: E402

ap = argparse.ArgumentParser()
ap.add_argument("--init-file", required=True)
ap.add_argument("--ep", type=int, default=1)
ap.add_argument("--recipe", required=True)
ap.add_argument("--theta")
ap.add_argument("--batches")
ap.add_argument("--synth", type=int, default=3000)
ap.add_argument("--out", required=True)
a = ap.parse_args()
init = json.loads(open(a.init_file).readline())
init = init.get("init", init)
sm = SM._model_from_init(init, stepir.Args(a.ep, a.recipe, a.theta))
sm.enable_disk_cache()
bs = [json.loads(ln)["b"] for ln in open(a.batches) if '"b"' in ln] if a.batches else []
mml = int((init.get("settings") or {}).get("max_model_len") or 9472)
bs += [list(map(list, b)) for b in stepir.synth_batches(sm.cfg, mml, n=a.synth, seed=7)]
seen = set()
with open(a.out, "w") as out:
    for b in bs:
        k = tuple(map(tuple, b))
        if k in seen:
            continue
        seen.add(k)
        out.write(json.dumps({"b": b, "t": sm.step(b)}) + "\n")
sm.flush()
print(f"stepir_ref: {len(seen)} batches -> {a.out}", file=sys.stderr)
