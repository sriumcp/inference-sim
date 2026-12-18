"""stepir family "fa4": Gemma 4 FA4 sm90 attention (recipes/_arch_gemma4.py _attn_ops dec / pre: _fa4_call, fa4_launches,
breadth/lower_attention.py fa_core and fa3_combine). Go side: engines/vllm/vllmengine/expstep/fa4.go. Constants only
(no theta): head counts and dim, window, the native-fp8 flag and the SM counts the two modules read."""
from __future__ import annotations

import sys


def _cells(fn):
    return {n: c.cell_contents for n, c in zip(fn.__code__.co_freevars, fn.__closure__ or ())}


def template(sm, op):
    lf = op.lower
    qn = getattr(lf, "__qualname__", "")
    if qn not in ("_attn_ops.<locals>.dec", "_attn_ops.<locals>.pre"):
        return None
    mod = lf.__globals__.get("__name__", "")
    if "_arch_gemma4" not in mod or "fa4_launches" not in lf.__code__.co_names:
        return None
    which = "decode" if qn.endswith(".dec") else "prefill"
    if not op.name.endswith("/attn_" + which):
        return None
    c = _cells(lf)
    LA = sys.modules["lower_attention"]
    return dict(family="fa4", ctx=True, which=which, Hq=int(c["Hq"]), Hkv=int(c["Hk"]), D=int(c["D"]), W=int(c["W"]),
                native=int(bool(c["native"])), sms=int(lf.__globals__["SMS"]), la_sms=int(LA.SMS), recipe_module=mod)
