"""stepir family "kimi_mla": the Kimi-K2.5 MLA attention ops of recipes/_arch_kimi.py (layers_kimi_k25 dec and pre:
the absorbed-MQA decode path and the MHA prefill path, split at FLASH_ATTN_MLA's reorder threshold) -> IR template
constants for the Go closed form (engines/vllm/vllmengine/expstep/kimi_mla.go). PORTING.md contract: template(sm, op)
-> dict | None; every constant is a shape, a tile or a lowering constant, never a priced second (theta-free).

Constants read:
  * the op closure's cells (Hl, lat, nope, rope, vd, qk, cap) and the plugin's REORDER;
  * breadth/lower_mla.py module constants the lowering uses regardless of the model's config (LAT, KVLORA,
    NOPE, ROPE, VHD, SMS, ILP_LHDV);
  * breadth/lower_sparse.py SMS (the coarse bmm tile model, PIN.bmm_bf16);
  * the bf16 cuBLAS GEMM candidate space of breadth/lower_gemm.py + gemm_hw.py (GEN_TILES, GEN_SPLITS, BK 64, the
    L2 size and the copy model the step context installs: lower_gemm.copies), checked here to be the generic
    (unlowered) path with no activation quant for the shape the op lowers.
"""
from __future__ import annotations

import sys

import numpy as np
import pandas as pd


def _gemm_consts(pin, N, K):
    """The bf16 F.linear GEMM (PIN.gemm kind 'bf16') candidate space for (N, K): generic cuBLAS candidates only."""
    LG = sys.modules["lower_gemm"]
    GH = sys.modules["gemm_hw"]
    ks = pin._gemm_ks(64, "bf16")
    df = pd.DataFrame({"m": [64, 4096], "n": N, "k": K, "gemm_dtype": "bfloat16", "kernel_source": ks,
                       "collection": pin.GEMM_COLL, "fw": "vllm", "version": pin.GEMM_COLL.split("/")[1]})
    lo, known = GH._lowered_v5(df)
    if known.any() or np.any(np.nan_to_num(lo["q_bytes"], nan=0.0) != 0):
        raise SystemExit(f"stepir_fam_kimi_mla: GEMM {ks} ({N}, {K}) is not the generic cuBLAS path")
    cp, shared = LG.copies(df)
    if not (np.all(cp == cp[0]) and np.all(shared)):
        raise SystemExit("stepir_fam_kimi_mla: GEMM copy model not the step context's (one shared input)")
    eb = float(LG.BYTES["bfloat16"][0])
    return dict(N=int(N), K=int(K), tiles=[[int(a), int(b)] for a, b in GH.GEN_TILES], splits=[int(s) for s in GH.GEN_SPLITS],
                bk=64, eb=eb, copies=float(cp[0]), l2=float(LG.L2_BYTES))


def template(sm, op):
    lf = op.lower
    qn = getattr(lf, "__qualname__", "")
    if qn.endswith("layers_kimi_k25.<locals>.dec"):
        which = "decode"
    elif qn.endswith("layers_kimi_k25.<locals>.pre"):
        which = "prefill"
    else:
        return None
    import stepir
    c = stepir._cells(lf)
    G = lf.__globals__
    LMLA = G["LMLA"]
    pin = G["PIN"]
    LS = pin.LS
    occ_ew = min(32, 2048 // 256)        # PIN.ew default threads
    t = dict(family="kimi_mla", ctx=True, which=which, recipe_module=G.get("__name__", ""),
             reorder=int(G["REORDER"]), Hl=int(c["Hl"]), lat=int(c["lat"]), nope=int(c["nope"]), rope=int(c["rope"]),
             vd=int(c["vd"]), sms=int(LMLA.SMS), ew_occ=int(occ_ew))
    import inspect
    dflt = lambda f, k: inspect.signature(f).parameters[k].default
    if which == "decode":
        # fa3_mla_absorbed's tile is fixed in its body (BM, BN = 64, 64: hdim 64 / dv 512)
        if "BM, BN = 64, 64" not in inspect.getsource(LMLA.fa3_mla_absorbed):
            raise SystemExit("stepir_fam_kimi_mla: fa3_mla_absorbed tile changed")
        t.update(cap=int(c["cap"]), LAT=int(LMLA.LAT), KVLORA=int(LMLA.KVLORA), ilp=float(LMLA.ILP_LHDV),
                 ls_sms=int(LS.SMS), tile=64)
    else:
        BM, BN = dflt(LMLA.fa3_mha_prefill, "BM"), dflt(LMLA.fa3_mha_prefill, "BN")
        if BM != 128 or BN != 128:      # the context pass (attn_tiles in pre) states 128 x 128 itself
            raise SystemExit("stepir_fam_kimi_mla: fa3_mha_prefill tile changed")
        t.update(tile=int(BM), max_splits=int(dflt(LMLA.fa_splits_dynamic, "max_splits")),
                 qk=int(c["qk"]), NOPE=int(LMLA.NOPE), ROPE=int(LMLA.ROPE), VHD=int(LMLA.VHD),
                 gemm=_gemm_consts(pin, int(c["Hl"]) * (int(c["nope"]) + int(c["vd"])), int(c["lat"])))
    return t


# --------------------------------------------------------------------------- synthetic fixture (Go parity test)
def fixture(out):
    """Write expstep/testdata/kimi_mla_ir.json and kimi_mla_ref.jsonl: a synthetic IR (prior-median theta, the default
    chip, made-up count tables, made-up head geometry) holding the Kimi MLA templates of two layer kinds, and the
    Python price of every reference step: the recipe geometry (with the 512-threshold split), the ops' own lowering
    priced with stepmodel.price_launches_ref, and the IR composition. No third-party data."""
    import json
    import os
    import random
    os.environ["STEPMODEL_SLOW"] = "1"
    here = os.path.dirname(os.path.abspath(__file__))
    sys.path.insert(0, here)
    import torch
    import stepmodel as SM
    import stepir
    import launch
    pin = SM.load_recipe("vllm-0.35.0")
    K = type("K", (), dict(pin.ARCH_LAYERS["KimiK25ForConditionalGeneration"].__globals__))
    theta = torch.tensor(np.log([t[1] for t in launch.THETA]), dtype=torch.float64)
    pin.THETA = theta
    Q, MNBT, MNS, CAP, DMR, NL = 1, 4096, 256, 128, 32, 4
    DEC = [1, 2, 4, 8, 16, 24, 32]

    class Gr:
        def __init__(self, nq):
            self.nq = nq

        def node(self, kind, op=None, role=None, **kw):
            if op == "Attention":
                return {"n_q": self.nq, "kv_lora_rank": 512, "qk_rope_head_dim": 64}
            if role == "mlp_gate_up":
                return {"n": 2 * 1024}
            return None
    kinds = [("a", 64, 2), ("b", 128, 1)]       # (kind, heads, layers): Hl 8 and 16 at TP 8
    cfg = dict(arch=K.ARCH, H=1024, tp=8, max_capture=CAP, q=Q, dec_max_reqs=DMR, dec_sizes=DEC,
               tok_sizes=list(range(1, CAP + 1)), config={"qk_nope_head_dim": 128, "v_head_dim": 128, "q_lora_rank": 256})

    class O:
        pass
    ops = []
    for kind, nq, rep in kinds:
        lo = K.layers_kimi_k25(Gr(nq), cfg, kind)
        for nm in ("mla_decode", "mla_prefill"):
            o = O()
            o.name, o.key, o.lower, o.rep = f"L:{kind}/{nm}", lo[nm][0], lo[nm][1], rep
            ops.append(o)
    tmpl = []
    for o in ops:
        t = template(None, o)
        t.update(name=o.name, rep=float(o.rep))
        tmpl.append(t)
    T = np.arange(MNBT + 1, dtype=float)
    B = np.arange(MNS + 1, dtype=float)
    Bf = np.arange(DMR + 1, dtype=float)
    tab = {"T_G": 2e-4 + 3e-8 * T, "T_H": 1e-5 + 1e-9 * T, "Bpw_G": 5e-6 + 2e-8 * B, "Bpw_H": 2e-6 + 0 * B,
           "Beg_G": 7e-6 + 2e-8 * B, "Beg_H": 3e-5 + 1e-7 * B, "full_G": 1.5e-4 + 4e-8 * Bf, "full_H": 5e-6 + 1e-9 * Bf}
    for v in tab.values():
        v[0] = np.nan
    th, tp = SM.coef(theta, "t_host"), SM.coef(theta, "t_pyop")
    chip = launch.Chip()
    ir = dict(version=stepir.IR_VERSION, kind="blis-exp-step-ir",
              init={"model": "synthetic-mla", "tp": 8, "version": "0.0.0", "settings": {"hardware": "h200"}},
              generator=dict(note="synthetic fixture (step/stepir_fam_kimi_mla.py): prior-median theta, made-up tables",
                             evaluator=stepir.evaluator_digest()),
              cfg=dict(q=Q, mnbt=MNBT, mns=MNS, max_capture=CAP, dec_max_reqs=DMR, dec_sizes=DEC,
                       tok_sizes=list(range(1, CAP + 1)), nl=NL, breakable=False, spec_k=0),
              coef={n: float(np.exp(float(theta[i]))) for i, n in enumerate(launch.NAMES)},
              chip=dict(sms=chip.sms, bf16=chip.bf16, fp8=chip.fp8, tf32=chip.tf32, fp32=chip.fp32, hbm=chip.hbm),
              compose=dict(t_pyop=tp, t_host=th, t_drv=th, pyops={"FULL": 0.0, "PIECEWISE": 0.0, "EAGER": 0.0}, replays={"FULL": 1, "PIECEWISE": 2 * NL + 1, "EAGER": 0},
                           chain=[[80.0, 20.0]], update=[20.0, 6.0]),
              tables={k: stepir._b64(v) for k, v in tab.items()}, templates=tmpl)

    def step(batch):
        g = pin.geometry(tuple(map(tuple, batch)), cfg)
        Bn, Tn = g["B"], int(g["T"])
        if g["mode"] == "FULL":
            G, H = tab["full_G"][Bn], tab["full_H"][Bn]
        else:
            nm = "Bpw" if g["mode"] == "PIECEWISE" else "Beg"
            G, H = tab["T_G"][Tn] + tab[nm + "_G"][Bn], tab["T_H"][Tn] + tab[nm + "_H"][Bn]
        for o in ops:
            k = o.key(g)
            if k is None:
                continue
            pg, ph, _ = SM.price_launches_ref(o.lower(k), theta)
            G, H = G + o.rep * pg, H + o.rep * ph
        H += {"FULL": 1, "PIECEWISE": 2 * NL + 1, "EAGER": 0}[g["mode"]] * th
        return max(G, H + (80.0 + 20.0 * Bn) * tp, (20.0 + 6.0 * Bn) * tp)

    rng = random.Random(5)
    rows = []
    while len(rows) < 240:
        kind = len(rows) % 6
        Bn = rng.choice([1, 2, 3, 5, 8, 16, 32, 33, 64, 200])
        if kind == 0:      # uniform decode, long contexts (FULL when B <= 32; splits)
            b = [[1, rng.randint(1, 20000)] for _ in range(Bn)]
        elif kind == 1:    # short fresh prefills and extends (<= 512: the absorbed decode path) + decodes
            b = [[rng.randint(2, 512), rng.choice([0, rng.randint(1, 6000)])] for _ in range(min(Bn, 6))]
            b += [[1, rng.randint(1, 9000)] for _ in range(Bn - len(b))]
        elif kind == 2:    # one long prefill (MHA path), no prefix, + decodes
            b = [[rng.randint(513, 3000), 0]] + [[1, rng.randint(1, 9000)] for _ in range(Bn - 1)]
        elif kind == 3:    # long chunks on a prefix (chunked-context path)
            b = [[rng.randint(513, 1900), rng.randint(1, 30000)] for _ in range(rng.choice([1, 2]))]
        elif kind == 4:    # mixed: MHA rows with and without prefix, absorbed prefills, decodes
            b = [[rng.randint(513, 1200), rng.choice([0, rng.randint(1, 9000)])], [rng.randint(2, 512), 0]]
            b += [[1, rng.randint(1, 9000)] for _ in range(min(Bn, 40))]
        else:              # small piecewise steps
            b = [[rng.randint(1, 8), rng.randint(0, 300)] for _ in range(min(Bn, 12))]
        if sum(r[0] for r in b) > MNBT or len(b) > MNS:
            continue
        rows.append({"b": b, "t": step(b)})
    with open(os.path.join(out, "kimi_mla_ir.json"), "w") as f:
        json.dump(ir, f, separators=(",", ":"))
    with open(os.path.join(out, "kimi_mla_ref.jsonl"), "w") as f:
        for r in rows:
            f.write(json.dumps(r) + "\n")
    print(f"stepir_fam_kimi_mla: {len(rows)} reference steps -> {out}", file=sys.stderr)


if __name__ == "__main__":
    fixture(sys.argv[1])
