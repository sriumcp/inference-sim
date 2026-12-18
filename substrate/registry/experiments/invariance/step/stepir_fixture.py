"""Write the synthetic step-IR fixture the Go evaluator's checked-in parity test reads
(engines/vllm/vllmengine/expstep/testdata/). No third-party data: theta = breadth/launch.py's prior medians,
the default chip, made-up head geometry and made-up count tables. Expected prices come from the Python lowering
the Go closed forms port (recipes/vllm-0.35.0.py fa3_rows_launches -> breadth/lower_attention.py, the recipes'
ew/launch.frame builders) priced with stepmodel.price_launches_ref, and the recipe composition rule.

  stepir_fixture.py <out dir>
"""
from __future__ import annotations

import json
import math
import os
import random
import sys

import numpy as np
import torch

HERE = os.path.dirname(os.path.abspath(__file__))
sys.path.insert(0, HERE)
os.environ["STEPMODEL_SLOW"] = "1"
import stepmodel as SM  # noqa: E402
import stepir  # noqa: E402
import launch  # noqa: E402

PIN = SM.load_recipe("vllm-0.35.0")
LA = sys.modules["lower_attention"]

THETA = torch.tensor(np.log([t[1] for t in launch.THETA]), dtype=torch.float64)
PIN.THETA = THETA

Q, MNBT, MNS, CAP, DMR = 1, 2048, 256, 64, 32
DEC_SIZES = [1, 2, 4, 8, 16, 24, 32]
NL = 4
# two FA3 ops: bf16 KV with a sliding window (gpt-oss-like), fp8 KV without (MiniMax-like, FLASHINFER-priced)
FA3 = [dict(name="L:a/attn_decode", which="decode", Hq=16, Hkv=2, D=64, elem=2, W=128, aot=0, page=16, cap=64, rep=2),
       dict(name="L:a/attn_prefill", which="prefill", Hq=16, Hkv=2, D=64, elem=2, W=128, aot=0, page=16, cap=64, rep=2),
       dict(name="L:b/attn_decode", which="decode", Hq=12, Hkv=2, D=128, elem=1, W=0, aot=1, page=16, cap=64, rep=3),
       dict(name="L:b/attn_prefill", which="prefill", Hq=12, Hkv=2, D=128, elem=1, W=0, aot=1, page=16, cap=64, rep=3)]
PREP = dict(name="head/prepare_inputs", family="prep_mrv1", ctx=False, mml=4096, blk=16, rep=1)
T_HOST, T_PY = SM.coef(THETA, "t_host"), SM.coef(THETA, "t_pyop")


def fa3_price(o, b, sq, sk, T, graph):
    calls = [(b, sq, sk, 32 if T <= o["cap"] else 0)]
    out = PIN.fa3_rows_launches(calls, o["Hq"], o["Hkv"], o["D"], o["elem"], o["W"], bool(o["aot"]), "fixture", [graph],
                                page=o["page"])
    L = PIN._cat(out, graph)
    G, H, _ = SM.price_launches_ref(L, THETA)
    return o["rep"] * G, o["rep"] * H


def prep_price(B, Tk):
    nb = -(-PREP["mml"] // PREP["blk"])
    parts = []
    for by in (B * nb * 4.0, (B + 1) * 4.0, B * 1.0, Tk * 4.0, Tk * 4.0, B * 4.0, Tk * 4.0, B * 4.0):
        parts.append(launch.frame(PIN.R0, name="h2d", grid=1, occ=1, pcie_bytes=by, pcie_steps=1, hbm_bytes=by, graph=0))
    parts += [PIN.ew("seq_lens_add", B, B * 8, B * 4, "", cc=1, graph=0),
              PIN.ew("positions_gather_add", Tk, Tk * 12, Tk * 8, "", cc=2, graph=0),
              PIN.ew("compute_slot_mapping", Tk, Tk * 16 + B * 4, Tk * 8, "", cc=4, graph=0),
              PIN.ew("input_ids_scatter_prev_sampled", B, B * 16, B * 4, "", cc=1, graph=0)]
    G, H, _ = SM.price_launches_ref(PIN._cat(parts, 0), THETA)
    return G, H


def tables():
    t = {}
    T = np.arange(MNBT + 1, dtype=float)
    B = np.arange(MNS + 1, dtype=float)
    t["T_G"] = 2e-4 + 3e-8 * T + 1e-12 * T * T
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


def pad(x, sizes):
    return next((s for s in sizes if s >= x), x)


def step(tab, batch):
    """recipes/vllm-0.35.0.py geometry + the IR composition, the attention and prepare ops priced in Python."""
    cfg = dict(q=Q, dec_max_reqs=DMR, dec_sizes=DEC_SIZES, max_capture=CAP, tok_sizes=list(range(1, CAP + 1)))
    g = PIN.geometry(tuple(map(tuple, batch)), cfg)
    Bn, T = g["B"], int(g["T"])
    if g["mode"] == "FULL":
        G, H = tab["full_G"][Bn], tab["full_H"][Bn]
    else:
        nm = "Bpw" if g["mode"] == "PIECEWISE" else "Beg"
        G, H = tab["T_G"][T] + tab[nm + "_G"][Bn], tab["T_H"][T] + tab[nm + "_H"][Bn]
        pg, ph = prep_price(Bn, T)
        G, H = G + pg, H + ph
    for o in FA3:
        if o["which"] == "decode" and g["Bd"]:
            pg, ph = fa3_price(o, g["Bd"], g["qd"], g["ctxd"], T, g["agraph"])
        elif o["which"] == "prefill" and g["Bp"]:
            pg, ph = fa3_price(o, g["Bp"], g["sqp"], g["skp"], T, g["agraph"])
        else:
            continue
        G, H = G + pg, H + ph
    rep = {"FULL": 1, "PIECEWISE": 2 * NL + 1, "EAGER": 0}[g["mode"]]
    H += rep * T_HOST
    chain = (80.0 + 20.0 * Bn) * T_PY + (15.0 + 0.5 * Bn) * T_PY
    upd = (20.0 + 6.0 * Bn) * T_PY
    return max(G, H + chain, upd)


def fa3_tmpl(o):
    tiles = {}
    dr = int(LA.round_hd(o["D"]))
    import itertools
    for causal, local, nontma, one_wg in itertools.product((0, 1), repeat=4):
        BM, BN = LA.fa3_tile("vllm", dr, dr, bool(causal), bool(local), o["elem"], bool(nontma), bool(one_wg))
        ovl = LA.fa3_overlap("vllm", dr, dr, bool(local), o["elem"], bool(nontma), bool(one_wg))
        tiles[f"{causal}{local}{nontma}{one_wg}"] = [int(BM), int(BN), int(bool(ovl))]
    spill = {}
    if o["elem"] == 1:
        for t in tiles.values():
            for nontma in (0, 1):
                nw = max(t[0] // 64, 1)
                ex = LA.CF.fa3_live_regs(t[0], t[1], dr, "e4m3", True) - LA.CF.fa3_reg_budget(nw, bool(nontma), True, True, dr)
                spill[f"{t[0]},{t[1]},{nontma}"] = float(2.0 * ex * 4.0 * nw * 128 if (ex > 0 and LA._fa3_frame(dr, dr, t[0], t[1]) > 40) else 0.0)
    d = dict(o, family="fa3", ctx=True, Dr=dr, sms=int(LA.SMS), l2=float(LA.L2), tiles=tiles, spill=spill)
    return d


def main():
    out = sys.argv[1]
    os.makedirs(out, exist_ok=True)
    tab = tables()
    e = {n: float(np.exp(float(THETA[i]))) for i, n in enumerate(launch.NAMES)}
    chip = launch.Chip()
    ir = dict(version=stepir.IR_VERSION, kind="blis-exp-step-ir",
              init={"model": "synthetic", "tp": 1, "version": "0.0.0", "settings": {"hardware": "h200"}},
              generator=dict(note="synthetic fixture (step/stepir_fixture.py): prior-median theta, made-up tables",
                             evaluator=stepir.evaluator_digest()),
              cfg=dict(q=Q, mnbt=MNBT, mns=MNS, max_capture=CAP, dec_max_reqs=DMR, dec_sizes=DEC_SIZES,
                       tok_sizes=list(range(1, CAP + 1)), nl=NL, breakable=False, spec_k=0),
              coef=e, chip=dict(sms=chip.sms, bf16=chip.bf16, fp8=chip.fp8, tf32=chip.tf32, fp32=chip.fp32, hbm=chip.hbm),
              compose=dict(t_pyop=T_PY, t_host=T_HOST, t_drv=T_HOST, pyops={"FULL": 0.0, "PIECEWISE": 0.0, "EAGER": 0.0}, replays={"FULL": 1, "PIECEWISE": 2 * NL + 1, "EAGER": 0},
                           chain=[[80.0, 20.0], [15.0, 0.5]], update=[20.0, 6.0]),
              tables={k: stepir._b64(v) for k, v in tab.items()},
              templates=[fa3_tmpl(o) for o in FA3] + [PREP])
    with open(os.path.join(out, "fixture_ir.json"), "w") as f:
        json.dump(ir, f, separators=(",", ":"))
    rng = random.Random(3)
    rows = []
    for i in range(400):
        kind = i % 4
        B = rng.choice([1, 2, 3, 5, 8, 16, 24, 32, 33, 64, 128])
        if kind == 0:      # uniform decode (FULL when B <= 32)
            b = [[1, rng.randint(1, 4000)] for _ in range(B)]
        elif kind == 1:    # one prefill chunk + decodes
            b = [[rng.randint(2, 1500), rng.choice([0, rng.randint(1, 2000)])]] + [[1, rng.randint(1, 4000)] for _ in range(B - 1)]
        elif kind == 2:    # several prefills
            b = [[rng.randint(2, 300), rng.choice([0, rng.randint(1, 3000)])] for _ in range(min(B, 6))]
        else:              # small piecewise steps around the capture size and the window
            b = [[rng.randint(1, 8), rng.randint(0, 300)] for _ in range(min(B, 12))]
        if sum(r[0] for r in b) > MNBT:
            continue
        rows.append({"b": b, "t": step(tab, b)})
    with open(os.path.join(out, "fixture_ref.jsonl"), "w") as f:
        for r in rows:
            f.write(json.dumps(r) + "\n")
    print(f"wrote {len(rows)} reference steps to {out}", file=sys.stderr)


if __name__ == "__main__":
    main()
