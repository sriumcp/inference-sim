"""What SGLang c4af57ff's Triton attention kernels issue on sm_100a, read from their compiled code.

Compiles _fwd_kernel (extend_attention.py), _fwd_grouped_kernel_stage1 and _fwd_kernel_stage2 (decode_attention.py) of
python/sglang/kernels/ops/attention with Triton 3.8.0, the version that commit's Torch 2.14.1 pins, for a bf16 cache of page size 1;
no GPU is used. For each kernel and each natural loop of it, prints a warp's instructions, barriers, special-function and
tensor instructions, and what is outside every loop: facts/triton_attention.go. Registers: cuobjdump -res-usage on the cubins.

Usage: python sglang_triton_attention.py <directory of kernels/ops/attention> <new output directory>
"""

import ast
import inspect
import os
import re
import subprocess
import sys

import triton
from triton.backends.compiler import GPUTarget
from triton.compiler import ASTSource

SRC, OUT = sys.argv[1], sys.argv[2]
NVDISASM = os.path.join(os.path.dirname(triton.__file__), "backends/nvidia/bin/nvdisasm")


def load(name, wanted):
    """The kernels alone, without the module's SGLang imports."""
    text = open(os.path.join(SRC, name)).read()
    lines, out = text.split("\n"), ["import triton", "import triton.language as tl"]
    for n in ast.parse(text).body:
        if isinstance(n, ast.FunctionDef) and n.name in wanted:
            out.append("\n".join(lines[min([d.lineno for d in n.decorator_list] + [n.lineno]) - 1 : n.end_lineno]))
    path = os.path.join(OUT, name)
    open(path, "w").write("\n\n".join(out))
    sys.path.insert(0, OUT)
    return __import__(name[:-3])


INS = re.compile(r"^\s*/\*([0-9a-f]+)\*/\s+(.*?);")


def listing(t):
    ins, lab = [], {}
    for l in t.splitlines():
        m = re.match(r"^\s*(\.L\w+):", l)
        if m:
            lab[m.group(1)] = len(ins)
            continue
        m = INS.match(l)
        if m:
            ins.append(m.group(2).strip())
    return ins, lab


def natural(ins, lab):
    n = len(ins)
    succ = [[] for _ in ins]
    for i, x in enumerate(ins):
        g = re.match(r"^@!?U?P\w+\s+", x)
        y = x[g.end() :] if g else x
        op = y.split()[0]
        t = [lab[q] for q in re.findall(r"`\((\.L\w+)\)", y) if q in lab]
        if op.startswith(("BRA", "JMP")):
            succ[i] += t
            if g or re.search(r"\bU?P\d", y) or ".ANY" in y or "UP" in y:
                succ[i].append(i + 1)
        elif op.startswith(("EXIT", "RET")):
            if g:
                succ[i].append(i + 1)
        else:
            succ[i].append(i + 1)
        succ[i] = [s for s in succ[i] if s < n]
    reach = {0}
    st = [0]
    while st:
        for s in succ[st.pop()]:
            if s not in reach:
                reach.add(s)
                st.append(s)
    pred = [[] for _ in ins]
    for i in reach:
        for s in succ[i]:
            pred[s].append(i)
    order = []
    seen = set()
    st = [(0, iter(succ[0]))]
    seen.add(0)
    while st:
        u, it = st[-1]
        for v in it:
            if v not in seen:
                seen.add(v)
                st.append((v, iter(succ[v])))
                break
        else:
            order.append(u)
            st.pop()
    rpo = order[::-1]
    num = {u: k for k, u in enumerate(rpo)}
    idom = {0: 0}
    ch = True
    while ch:
        ch = False
        for u in rpo[1:]:
            d = None
            for p in pred[u]:
                if p in idom:
                    if d is None:
                        d = p
                    else:
                        a, b = p, d
                        while a != b:
                            while num[a] > num[b]:
                                a = idom[a]
                            while num[b] > num[a]:
                                b = idom[b]
                        d = a
            if idom.get(u) != d:
                idom[u] = d
                ch = True

    def dom(a, b):
        while num[b] > num[a]:
            b = idom[b]
        return a == b

    L = {}
    for i in reach:
        for s in succ[i]:
            if dom(s, i):
                body = L.setdefault(s, {s})
                st = [i]
                while st:
                    u = st.pop()
                    if u not in body:
                        body.add(u)
                        st += pred[u]
    return L, reach


def aligned(fn, sig):
    """The marks Triton's launcher puts on these calls: every pointer and stride is a multiple of 16."""
    return {(i,): [["tt.divisibility", 16]] for i, n in enumerate(fn.arg_names) if sig[n] != "constexpr" and ("*" in sig[n] or n.startswith("stride"))}


def build(fn, types, const, opt, cap, tag):
    sig = {}
    cons = {}
    ps = inspect.signature(fn.fn).parameters if hasattr(fn, "fn") else {}
    for n in fn.arg_names:
        d = ps[n].default if n in ps else inspect._empty
        if n in const:
            cons[n] = const[n]
            sig[n] = "constexpr"
        elif n in types:
            sig[n] = types[n]
        elif d is not inspect._empty and (d is None or "constexpr" in str(ps[n].annotation)):
            cons[n] = d
            sig[n] = "constexpr"
        elif d is not inspect._empty:
            sig[n] = "i32"
        elif n.startswith("stride") or n in ("kv_group_num", "compact_batch_size", "forced_kv_splits"):
            sig[n] = "i32" if "buf" not in n else "i64"
        elif n in ("sm_scale", "sm_scale_withk", "k_scale", "v_scale"):
            sig[n] = "fp32"
        else:
            raise SystemExit("arg " + n)
    k = triton.compile(ASTSource(fn, sig, cons, aligned(fn, sig)), target=GPUTarget("cuda", cap, 32), options=opt)
    a = k.asm
    p = os.path.join(OUT, tag)
    open(p + ".cubin", "wb").write(a["cubin"])
    ins, lab = listing(subprocess.run([NVDISASM, "-c", p + ".cubin"], capture_output=True, text=True, check=True).stdout)
    loops, reach = natural(ins, lab)

    def show(what, body):
        n = lambda op: sum(re.sub(r"^@!?U?P\w+\s+", "", ins[i]).startswith(op) for i in body)
        print(tag, "smem", k.metadata.shared, what, len(body), "BAR", n("BAR"), "MUFU", n("MUFU"), "HMMA", n("HMMA"), "UTCHMMA", n("UTCHMMA"))

    for h, body in sorted(loops.items()):
        if len(body) > 30:
            show("loop", body)
    show("outside", reach - set().union(*loops.values()))


B = "*bf16"


def decode(d, bn, g, cap):
    t = dict(Q=B, K_Buffer=B, V_Buffer=B, kv_indptr="*i32", kv_indices="*i64", Att_Out="*fp32", Att_Lse="*fp32", num_kv_splits="*i32", uneven_batch="*i32")
    c = dict(
        kv_group_num=g,
        q_head_num=2 * g,
        BLOCK_DMODEL=d,
        BLOCK_DPE=0,
        BLOCK_DV=d,
        BLOCK_N=32,
        BLOCK_H=16,
        MIN_BLOCK_KV=32,
        logit_cap=0.0,
        xai_temperature_len=-1,
        Lk=d,
        Lv=d,
    )
    build(dec._fwd_grouped_kernel_stage1, t, c, dict(num_warps=4, num_stages=2), cap, f"dec{d}g{g}c{cap}")


def merge(d, cap):
    t = dict(Mid_O="*fp32", Mid_O_1="*fp32", O=B, kv_indptr="*i32", num_kv_splits="*i32")
    c = dict(sink_ptr=None, MAX_KV_SPLITS=8, MIN_BLOCK_KV=32, BLOCK_DV=d, Lv=d, HAS_SINK=False)
    build(dec._fwd_kernel_stage2, t, c, dict(num_warps=4, num_stages=2), cap, f"mrg{d}c{cap}")


def extend(d, bm, cap):
    t = dict(Q_Extend=B, K_Extend=B, V_Extend=B, O_Extend=B, K_Buffer=B, V_Buffer=B, qo_indptr="*i32", kv_indptr="*i32", kv_indices="*i64")
    c = dict(
        LSE_Extend=None,
        mask_ptr=None,
        mask_indptr=None,
        sink_ptr=None,
        window_kv_offset_ptr=None,
        SLIDING_WINDOW_SIZE=-1,
        logit_cap=0.0,
        xai_temperature_len=-1,
        Lq=d,
        Lv=d,
        BLOCK_DMODEL=d,
        BLOCK_DPE=0,
        BLOCK_DV=d,
        BLOCK_M=bm,
        BLOCK_N=64,
        BLOCK_N_PREFIX=64,
        USE_CUSTOM_MASK=False,
        IS_CAUSAL=True,
        SKIP_PREFIX_CUSTOM_MASK=True,
        STORE_LSE=False,
        SKIP_PREFIX=False,
        SKIP_EXTEND=False,
        STORE_TRANSPOSE=False,
        HAS_SINK=False,
        USE_COMPACT_TILE_GRID=False,
        USE_EXP2=False,
        USE_FP8_PREFIX=False,
        USE_FP8_EXTEND=False,
        FP8_MAX=1.0,
    )
    build(exk._fwd_kernel, t, c, dict(num_warps=4, num_stages=1), cap, f"ext{d}c{cap}")


os.makedirs(OUT)
dec = load("decode_attention.py", {"tanh", "_fwd_grouped_kernel_stage1", "_fwd_kernel_stage2"})
exk = load("extend_attention.py", {"tanh", "_fwd_kernel"})
for width in (128, 256):
    decode(width, 32, 16, 100)
    merge(width, 100)
    extend(width, 64, 100)
