"""stepir family plugin: the DeepSeek-V4 attention ops of recipes/_arch_deepseek_v4.py (layers_deepseek_v4) as step-IR
templates for the Go evaluator (vllm-engine/vllmengine/expstep/dsv4.go; contract: expstep/PORTING.md).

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
import gzip
import os
import sys

import numpy as np

_BREADTH = os.path.join(os.path.dirname(os.path.dirname(os.path.abspath(__file__))), "breadth")
if _BREADTH not in sys.path:
    sys.path.insert(0, _BREADTH)
import launch  # noqa: E402

# the launch fields the waves form reads (launch.py _launch, tm = -1), in the order the IR's gemm rows hold them
GEMM_COLS = ("grid", "occ", "units", "u_tc_bf16", "u_tc_fp8", "u_tc_tf32", "u_cc", "u_sfu", "skew", "hbm_bytes",
             "l2_bytes", "dep", "link_bytes", "link_steps", "nvls_bytes", "net_bytes", "net_steps", "pcie_bytes",
             "pcie_steps", "comm_sms", "mma_v2", "ilp", "host_ops", "u_chain", "u_gdep", "u_mchain", "smem_bytes")


def _cells(fn):
    return {n: c.cell_contents for n, c in zip(fn.__code__.co_freevars, fn.__closure__ or ())}


def _b64(a):
    return base64.b64encode(np.ascontiguousarray(np.asarray(a, "<f8")).tobytes()).decode()


def _gemm_rows(PIN, N, K, mnbt):
    """PIN.gemm(T, N, K, 'fp8_block') launch rows for T = 1..mnbt: (offsets, flat rows). Refuses rows the Go waves
    port does not carry (a second alt or stream, harness fields)."""
    off, rows = [0, 0], []
    for T in range(1, mnbt + 1):
        L = PIN.gemm(T, N, K, "fp8_block", "stepir", 0)
        if L["alt"].nunique() != 1 or (L["stream"].to_numpy() != 0).any():
            raise SystemExit(f"stepir_fam_dsv4: gemm ({T},{N},{K}) has alts/streams the template does not carry")
        if (L["tm"].to_numpy(float) != -1).any() or (L["n_iter"].to_numpy(float) < 0).any():
            raise SystemExit(f"stepir_fam_dsv4: gemm ({T},{N},{K}) has harness fields")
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


# --------------------------------------------------------------------------- checked-in Go fixture
def write_fixture(out_dir):
    """The Go parity fixture for these families (expstep/testdata/dsv4_ir.json, dsv4_ref.jsonl): the deepseek-v4-pro
    catalog entry's attention shapes at small serve limits (max_num_batched_tokens 48, max_num_seqs 16) under both
    analysed tags, theta = breadth/launch.py's prior medians (no fitted value), zero count tables. Each reference line
    holds a batch and, per template op, rep * (G, H) as stepmodel prices it (fastpath.price_rows); the Go test
    compares every op's price on its own."""
    import gzip, json
    import random
    import tempfile
    import stepmodel as SM
    import stepir
    th = tempfile.NamedTemporaryFile("w", suffix=".json", delete=False)
    json.dump({"forms": {"waves": {"theta": {t[0]: float(np.log(t[1])) for t in launch.THETA}}}}, th)
    th.close()
    serve = {"tp": 8, "max_num_seqs": 16, "max_num_batched_tokens": 48, "kv_cache_dtype": "fp8", "block_size": 256,
             "cudagraph_mode": "FULL_DECODE_ONLY", "max_model_len": 4096, "enable_prefix_caching": False,
             "quantization": "deepseek_v4_fp8"}
    kinds = ("csa128_hash_first_moe", "csa128_moe", "csa4_moe")
    templates, models, cfg0 = [], [], None
    for tag in ("0.25.1", "0.21.0"):
        sm = SM.StepModel("deepseek-v4-pro", serve, recipe="vllm-" + tag, theta=th.name)
        cfg = sm.cfg
        if cfg0 is None:
            cfg0 = cfg
        assert (cfg["q"], cfg["max_num_batched_tokens"], cfg["max_num_seqs"]) == (cfg0["q"], 48, 16)
        ops = []
        for op in sm.ops:
            kind = op.name.split(":", 1)[1].split("/")[0] if op.name.startswith("L:") else None
            if kind not in kinds:
                continue
            t = template(sm, op)
            if t is None or (t["family"] == "dsv4_step_meta" and kind != kinds[0]) or \
                    (t["family"] != "dsv4_step_meta" and kind == kinds[0]):
                continue
            t["rep"] = float(op.rep(None))
            t["name"] = f"v{tag}:{op.name}"
            templates.append(t)
            ops.append((t["name"], op))
        models.append((sm, ops))
    os.unlink(th.name)
    sm = models[0][0]
    cfg = sm.cfg
    q, mnbt, mns, cap, dmr = cfg["q"], cfg["max_num_batched_tokens"], cfg["max_num_seqs"], cfg["max_capture"], cfg["dec_max_reqs"]
    z = lambda n: stepir._b64(np.zeros(n))
    e = {n: float(np.exp(float(sm.theta[i]))) for i, n in enumerate(launch.NAMES)}
    chip = launch.Chip()
    ir = dict(version=stepir.IR_VERSION, kind="blis-exp-step-ir", generator=dict(evaluator=stepir.evaluator_digest()),
              init={"model": "fixture-dsv4", "tp": 8, "version": "0.0.0", "settings": {}},
              cfg=dict(q=q, mnbt=mnbt, mns=mns, max_capture=cap, dec_max_reqs=dmr,
                       dec_sizes=list(map(int, cfg["dec_sizes"])), tok_sizes=list(map(int, cfg["tok_sizes"])),
                       nl=cfg["_nl"], breakable=bool(cfg["breakable"]), spec_k=int(cfg["spec_k"])),
              coef=e, chip=dict(sms=chip.sms, bf16=chip.bf16, fp8=chip.fp8, tf32=chip.tf32, fp32=chip.fp32, hbm=chip.hbm),
              compose=dict(t_pyop=e["t_pyop"], t_host=e["t_host"], t_drv=e["t_host"], pyops={"FULL": 0.0, "PIECEWISE": 0.0, "EAGER": 0.0}, replays={"FULL": 1, "PIECEWISE": 0, "EAGER": 0},
                           chain=[[0.0, 0.0]], update=[0.0, 0.0]),
              tables={"full_G": z(dmr + 1), "full_H": z(dmr + 1), "T_G": z(mnbt + 1), "T_H": z(mnbt + 1),
                      "Bpw_G": z(mns + 1), "Bpw_H": z(mns + 1), "Beg_G": z(mns + 1), "Beg_H": z(mns + 1)},
              templates=templates)
    rng = random.Random(11)
    batches = [tuple(map(tuple, b)) for b in stepir.synth_batches(cfg, 4096, n=300, seed=5)]
    for B in (1, 2, 3, 5, 8, 13, 16):                     # FULL: uniform decode, short to long contexts
        for c in (1, 3, 64, 127, 128, 129, 600, 1023, 4000):
            batches.append(((q, c),) * B)
    for _ in range(100):                                  # chunked prefill on long prefixes, mixed with decodes
        rows = [(rng.randint(1, 30), rng.randint(0, 3900))] + [(1, rng.randint(1, 4000)) for _ in range(rng.randint(0, 15))]
        if sum(r[0] for r in rows) <= mnbt and len(rows) <= mns:
            batches.append(tuple(rows))
    for _ in range(60):                                   # several prefill chunks (2..4 chunks of 4 requests)
        n = rng.randint(5, 16)
        rows = [(rng.randint(2, 3), rng.randint(0, 2000)) for _ in range(n)]
        if sum(r[0] for r in rows) <= mnbt:
            batches.append(tuple(rows))
    batches = list(dict.fromkeys(batches))
    os.makedirs(out_dir, exist_ok=True)
    with gzip.GzipFile(os.path.join(out_dir, "dsv4_ir.json.gz"), "wb", mtime=0) as f:
        f.write(json.dumps(ir, separators=(",", ":")).encode())
    n = 0
    with open(os.path.join(out_dir, "dsv4_ref.jsonl"), "w") as f:
        for b in batches:
            ops = {}
            for smv, lst in models:
                geo = smv.recipe.geometry(b, smv.cfg)
                for name, op in lst:
                    G, H = smv._op_price(op, op.key(geo))[:2]
                    r = op.rep(geo)
                    ops[name] = [r * G, r * H]
            f.write(json.dumps({"b": [list(x) for x in b], "mode": geo["mode"], "ops": ops}) + "\n")
            n += 1
    print(f"stepir_fam_dsv4: fixture {len(templates)} templates, {n} batches -> {out_dir}", file=sys.stderr)


if __name__ == "__main__":
    sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
    import stepmodel  # noqa: F401  (puts breadth/ on sys.path)
    write_fixture(sys.argv[1])
