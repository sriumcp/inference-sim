"""What MiniMax-M3's block-sparse Triton kernels issue on sm_90, read from their compiled code.

vLLM 93d8f834 runs vllm/models/minimax_m3/common/ops/{sparse_attn,index_topk}.py on compute capability 9.0
(common/sparse_attention.py select_main_impl_cls, common/indexer.py select_indexer_impl_cls). This compiles each
kernel body for sm_90 with the Triton that release pins (torch 2.11.0 requires triton 3.6.0) and lists it with nvdisasm;
no GPU is used. For every instantiation the launchers can reach, it prints a Go literal of facts.BlockSparseCode: a
warp's instructions outside the main loop and in one step of it (the first step apart where the code branches on it),
the barriers likewise, the tensor and special-function instructions of a step, the registers and the shared memory.

Usage: python m3_sparse_triton.py <directory of vllm/models/minimax_m3/common/ops> <new output directory>
"""
import importlib.util
import inspect
import multiprocessing
import os
import re
import subprocess
import sys
import types

import torch
import triton
import triton.language as tl
from triton.backends.compiler import GPUTarget
from triton.compiler import ASTSource

sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
import cubin_facts  # noqa: E402

SRC, OUT = sys.argv[1], sys.argv[2]; ARCH=int(sys.argv[3]) if len(sys.argv)>3 else 90
NVDISASM = os.path.join(os.path.dirname(triton.__file__), "backends/nvidia/bin/nvdisasm")
INS = re.compile(r"^\s*/\*([0-9a-f]+)\*/\s+(.*?);")


def module(name, **k):
    m = types.ModuleType(name)
    m.__dict__.update(k)
    sys.modules[name] = m


def load(path):
    s = importlib.util.spec_from_file_location(os.path.basename(path)[:-3], path)
    m = importlib.util.module_from_spec(s)
    s.loader.exec_module(m)
    return m


def listing(text):
    ins, labels = [], {}
    for line in text.splitlines():
        m = re.match(r"^\s*(\.L\w+):", line)
        if m:
            labels[m.group(1)] = len(ins)
            continue
        m = INS.match(line)
        if m:
            ins.append(m.group(2).strip())
    return ins, labels


def target(ins, labels, i):
    m = re.search(r"\bBRA\b.*`\((\.L\w+)\)", ins[i])
    return labels.get(m.group(1)) if m else None


def bars(body):
    return sum(re.search(r"\bBAR\b", x) is not None for x in body)


def count(body, op):
    return sum(re.sub(r"^@!?U?P\w+\s+", "", x).startswith(op) for x in body)


def tensor(body, warps):
    """Tensor operations (two per multiply-add) of a program over body, and 1 where they are the mma.sync form."""
    ops = 0
    for x in body:
        m = re.search(r"\bHGMMA(?:_|\.)(\d+)x(\d+)x(\d+)", x)  # the warp group's
        ops += 2 * int(m.group(1)) * int(m.group(2)) * int(m.group(3)) if m else 0
    sync = count(body, "HMMA")  # one warp's 16 x 8 x 16
    return ops + sync * warps * 2 * 16 * 8 * 16, int(sync > 0)


def facts(name, warps, shared):
    ins, labels = listing(open(os.path.join(OUT, name + ".sass")).read())
    end = next(i for i in range(len(ins)) if target(ins, labels, i) == i)  # past it: the trap loop and padding
    ins = ins[:end]
    _, ks = cubin_facts.cubin_kernels(open(os.path.join(OUT, name + ".cubin"), "rb").read())
    f = dict(Warps=warps, Regs=ks[0]["regs"], Smem=shared)
    loops = [(target(ins, labels, i), i) for i in range(end) if (target(ins, labels, i) or end) < i]
    if not loops:
        return dict(f, Fixed=end, FixedBars=bars(ins), SFU=count(ins, "MUFU"))
    a, b = max(loops, key=lambda x: x[1] - x[0])
    body, rest = ins[a:b + 1], ins[:a] + ins[b + 1:]
    f.update(Fixed=len(rest), FixedBars=bars(rest), SFU=count(body, "MUFU"), Tensor=tensor(body, warps)[0], Sync=tensor(body, warps)[1])
    # `if i != 0` compiles to a forward branch over one arm that ends in a jump over the other.
    for i in range(a, b):
        t = target(ins, labels, i)
        j = (t or 0) - 1
        u = target(ins, labels, j) if t and a < i < j < b else None
        if u and ins[j].startswith("BRA") and t < u <= b:
            later, first = ins[i + 1:t], ins[t:u]  # two merges and one
            if len(later) < len(first):
                later, first = first, later
            return dict(f, First=len(body) - len(later), FirstBars=bars(body) - bars(later), Step=len(body) - len(first), StepBars=bars(body) - bars(first))
    return dict(f, First=len(body), FirstBars=bars(body), Step=len(body), StepBars=bars(body))


def compile_kernel(name, kernel, pointers, const, warps=4, stages=3):
    JOBS.append((name, kernel, pointers, const, warps, stages))


JOBS = []


def run(i):
    name, kernel, pointers, const, warps, stages = JOBS[i]
    while not isinstance(kernel, triton.runtime.jit.JITFunction):
        kernel = kernel.fn
    sig = {p: pointers.get(p, "i32") for p in inspect.signature(kernel.fn).parameters if p not in const}
    ONE = {"stride_qd","stride_kv_d","stride_tk","stride_od","stride_q_d","stride_ik_d","stride_s_k","stride_ti_t","stride_ts_t","stride_tif_t","stride_l_h","stride_lse_h","stride_outd","stride_o_d","stride_out_d","local_blocks"}
    FREE = {"seq_lens","prefix_lens","decode_query_len","total_q","num_kv_heads","num_kv_chunks","num_topk_chunks","chunk_blocks","num_idx_heads","stride_l_b","cu_seqlens"} if name.startswith(("CodeAttend_","CodeScore_","CodeTopK_")) else {"decode_query_len","total_q","num_kv_heads","num_kv_chunks","num_topk_chunks","chunk_blocks","num_idx_heads"}
    params = list(inspect.signature(kernel.fn).parameters); const = dict(const)
    for p in params:
        if p in ONE and p not in const: const[p] = 1; sig.pop(p)
    attrs = {(i,): [["tt.divisibility", 16]] for i, p in enumerate(params) if p in sig and p not in FREE and sig[p] != "fp32"}
    if name.endswith(("_1_1", "_16")) or i == 0: print("//", name, "i32 left", [p for i, p in enumerate(params) if p in sig and (i,) not in attrs], "ones", [p for p in params if const.get(p) == 1 and p in ONE], "div", [params[k[0]] for k in attrs if sig[params[k[0]]]=="i32"], flush=True)
    src = ASTSource(fn=kernel, signature={**sig, **{c: "constexpr" for c in const}}, constexprs=const, attrs=attrs)
    r = triton.compile(src, target=GPUTarget("cuda", ARCH, 32), options={"num_warps": warps, "num_stages": stages})
    base = os.path.join(OUT, name)
    open(base + ".cubin", "wb").write(r.asm["cubin"])
    o = subprocess.run([NVDISASM, "-c", "-hex", base + ".cubin"], capture_output=True, text=True, check=True)
    open(base + ".sass", "w").write(o.stdout)
    f = facts(name, warps, r.metadata.shared)
    return "\t{%s}: {%s}," % (", ".join((name.split("_") + ["0"])[:3]), ", ".join("%s: %d" % (k, v) for k, v in f.items() if v))


def main():
    os.makedirs(OUT)
    module("vllm")
    module("vllm.platforms", current_platform=None)
    module("vllm.triton_utils", tl=tl, triton=triton)
    module("vllm.utils")
    module("vllm.utils.math_utils", round_up=lambda x, y: (x + y - 1) // y * y)
    att, idx = load(os.path.join(SRC, "sparse_attn.py")), load(os.path.join(SRC, "index_topk.py"))
    print("// triton", triton.__version__, "torch", torch.__version__)
    bf, i4, f4 = "*bf16", "*i32", "*fp32"
    keys = dict(BLOCK_SIZE_K=128)
    for h in (4, 8, 16):
        compile_kernel(f"CodeAttend_{h}", att._gqa_sparse_fwd_kernel,
                       dict(q_ptr=bf, kv_cache_ptr=bf, t_ptr=i4, o_ptr=bf, block_table_ptr=i4, cu_seqlens_q=i4, cu_seqblocks_q=i4, seq_lens=i4, prefix_lens=i4, sm_scale="fp32"),
                       dict(keys, BLOCK_SIZE_Q=1, BLOCK_SIZE_D=128, BLOCK_SIZE_H=h, BLOCK_SIZE_T=16, BLOCK_SIZE_QH=h, USE_FP8=False, num_q_loop=1))
    compile_kernel("CodeAttendDecode_16", att._gqa_sparse_decode_kernel,
                   dict(q_ptr=bf, kv_cache_ptr=bf, t_ptr=i4, o_ptr=bf, lse_ptr=f4, block_table_ptr=i4, seq_lens=i4, sm_scale="fp32"),
                   dict(keys, NUM_TOPK_CHUNKS=16, BLOCK_SIZE_H=16, BLOCK_SIZE_D=128, BLOCK_SIZE_T=16, USE_FP8=False, USE_PDL=True))
    compile_kernel("CodeAttendDecode_16_1", att._gqa_sparse_decode_kernel,
                   dict(q_ptr=bf, kv_cache_ptr="*fp8e4nv", t_ptr=i4, o_ptr=bf, lse_ptr=f4, block_table_ptr=i4, seq_lens=i4, sm_scale="fp32"),
                   dict(keys, NUM_TOPK_CHUNKS=16, BLOCK_SIZE_H=16, BLOCK_SIZE_D=128, BLOCK_SIZE_T=16, USE_FP8=True, USE_PDL=True))
    for c in (1, 2, 4, 8, 16):
        compile_kernel(f"CodeAttendMerge_{c}", att._merge_topk_attn_out_kernel, dict(o_ptr=bf, lse_ptr=f4, out_ptr=bf),
                       dict(NUM_TOPK_CHUNKS=c, BLOCK_SIZE_D=128, USE_PDL=True))
    compile_kernel("CodeScore_64", idx._index_block_score_kernel,
                   dict(q_ptr=bf, ik_cache_ptr=bf, score_ptr=f4, block_table_ptr=i4, cu_seqlens=i4, seq_lens=i4, prefix_lens=i4), dict(keys, head_dim=128, BLOCK_SIZE_Q=64))
    for k, w in ((64, 2), (128, 4), (256, 8), (512, 8)):
        compile_kernel(f"CodeTopK_{k}", idx._topk_index_kernel, dict(s_ptr=f4, ti_ptr=i4, cu_seqlens=i4, cu_seqblocks_q=i4, prefix_lens=i4),
                       dict(sample_interval=1, block_size=128, init_blocks=0, local_blocks=1, BLOCK_SIZE_K=k, BLOCK_SIZE_T=16, MASK_INIT=False, MASK_LOCAL=False), w, 2)
    for k, w in ((64, 2), (128, 4), (256, 4)):
        compile_kernel(f"CodeTopKPartial_{k}", idx._topk_index_partial_kernel, dict(s_ptr=f4, ts_partial_ptr=f4, ti_partial_ptr=i4, seq_lens=i4),
                       dict(block_size=128, topk=16, BLOCK_SIZE_K=k, BLOCK_SIZE_T=16, USE_PDL=True), w, 2)
    for k in (16, 32, 64, 128, 256):
        compile_kernel(f"CodeTopKMerge_{k}", idx._topk_index_merge_kernel, dict(ts_partial_ptr=f4, ti_partial_ptr=i4, ti_final_ptr=i4, seq_lens=i4),
                       dict(block_size=128, topk=16, BLOCK_SIZE_K=k, BLOCK_SIZE_T=16, USE_PDL=True))
    for h in (1, 2, 4):
        for q in (1, 2, 4, 8):
            compile_kernel(f"CodeScoreDecode_{h}_{q}", idx._decode_index_score_kernel, dict(q_ptr=bf, ik_cache_ptr=bf, score_ptr=f4, block_table_ptr=i4, seq_lens=i4),
                           dict(keys, num_idx_heads=h, head_dim=128, BLOCK_SIZE_Q=q, USE_PDL=True), 4, 2 if h > 1 and q > 1 else 3)
    with multiprocessing.get_context("fork").Pool(min(4, os.cpu_count() or 1)) as pool:
        print("\n".join(pool.map(run, range(len(JOBS)), chunksize=1)))


main()
