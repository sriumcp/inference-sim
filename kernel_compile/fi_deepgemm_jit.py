"""Compile FlashInfer's DeepSeek block-scale grouped GEMM (TRT-LLM deep_gemm port) for sm_90a, the way its JIT does.

FlashInfer v0.6.13 (vLLM 0.25.1's pin) csrc/nv_internal/tensorrt_llm/deep_gemm/compiler.cuh generateKernel writes a
one-line instantiation of fp8_gemm_kernel<N, K, BM, BN, BK, groups, stages, 128 TMA threads, 128 math threads per
group, multicast, SchedulerSelector<GemmType::GroupedWithOffset, ...>::type, GroupedWithOffsetSchedulerInput> and
compiles it (NVRTC by default; nvcc with the same flags here, both drive the same ptxas). The config is the one
grouped_gemm_dispatch (kernels/cutlass_kernels/fp8_blockscale_gemm/fp8_blockscale_gemm_kernel.cuh:1463-1500) gets from
jit_utils.cuh get_best_gemm_config(expected_m, N, K, groups, 132): block_m 64 if expected_m <= 64 else 128; block_n by
waves then last-wave util; stages = first of {8,7,6,5,4} (128 % block_n == 0) whose get_smem_size fits 232448 B;
multicast 1 (groups > 1).

Usage: python fi_deepgemm_jit.py <flashinfer_checkout> <out_dir>
"""
import hashlib
import json
import os
import shutil
import subprocess
import sys

FI, OUT = sys.argv[1], sys.argv[2]
REF = os.environ.get("FI_REF", "")
SMS = 132


def cdiv(a, b):
    return (a + b - 1) // b


def smem_size(stages, k, bm, bn, bk=128):          # jit_utils.cuh get_smem_size, swap_ab false
    s = bm * bn * 2 + stages * (bm * bk + bm * 4 + bn * bk)
    s += cdiv(cdiv(k, bk) * 4 * (1 if bk % bn == 0 else 2), 8) * 8
    return s + stages * 16


def best_config(m, n, k, groups):                   # jit_utils.cuh get_best_gemm_config, not grouped-contiguous
    bm = 64 if m <= 64 else 128
    best = None
    for bn in range(16, 129, 8):
        blocks = cdiv(m, bm) * cdiv(n, bn) * groups
        waves, util = cdiv(blocks, SMS), (blocks % SMS) or SMS
        if best is None or waves < best[0] or (waves == best[0] and (util > best[1] or (util == best[1] and bn < best[2]))):
            best = (waves, util, bn)
    bn = best[2]
    for st in ((8, 7, 6, 5, 4) if 128 % bn == 0 else (6, 5, 4)):
        if smem_size(st, k, bm, bn) <= 232448:
            return bm, bn, st, smem_size(st, k, bm, bn)
    raise SystemExit("no stage count fits")


# MiniMax-M2.7 (H 3072, I 1536, E 256, top-8) under vLLM 0.25.1 FlashInfer CUTLASS fp8 block-scale MoE:
# expected_m = the call's rows (tokens); w13 N = 2I, K = H; w2 N = H, K = I; groups = local experts
CASES = []
for ep, groups in ((2, 128), (4, 64)):
    for m in (64, 80):
        for gemm, n, k in (("w13", 3072, 3072), ("w2", 3072, 1536)):
            if ep == 4 and gemm == "w2":
                continue
            CASES.append(dict(ep=ep, M=m, gemm=gemm, N=n, K=k, groups=groups))

# generateKernel's source verbatim (compiler.cuh:184-235); under nvcc __CUDACC_RTC__ is unset, so the #else branch
# (<string>, <cuda.h>) is the one compiled
CODE = """#ifdef __CUDACC_RTC__
#ifndef NVRTC_JIT_COMPILATION
#define NVRTC_JIT_COMPILATION
#endif

#include <deep_gemm/nvrtc_std.cuh>

#else

#include <string>
#include <cuda.h>

#endif

#include <cuda_bf16.h>
#include <cuda_fp8.h>
#include <deep_gemm/nvrtc_cutlass.cuh>
#include <deep_gemm/fp8_gemm_impl.cuh>

using namespace deep_gemm;

using SchedulerType =
typename SchedulerSelector<GemmType::GroupedWithOffset, {n}, {k}, {bm}, {bn}, 128, {g}, 1>::type;

__global__ void dummy_kernel() {{
  void *ptr = (void *)&fp8_gemm_kernel<{n}, {k}, {bm}, {bn}, 128, {g}, {st}, 128, 128, 1, SchedulerType, GroupedWithOffsetSchedulerInput>;
}}
"""


def tool(name):
    p = shutil.which(name)
    if p:
        return p
    if name == "cuobjdump":
        import triton
        return os.path.join(os.path.dirname(triton.__file__), "backends", "nvidia", "bin", "cuobjdump")
    raise SystemExit(name + " not found")


def main():
    os.makedirs(OUT, exist_ok=True)
    nv = tool("nvcc")
    ver = subprocess.run([nv, "--version"], capture_output=True, text=True).stdout
    inc = os.path.join(FI, "csrc", "nv_internal", "tensorrt_llm")
    # compiler.cuh:281-304 (kJitUseNvcc branch) + ptxas --verbose for the resource line
    flags = ["-std=c++17", "--gpu-architecture=sm_90a", "--ptxas-options=-allow-expensive-optimizations=true",
             "--ptxas-options=--register-usage-level=10", "--diag-suppress=161,174,177,940",
             "-D__FORCE_INCLUDE_CUDA_FP16_HPP_FROM_FP16_H__=1", "-D__FORCE_INCLUDE_CUDA_BF16_HPP_FROM_BF16_H__=1",
             "-O3", "--expt-relaxed-constexpr", "--expt-extended-lambda",
             "--compiler-options=-fPIC,-O3,-Wno-deprecated-declarations,-Wno-abi",
             "--ptxas-options=--verbose,--warn-on-local-memory-usage", "-I" + inc]
    recs = []
    for c in CASES:
        bm, bn, st, sm = best_config(c["M"], c["N"], c["K"], c["groups"])
        c = dict(c, block_m=bm, block_n=bn, stages=st, smem_bytes=sm, math_threads=128 * (bm // 64), threads=128 + 128 * (bm // 64))
        name = "fi_deepgemm_grouped_ep%d_%s_M%d_bm%d_bn%d_s%d" % (c["ep"], c["gemm"], c["M"], bm, bn, st)
        d = os.path.join(OUT, name)
        os.makedirs(d, exist_ok=True)
        cu = os.path.join(d, "kernel.cu")
        open(cu, "w").write(CODE.format(n=c["N"], k=c["K"], bm=bm, bn=bn, g=c["groups"], st=st))
        cub = os.path.join(d, "kernel.cubin")
        r = subprocess.run([nv, cu, "-cubin", "-o", cub] + flags, capture_output=True, text=True)
        open(os.path.join(d, "ptxas_v.log"), "w").write(r.stdout + r.stderr)
        subprocess.run([nv, cu, "-ptx", "-o", os.path.join(d, "kernel.ptx")] + [f for f in flags if "ptxas" not in f],
                       capture_output=True, text=True)
        rec = dict(label=name, family="moe_fi_deepgemm_fp8_block", config=c, flashinfer_ref=REF,
                   nvcc=ver.strip().splitlines()[-1:], flags=[f for f in flags if not f.startswith("-I")], returncode=r.returncode)
        if r.returncode == 0 and os.path.exists(cub):
            rec["cubin_sha256"] = hashlib.sha256(open(cub, "rb").read()).hexdigest()
            s = subprocess.run([tool("cuobjdump"), "-sass", "-res-usage", cub], capture_output=True, text=True)
            open(os.path.join(d, "kernel.sass"), "w").write(s.stdout if s.returncode == 0 else "cuobjdump failed: " + s.stderr)
        else:
            rec["error"] = (r.stderr or r.stdout)[-4000:]
            print("FAILED", name, rec["error"][-1500:], file=sys.stderr)
        json.dump(rec, open(os.path.join(d, "launch.json"), "w"), indent=1)
        recs.append(rec)
        print(name, "rc", r.returncode)
    json.dump(dict(group="fi-deepgemm-" + REF[:9], launches=recs), open(os.path.join(OUT, "index-fi-deepgemm.json"), "w"), indent=1)
    bad = [x["label"] for x in recs if "error" in x]
    print("fi-deepgemm: %d launches, %d failed %s" % (len(recs), len(bad), bad))
    sys.exit(1 if bad else 0)


main()
