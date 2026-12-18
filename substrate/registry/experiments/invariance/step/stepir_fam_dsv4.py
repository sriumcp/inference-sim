"""stepir family plugin: the DeepSeek-V4 attention ops of recipes/_arch_deepseek_v4.py (layers_deepseek_v4) as step-IR
templates for the Go evaluator (engines/vllm/vllmengine/expstep/dsv4.go; contract: expstep/PORTING.md).

  dsv4_attn_impl   <kind>/attn_impl          (attn_impl: wq_b + fused insert, MLA compressor, C4 indexer, streams)
  dsv4_sparse_mla  <kind>/sparse_mla         (mla: FlashMLA sparse decode / chunked prefill, LS lowerings)
  dsv4_step_meta   <first kind>/step_attn_metadata (step_meta: the per-step attention metadata launches)

Every constant is a shape, a count or a lowering constant read from the op's closure cells, the arch module and
breadth/lower_sparse.py; nothing here is priced. The fp8-block GEMMs inside attn_impl (wq_b, indexer wq_b) are
exported as their theta-free launch rows per token count (PIN.gemm's lowering, the same rows the op concatenates);
the Go side prices them with theta at load.
"""
from __future__ import annotations

import base64
import sys

import numpy as np

import launch

# the launch fields the waves form reads (launch.py _launch, tm = -1), in the order the IR's gemm rows hold them
GEMM_COLS = ("grid", "occ", "units", "u_tc_bf16", "u_tc_fp8", "u_tc_tf32", "u_cc", "u_sfu", "skew", "hbm_bytes",
             "l2_bytes", "dep", "link_bytes", "link_steps", "nvls_bytes", "net_bytes", "net_steps", "pcie_bytes",
             "pcie_steps", "comm_sms", "mma_v2", "ilp", "host_ops", "u_chain", "u_gdep")


def _cells(fn):
    return {n: c.cell_contents for n, c in zip(fn.__code__.co_freevars, fn.__closure__ or ())}


def _b64(a):
    return base64.b64encode(np.ascontiguousarray(np.asarray(a, "<f8")).tobytes()).decode()


def _gemm_rows(PIN, N, K, mnbt):
    """PIN.gemm(T, N, K, 'fp8_block') launch rows for T = 1..mnbt: (offsets, flat rows). Refuses rows the Go waves
    port does not carry (a second alt or stream, u_mchain, harness fields)."""
    off, rows = [0, 0], []
    for T in range(1, mnbt + 1):
        L = PIN.gemm(T, N, K, "fp8_block", "stepir", 0)
        if L["alt"].nunique() != 1 or (L["stream"].to_numpy() != 0).any():
            raise SystemExit(f"stepir_fam_dsv4: gemm ({T},{N},{K}) has alts/streams the template does not carry")
        if (L["u_mchain"].to_numpy(float) != 0).any() or (L["tm"].to_numpy(float) != -1).any():
            raise SystemExit(f"stepir_fam_dsv4: gemm ({T},{N},{K}) has u_mchain or harness fields")
        a = np.stack([L[c].to_numpy(float) for c in GEMM_COLS], 1)
        if not np.isfinite(a).all():
            raise SystemExit(f"stepir_fam_dsv4: gemm ({T},{N},{K}) non-finite field")
        rows.append(a.reshape(-1))
        off.append(off[-1] + len(L))
    return off, _b64(np.concatenate(rows))


def _ls_consts():
    LS = sys.modules["lower_sparse"]
    return dict(ls_sms=int(LS.SMS), fmla_sd_cc=float(LS.FMLA_SD_CC), fmla_deq=float(LS.FMLA_DEQ),
                fmla_sp_cc=float(LS.FMLA_SP_CC), fmla_sp_chain=float(LS.FMLA_SP_CHAIN), ns=int(LS.NS),
                dg_paged_chain=float(LS.DG_PAGED_CHAIN), ls_bpt=float(LS.BPT))


def template(sm, op):
    lf = op.lower
    qn = getattr(lf, "__qualname__", "")
    if not qn.startswith("layers_deepseek_v4.<locals>."):
        return None
    which = qn.rsplit(".", 1)[1]
    c = _cells(lf)
    mod = lf.__globals__.get("__name__", "")
    mnbt = int(sm.cfg["max_num_batched_tokens"])
    if which == "attn_impl":
        PIN = lf.__globals__["PIN"]
        ci, cc, ce = _cells(c["indexer_op"]), _cells(c["compressor"]), _cells(c["ehost"])
        nai = c["n_attn_impl"]
        host = [int(nai(bp, bd)) for bp in (0, 1) for bd in (0, 1)]     # index 2*(Bp > 0) + (Bd > 0)
        for bp, bd in ((7, 0), (0, 9), (3, 40), (128, 1)):
            assert nai(bp, bd) == host[2 * (bp > 0) + (bd > 0)], "n_attn_impl is not a function of (Bp>0, Bd>0)"
        off_q, rows_q = _gemm_rows(PIN, c["Hl"] * c["D"], c["ql"], mnbt)
        t = dict(family="dsv4_attn_impl", ctx=True, v25=int(bool(c["v25"])), c4=int(bool(c["c4"])), py=int(bool(ce["py"])),
                 r=int(c["r"]), coff=int(cc["coff"]), D=int(c["D"]), Hl=int(c["Hl"]), Hp=int(c["Hp"]), ql=int(c["ql"]),
                 ih=int(c["ih"]), idd=int(c["idd"]), K=int(ci["K_TOP"]), BPT=float(c["BPT"]),
                 S_save=float(c["S_save"]), S_cmp=float(c["S_cmp"]), S_isave=float(c["S_isave"]), S_icmp=float(c["S_icmp"]),
                 host_ops=host, mnbt=mnbt, gemm_cols=list(GEMM_COLS), wq_b=dict(off=off_q, rows=rows_q), recipe_module=mod)
        if c["c4"]:
            off_i, rows_i = _gemm_rows(PIN, c["ih"] * c["idd"], c["ql"], mnbt)
            t["idx_wq_b"] = dict(off=off_i, rows=rows_i)
        t.update(_ls_consts())
        return t
    if which == "mla":
        nm = c["n_mla"]
        base = nm(0, 0)
        dec = nm(0, 1) - base
        one = nm(1, 0) - base                 # 1 chunk
        per = nm(5, 0) - nm(1, 0)             # 2 chunks - 1 chunk
        for bp, bd in ((1, 1), (4, 0), (9, 3), (17, 0), (128, 5), (512, 1)):
            nch = -(-bp // 4)
            assert nm(bp, bd) == base + (dec if bd else 0) + one + per * (nch - 1), "n_mla is not linear in the chunks"
        ce = _cells(c["ehost"])
        t = dict(family="dsv4_sparse_mla", ctx=True, v25=int(bool(c["v25"])), c4=int(bool(c["c4"])), py=int(bool(ce["py"])),
                 r=int(c["r"]), W=int(c["W"]), K=int(c["K_TOP"]), D=int(c["D"]), Hp=int(c["Hp"]), BPT=float(c["BPT"]),
                 host_base=int(base), host_dec=int(dec), host_pre1=int(one), host_chunk=int(per), recipe_module=mod)
        t.update(_ls_consts())
        return t
    if which == "step_meta":
        return dict(family="dsv4_step_meta", ctx=False, W=int(c["W"]), sms=int(lf.__globals__["SMS"]), recipe_module=mod)
    return None
