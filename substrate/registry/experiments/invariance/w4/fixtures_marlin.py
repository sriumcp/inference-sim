"""W4 parity fixture for gpt-oss MoE on vLLM's Marlin MXFP4 backend (moe_backend marlin; development time only,
DESIGN_R4 R2: Python never runs when blis is built or run).

The pin recipe (step/recipes/vllm-0.35.0.py) lowers gpt-oss MoE through the OAI triton_kernels path only; round 3's
Marlin lowering of gpt-oss lives in step/recipes/_vdiff.py layers_gpt_oss (MARLIN branch). This script applies that
branch at the pin: the hidden pad (H -> x256), breadth/lower_moe.py lower_marlin over the padded frame (I per rank ->
x128) at version 0.35.0, and the output slice, as vLLM@3b3ffc97 vllm/model_executor/layers/fused_moe/oracle/mxfp4.py:
1002-1007 (MARLIN: intermediate round_up 128, hidden round_up 256 on CUDA) and experts/marlin_moe.py:309-369 state.
Per tensor-parallel size it writes the launches of the MoE op at the OAI fixture's keys and each key's (G, H) at the
θ of record (r11a), priced by step/fastpath.price_rows (stepmodel.price_launches row-wise).

    venv/bin/python w4/fixtures_marlin.py OUT.json.gz [--tp 1,2,4,8]
"""
import argparse, gzip, json, math, os, sys

HERE = os.path.dirname(os.path.abspath(__file__))
STEP = os.path.join(os.path.dirname(HERE), "step")
sys.path.insert(0, STEP)
os.environ.setdefault("STEPMODEL_SLOW", "0")
import stepmodel as SM  # noqa: E402
import fastpath  # noqa: E402
import lower_moe as LM  # noqa: E402
from fixtures import FIELDS  # noqa: E402

KS = "vllm_gptossmxfp4moe_marlin_marlinexperts"
# The moe op's keys (Tg, graph) the OAI fixture's batch set reaches (w4/fixtures.py batches()).
KEYS = [(t, 1) for t in (1, 2, 4, 8, 16, 24, 32, 64, 128, 256, 304, 336, 512, 1024)] + \
       [(t, 0) for t in (1, 17, 301, 304, 332, 512, 1024, 1025, 1028, 1056, 2048, 8192)]


def round_up(x, m):
    return int(math.ceil(x / m) * m)


def marlin_lower(rec, H, I, E, K4, mt, ep, key):
    """_vdiff.py layers_gpt_oss MARLIN moe(k), at the pin (version 0.35.0)."""
    Tk, gph = key
    Ip = round_up(I / mt, 128)
    Hp = round_up(H, 256)
    C = "VLLM@3b3ffc97:vllm/model_executor/layers/fused_moe/oracle/mxfp4.py:1002-1007 (MARLIN, I->x128, H->x256)"
    parts = []
    if Hp != H:
        parts.append(rec.ew("moe_hidden_pad", Tk * Hp, Tk * H * 2, Tk * Hp * 2, C, cc=0, graph=gph, guessed=1))
    parts.append(rec._moe_frame(Tk, KS, "w4a16_mxfp4", Hp, Ip * mt, E, K4, mt, ep, gph, C))
    if Hp != H:
        parts.append(rec.ew("moe_out_slice", Tk * H, Tk * Hp * 2, Tk * H * 2, C, cc=0, graph=gph, guessed=1))
    return rec._cat(parts, gph)


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("out")
    ap.add_argument("--tp", default="1,2,4,8")
    a = ap.parse_args()
    LM.FAMILY[KS] = "marlin_v"
    doc = {"model": "gpt-oss-120b", "recipe": "vllm-0.35.0 + _vdiff.py MARLIN (moe_backend marlin)", "configs": []}
    for tp in [int(x) for x in a.tp.split(",")]:
        m = SM.StepModel("gpt-oss-120b", serve={"tp": tp}, theta=os.path.join(
            os.path.dirname(HERE), "breadth", "results", "breadth-h200_sxm-r11a-physical-safe.json"))
        doc["theta"] = os.path.basename(m.theta_path)
        cfg = m.cfg
        ex = m.graph.node("full_moe", role="experts")
        E, K4, I = ex["experts"], ex["top_k"], ex["n"]
        lows, steps = [], []
        for key in KEYS:
            L = marlin_lower(m.recipe, cfg["H"], I, E, K4, cfg["moe_tp"], cfg["ep"], key)
            L = L.copy()
            L["row"] = 0
            G, H, _ = fastpath.price_rows(L, m.theta, 1, SM.coef(m.theta, "t_host"), SM.coef(m.theta, "t_pyop"))
            rows = []
            for _, r in L.iterrows():
                d = {f: float(r[f]) for f in FIELDS}
                d["name"] = str(r["name"])
                rows.append(d)
            lows.append({"op": "moe", "stage": "fwd", "key": list(key), "launches": rows})
            steps.append({"batch": [], "t": 0.0, "mode": "", "G": float(G[0]), "H": float(H[0]), "replays": 0,
                          "host": {}, "ops": {"moe": {"key": list(key), "rep": 1, "G": float(G[0]), "H": float(H[0])}},
                          "geo": {}})
        cfgo = {k: v for k, v in cfg.items() if isinstance(v, (int, float, str, bool)) and not k.startswith("_")}
        doc["configs"].append({"tp": tp, "cfg": cfgo, "lowered": lows, "steps": steps})
        print(f"tp{tp}: {len(lows)} keys", file=sys.stderr)
    with gzip.open(a.out, "wt") as f:
        json.dump(doc, f, sort_keys=True)


if __name__ == "__main__":
    main()
