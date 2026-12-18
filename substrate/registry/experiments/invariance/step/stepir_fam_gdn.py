"""stepir family "gdn": the Qwen3.5 gated-delta-net core (recipes/_arch_qwen_next.py gdn_core_ops low: conv update /
prefill conv / mixed Triton conv, FLA packed decode and sigmoid-gating update, state copies, FlashInfer chunk via
breadth/lower_linear.py _g_conv_triton, _g_conv_update_triton, _g_fi_fused, _g_fi18). Go side:
engines/vllm/vllmengine/expstep/gdn.go. A 2-D count op (key Bd, qd, Bp, sqp, Pp, graph): ctx False, so FULL mode
keeps it in the tables. Constants only (no theta). Qwen4Exp wraps the core (layers_qwen4_exp core): not this family."""
from __future__ import annotations

import sys


def _cells(fn):
    return {n: c.cell_contents for n, c in zip(fn.__code__.co_freevars, fn.__closure__ or ())}


def template(sm, op):
    lf = op.lower
    if getattr(lf, "__qualname__", "") != "gdn_core_ops.<locals>.low":
        return None
    c = _cells(lf)
    g = lf.__globals__
    D = int(g["D"])
    Hk, Hv, W, C = int(c["Hk"]), int(c["Hv"]), int(c["W"]), int(c["C"])
    if C != (2 * Hk + Hv) * D:
        raise SystemExit(f"stepir_fam_gdn: {op.name}: C {C} != (2 Hk + Hv) D")
    LL = sys.modules["lower_linear"]
    if float(LL._G_D) != float(D) or float(LL._G_C) != 64.0:
        raise SystemExit(f"stepir_fam_gdn: {op.name}: lower_linear chunk/head dims {LL._G_C}/{LL._G_D}")
    return dict(family="gdn", ctx=False, Hk=Hk, Hv=Hv, W=W, C=C, D=D, blk=int(c["blk"]),
                prefix_cache=int(bool(c["prefix_cache"])), spec=int(bool(c["spec"])), sms=int(LL._G_SMS),
                recipe_module=g.get("__name__", ""))
