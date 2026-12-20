"""W4 parity fixtures (development time only; DESIGN_R4 R2: Python never runs when blis is built or run).

Lowers gpt-oss-120b through the round-3 pin recipe (step/recipes/vllm-0.35.0.py) and writes, per tensor-parallel
size, every op's launches at every key a fixed batch set reaches, and each batch's step price at the θ of record.
The layered Go core's parity tests (substrate/kernel/layered/...) read the gzip JSON this writes.

    venv/bin/python w4/fixtures.py OUT.json.gz [--tp 1,2,4,8] [--model NAME] [--ep TPS] [--serve JSON]
"""
import argparse, gzip, json, math, os, sys

HERE = os.path.dirname(os.path.abspath(__file__))
STEP = os.path.join(os.path.dirname(HERE), "step")
sys.path.insert(0, STEP)
os.environ.setdefault("STEPMODEL_SLOW", "0")
import stepmodel as SM  # noqa: E402

FIELDS = ["alt", "grid", "occ", "units", "u_tc_bf16", "u_tc_fp8", "u_tc_tf32", "u_cc", "u_sfu", "skew", "hbm_bytes",
          "l2_bytes", "dep", "graph", "link_bytes", "link_steps", "nvls_bytes", "net_bytes", "net_steps", "pcie_bytes",
          "pcie_steps", "comm_sms", "mma_v2", "ilp", "host_ops", "u_chain", "u_mchain", "u_gdep", "smem_bytes", "stream"]


def batches():
    out = []
    for B in (1, 2, 4, 8, 16, 32, 64, 128, 256):
        for c in (1000, 8000):
            out.append([[1, c]] * B)
    for P in (1, 17, 512, 1024, 2048, 8192):
        out.append([[P, 0]])
    out.append([[512, 4096]])
    for B in (1, 4, 32):
        out.append([[1, 1500]] * B + [[1024, 0]])
        out.append([[1, 900]] * B + [[300, 2000]])
    return out


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("out")
    ap.add_argument("--tp", default="1,2,4,8")
    ap.add_argument("--model", default="gpt-oss-120b")
    ap.add_argument("--ep", default="", help="comma list of tp values that run expert parallelism")
    ap.add_argument("--serve", default="{}", help="JSON of extra serve settings (e.g. {\"kv_cache_dtype\": \"fp8\"})")
    a = ap.parse_args()
    doc = {"model": a.model, "recipe": "vllm-0.35.0", "configs": []}
    eps = {int(x) for x in a.ep.split(",") if x}
    for tp in [int(x) for x in a.tp.split(",")]:
        serve = dict(json.loads(a.serve), tp=tp)
        if tp in eps:
            serve["enable_expert_parallel"] = True
        m = SM.StepModel(a.model, serve=serve, theta=os.path.join(os.path.dirname(HERE), "breadth", "results", "breadth-h200_sxm-r11a-physical-safe.json"))
        doc["theta"] = os.path.basename(m.theta_path)
        cfg = {k: v for k, v in m.cfg.items() if isinstance(v, (int, float, str, bool)) and not k.startswith("_")}
        cfg["nl"] = m.cfg["_nl"]
        keys = {}
        steps = []
        for b in batches():
            sig = tuple((int(x), int(y)) for x, y in b)
            geo = m.recipe.geometry(sig, m.cfg)
            t, info = m.step(b, detail=True)
            ops = {}
            for op in m.ops:
                k = op.key(geo)
                if k is None or op.rep(geo) <= 0:
                    continue
                keys.setdefault(op.name, set()).add(k)
                G, H, n, gs = m._op_price(op, k)
                ops[op.name] = {"key": list(k), "rep": op.rep(geo), "G": G, "H": H}
            steps.append({"batch": b, "t": t, "mode": info["mode"], "G": info["G"], "H": info["H"],
                          "replays": info["replays"], "host": info["host"], "ops": ops,
                          "geo": {k: v for k, v in info["geo"].items() if isinstance(v, (int, float, str))}})
        lows = []
        for op in m.ops:
            for k in sorted(keys.get(op.name, ())):
                L = op.lower(k)
                rows = []
                if L is not None and len(L):
                    for _, r in L.iterrows():
                        d = {f: float(r[f]) for f in FIELDS}
                        d["name"] = str(r["name"])
                        rows.append(d)
                lows.append({"op": op.name, "stage": op.stage, "key": list(k), "launches": rows})
        doc["configs"].append({"tp": tp, "cfg": cfg, "lowered": lows, "steps": steps})
        print(f"tp{tp}: {len(lows)} op keys, {len(steps)} steps", file=sys.stderr)
    with gzip.open(a.out, "wt") as f:
        json.dump(doc, f, sort_keys=True)


if __name__ == "__main__":
    main()
