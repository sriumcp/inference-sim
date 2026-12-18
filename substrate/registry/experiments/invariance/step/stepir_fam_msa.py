"""stepir family "msa": MiniMax-M3 sparse attention (recipes/vllm-0.35.0.py layers_minimax_m3 msa_decode /
msa_prefill, lowered by breadth/lower_sparse.py _triton_decode / _triton_context with fw vllm, bf16 KV, bf16 GEMMs).
Go side: engines/vllm/vllmengine/expstep/msa.go. Constants only (no theta): the local q heads and the M3 geometry
constants of lower_sparse; the dropped projection names are checked, since the split-K reduce launches of the dropped
qkv_index_proj / o_proj GEMMs stay in the op (the recipe filters by exact name) and the Go form prices them."""
from __future__ import annotations

import sys

DROP = {"qkv_index_proj", "qknorm_rope_insert", "o_proj", "act_quant_fp8"}


def _cells(fn):
    return {n: c.cell_contents for n, c in zip(fn.__code__.co_freevars, fn.__closure__ or ())}


KEYS = ("fw", "num_heads", "batch_size", "isl", "step", "kv_cache_dtype", "gemm_type", "kernel_source", "collection")


def _row_literals(msa):
    """The literal columns of the one-row frame msa() hands lower_sparse (fw, kv_cache_dtype, gemm_type,
    kernel_source, collection), read from its code: the five string constants before the column-name tuple."""
    cs = msa.__code__.co_consts
    i = cs.index(KEYS) if KEYS in cs else -1
    lit = [c for c in cs[:i] if isinstance(c, str)] if i >= 0 else []
    if len(lit) != 5:
        raise SystemExit(f"stepir_fam_msa: msa() builds its frame differently ({cs[:12]}); update the template")
    return dict(zip(("fw", "kv_cache_dtype", "gemm_type", "kernel_source", "collection"), lit))


def template(sm, op):
    lf = op.lower
    if not getattr(lf, "__qualname__", "").startswith("layers_minimax_m3.<locals>.<lambda>"):
        return None
    if op.name.endswith("/msa_decode"):
        which = "decode"
    elif op.name.endswith("/msa_prefill"):
        which = "prefill"
    else:
        return None
    msa = _cells(lf).get("msa")
    if msa is None or getattr(msa, "__qualname__", "") != "layers_minimax_m3.<locals>.msa":
        return None
    mc = _cells(msa)
    if set(mc.get("drop", ())) != DROP:
        raise SystemExit(f"stepir_fam_msa: {op.name}: dropped launch names {sorted(mc.get('drop', ()))}, the Go form "
                         f"assumes {sorted(DROP)}")
    LS = sys.modules["lower_sparse"]
    r = _row_literals(msa)
    return dict(family="msa", ctx=True, which=which, Hq=int(mc["Hq"]), fw=r["fw"],
                kv_elem=1 if r["kv_cache_dtype"] == "fp8" else 2, gemm_fp8=int(r["gemm_type"] == "fp8_block"),
                topk_radix=int(r["kernel_source"].endswith("topk_radix")), hidden=int(LS.M3_HIDDEN), hd=int(LS.M3_HD),
                idx_d=int(LS.M3_IDX_D), blk=int(LS.M3_BLK), topk=int(LS.M3_TOPK), gqa=int(LS.M3_GQA), sms=int(LS.SMS),
                recipe_module=lf.__globals__.get("__name__", ""))
