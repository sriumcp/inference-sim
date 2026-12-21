"""Write the synthetic step-IR fixture for the msa, fa4 and gdn families (vllm-engine/vllmengine/expstep/testdata/
fam_ir.json, fam_ref.jsonl; Go test TestParityFamilies). No third-party data: theta = breadth/launch.py's prior
medians, the default chip, made-up head geometry and made-up count tables. Expected prices come from the Python
lowerings the Go closed forms port, called with the recipes' own key functions on the recipe geometry:
  msa  lower_sparse._triton_decode / _triton_context wrapped as recipes/vllm-0.35.0.py layers_minimax_m3 msa does
  fa4  recipes/_arch_gemma4.py _attn_ops (dec, pre; keys with _fa4_call)
  gdn  recipes/_arch_qwen_next.py gdn_core_ops (key, low)
priced with stepmodel.price_launches_ref, composed as the IR composes (stepir.ir_step_py).

  stepir_fixture_fam.py <out dir>
"""
from __future__ import annotations

import gzip, json
import os
import random
import sys

import numpy as np
import pandas as pd
import torch

HERE = os.path.dirname(os.path.abspath(__file__))
sys.path.insert(0, HERE)
os.environ["STEPMODEL_SLOW"] = "1"
import stepmodel as SM  # noqa: E402
import stepir  # noqa: E402
import launch  # noqa: E402

PIN = SM.load_recipe("vllm-0.35.0")
LS = sys.modules["lower_sparse"]
_attn_ops = PIN.ARCH_LAYERS["Gemma4ForConditionalGeneration"].__globals__["_attn_ops"]
gdn_core_ops = PIN.ARCH_LAYERS["Qwen3_5MoeForConditionalGeneration"].__globals__["gdn_core_ops"]

THETA = torch.tensor(np.log([t[1] for t in launch.THETA]), dtype=torch.float64)
PIN.THETA = THETA
for _m in list(sys.modules.values()):
    if getattr(_m, "__name__", "").startswith("recipe_") and hasattr(_m, "THETA"):
        _m.THETA = THETA

Q, MNBT, MNS, CAP, DMR = 2, 9000, 300, 64, 32
DEC_SIZES = [1, 2, 4, 8, 16, 24, 32]
NL = 4
T_HOST, T_PY = SM.coef(THETA, "t_host"), SM.coef(THETA, "t_pyop")
DROP = {"qkv_index_proj", "qknorm_rope_insert", "o_proj", "act_quant_fp8"}


def msa_lower(Hq, phase, b, isl, step, gph, fp8=False):
    """recipes/vllm-0.35.0.py layers_minimax_m3 msa (same body, made-up Hq; fp8: fp8 KV and fp8-block GEMMs)."""
    df = pd.DataFrame({"fw": ["vllm"], "num_heads": [Hq], "batch_size": [b], "isl": [isl], "step": [step],
                       "kv_cache_dtype": ["fp8" if fp8 else "bf16"], "gemm_type": ["fp8_block" if fp8 else "bfloat16"],
                       "kernel_source": ["vllm_triton"], "collection": ["vllm/0.30.0"]})
    parts = (LS._triton_context if phase == "context" else LS._triton_decode)(np.array([0]), df, np.array([gph]))
    L = PIN._cat(parts, gph)
    return L[~L["name"].isin(DROP)].reset_index(drop=True)


class FOp:
    def __init__(self, tmpl, key, lower):
        self.t, self.key, self.lower = tmpl, key, lower


def ops():
    out = []
    for i, (Hq, rep, f8) in enumerate(((8, 3, False), (40, 2, False), (48, 1, False), (16, 1, True))):
        n = f"L:m{i}"
        row = dict(Hq=Hq, fw="vllm", kv_elem=1 if f8 else 2, gemm_fp8=int(f8), topk_radix=0, hidden=6144, hd=128,
                   idx_d=128, blk=128, topk=16, gqa=16, sms=132)
        out.append(FOp(dict(family="msa", name=n + "/msa_decode", rep=float(rep), ctx=True, which="decode", **row),
                       lambda v: (v["Bd"], v["ctxd"] - 1, v["agraph"]) if v["Bd"] else None,
                       (lambda H, f: lambda k: msa_lower(H, "generation", k[0], 1, k[1], k[2], f))(Hq, f8)))
        out.append(FOp(dict(family="msa", name=n + "/msa_prefill", rep=float(rep), ctx=True, which="prefill", **row),
                       lambda v: (v["Bp"], v["sqp"], v["pfx"]) if v["Bp"] else None,
                       (lambda H, f: lambda k: msa_lower(H, "context", k[0], k[1], k[2], 0, f))(Hq, f8)))
    # fa4: a native-fp8 sliding layer, a dequant full layer (d 512), a dequant layer with d <= 256 and a window
    for i, (Hq, Hk, D, W, native, rep) in enumerate(((16, 8, 256, 512, True, 5), (16, 2, 512, 0, False, 2),
                                                     (8, 8, 128, 300, False, 1), (32, 4, 64, 0, True, 1))):
        a = _attn_ops(Hq, Hk, D, W, native, "fixture")
        n = f"L:g{i}"
        for which in ("decode", "prefill"):
            kf, lf = a["attn_" + which]
            out.append(FOp(dict(family="fa4", name=f"{n}/attn_{which}", rep=float(rep), ctx=True, which=which, Hq=Hq,
                                Hkv=Hk, D=D, W=W, native=int(native), sms=132, la_sms=132), kf, lf))
    # gdn: two head splits, prefix caching on/off, one with spec rows
    for i, (Hk, Hv, W, blk, pc, spec, rep) in enumerate(((2, 8, 4, 576, True, False, 3), (4, 16, 4, 1024, False, False, 1),
                                                         (1, 4, 3, 64, True, True, 2))):
        kf, lf = gdn_core_ops(Hk, Hv, W, {"block": blk}, prefix_cache=pc, spec=spec)
        out.append(FOp(dict(family="gdn", name=f"L:q{i}/gdn_core", rep=float(rep), ctx=False, Hk=Hk, Hv=Hv, W=W,
                            C=(2 * Hk + Hv) * 128, D=128, blk=blk, prefix_cache=int(pc), spec=int(spec), sms=132), kf, lf))
    return out


def tables():
    t = {}
    T = np.arange(MNBT + 1, dtype=float)
    B = np.arange(MNS + 1, dtype=float)
    t["T_G"] = 2e-4 + 3e-8 * T
    t["T_H"] = 1e-5 + 1e-9 * T
    t["Bpw_G"] = 5e-6 + 2e-8 * B
    t["Bpw_H"] = 2e-6 * np.ones_like(B)
    t["Beg_G"] = 7e-6 + 2e-8 * B
    t["Beg_H"] = 3e-5 + 1e-7 * B
    Bf = np.arange(DMR + 1, dtype=float)
    t["full_G"] = 1.5e-4 + 4e-8 * Bf
    t["full_H"] = 5e-6 + 1e-9 * Bf
    for k in t:
        t[k][0] = np.nan
    return t


def step(tab, OPS, batch, cache):
    cfg = dict(q=Q, dec_max_reqs=DMR, dec_sizes=DEC_SIZES, max_capture=CAP, tok_sizes=list(range(1, CAP + 1)))
    g = PIN.geometry(tuple(map(tuple, batch)), cfg)
    Bn, T = g["B"], int(g["T"])
    if g["mode"] == "FULL":
        G, H = tab["full_G"][Bn], tab["full_H"][Bn]
    else:
        nm = "Bpw" if g["mode"] == "PIECEWISE" else "Beg"
        G, H = tab["T_G"][T] + tab[nm + "_G"][Bn], tab["T_H"][T] + tab[nm + "_H"][Bn]
    for o in OPS:
        if g["mode"] == "FULL" and not o.t["ctx"]:
            continue
        k = o.key(g)
        if k is None:
            continue
        ck = (o.t["name"], k)
        if ck not in cache:
            L = o.lower(k)
            cache[ck] = SM.price_launches_ref(L, THETA)[:2] if L is not None and len(L) else (0.0, 0.0)
        pg, ph = cache[ck]
        G, H = G + o.t["rep"] * pg, H + o.t["rep"] * ph
    rep = {"FULL": 1, "PIECEWISE": NL + 1, "EAGER": 0}[g["mode"]]
    H += rep * T_HOST
    chain = (80.0 + 20.0 * Bn) * T_PY
    upd = (20.0 + 6.0 * Bn) * T_PY
    return max(G, H + chain, upd), g["mode"]


def batches(rng):
    out = []
    while len(out) < 700:
        i = len(out)
        kind = i % 7
        B = rng.choice([1, 2, 3, 5, 8, 16, 24, 32, 33, 64, 128, 300])
        if kind == 0:      # uniform decode (FULL when B <= 32)
            b = [[Q, rng.randint(1, 9000)] for _ in range(B)]
        elif kind == 1:    # one prefill chunk + decodes
            b = [[rng.randint(2, 2500), rng.choice([0, rng.randint(1, 6000)])]] + [[1, rng.randint(1, 9000)] for _ in range(B - 1)]
        elif kind == 2:    # several prefills
            b = [[rng.randint(2, 1500), rng.choice([0, rng.randint(1, 5000)])] for _ in range(min(B, 6))]
        elif kind == 3:    # small piecewise steps around the capture size and the windows
            b = [[rng.randint(1, 8), rng.randint(0, 1500)] for _ in range(min(B, 12))]
        elif kind == 4:    # large prefill (>= 8192 tokens: the FlashInfer CP pipeline), few sequences
            n = rng.choice([1, 1, 2, 3])
            b = [[rng.randint(8192 // n + 1, 8900 // n), rng.choice([0, rng.randint(1, 3000)])] for _ in range(n)]
        elif kind == 5:    # mixed decode lengths 1..Q (non-uniform decode-only), a few 3-token prefill rows
            b = [[rng.randint(1, 3), rng.randint(1, 9000)] for _ in range(B)]
        else:              # uniform decode above the FULL limit (PIECEWISE / EAGER decode)
            b = [[Q, rng.randint(1, 9000)] for _ in range(rng.choice([33, 64, 65, 200, 300]))]
        if sum(r[0] for r in b) > MNBT or len(b) > MNS:
            continue
        out.append(b)
    return out


def main():
    out = sys.argv[1]
    os.makedirs(out, exist_ok=True)
    tab = tables()
    OPS = ops()
    e = {n: float(np.exp(float(THETA[i]))) for i, n in enumerate(launch.NAMES)}
    chip = launch.Chip()
    ir = dict(version=stepir.IR_VERSION, kind="blis-exp-step-ir",
              init={"model": "synthetic-fam", "tp": 1, "version": "0.0.0", "settings": {"hardware": "h200"}},
              generator=dict(note="synthetic fixture (step/stepir_fixture_fam.py): prior-median theta, made-up tables and heads",
                             evaluator=stepir.evaluator_digest()),
              cfg=dict(q=Q, mnbt=MNBT, mns=MNS, max_capture=CAP, dec_max_reqs=DMR, dec_sizes=DEC_SIZES,
                       tok_sizes=list(range(1, CAP + 1)), nl=NL, breakable=True, spec_k=0),
              coef=e, chip=dict(sms=chip.sms, bf16=chip.bf16, fp8=chip.fp8, tf32=chip.tf32, fp32=chip.fp32, hbm=chip.hbm),
              compose=dict(t_pyop=T_PY, t_host=T_HOST, t_drv=T_HOST, pyops={"FULL": 0.0, "PIECEWISE": 0.0, "EAGER": 0.0}, replays={"FULL": 1, "PIECEWISE": NL + 1, "EAGER": 0},
                           chain=[[80.0, 20.0]], update=[20.0, 6.0]),
              tables={k: stepir._b64(v) for k, v in tab.items()},
              templates=[o.t for o in OPS])
    with gzip.GzipFile(os.path.join(out, "fam_ir.json.gz"), "wb", mtime=0) as f:
        f.write(json.dumps(ir, separators=(",", ":")).encode())
    rng = random.Random(11)
    cache = {}
    modes = {}
    with open(os.path.join(out, "fam_ref.jsonl"), "w") as f:
        for b in batches(rng):
            t, mode = step(tab, OPS, b, cache)
            modes[mode] = modes.get(mode, 0) + 1
            f.write(json.dumps({"b": b, "t": t}) + "\n")
    print(f"wrote {sum(modes.values())} reference steps to {out} {modes}", file=sys.stderr)


if __name__ == "__main__":
    main()
