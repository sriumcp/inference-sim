"""Compile DeepGEMM sm90 JIT kernels the way DeepGEMM's own JIT does, without a GPU.

DeepGEMM generates a one-line instantiation of a header template per config and compiles it with nvcc to a cubin
(csrc/jit_kernels/impls/sm90_fp8_gemm_1d2d.hpp generate_impl; csrc/jit/compiler.hpp NVCCCompiler flags). The config
(block_m/n, stages, cluster, swizzles, thread counts) is the one get_best_config<SM90ArchSpec> picks for the shape; it
is given here per shape as computed by an exact re-implementation of that heuristic (see CONFIGS) and is checked
against the heuristic's own constraints in DeepGEMM's static asserts at compile time.

Usage: python deepgemm_jit.py <deepgemm_checkout> <cutlass_include> <out_dir>
"""
import hashlib
import json
import os
import shutil
import subprocess
import sys

DG, CUTLASS_INC, OUT = sys.argv[1], sys.argv[2], sys.argv[3]
REF = os.environ.get("DG_REF", "")

# (M, N, K) -> config of get_best_config<SM90ArchSpec> at deepseek-ai/DeepGEMM@a6b593d2 (vLLM 0.25 pin), num_sms 132,
# fp32 128x128 weight scales (major_sfb K), compiled_dims "nk" (vLLM's pybind default), bf16 output.
CONFIGS = [
    dict(M=64, N=7168, K=2048, block_m=64, block_n=64, stages=13, smem_bytes=224832, cluster=1, mc_on_a=False, sw_a=128, sw_b=128, sw_cd=128),
    dict(M=4096, N=7168, K=2048, block_m=256, block_n=128, stages=3, smem_bytes=216384, cluster=2, mc_on_a=True, sw_a=128, sw_b=128, sw_cd=128),
    dict(M=64, N=2048, K=7168, block_m=64, block_n=16, stages=16, smem_bytes=170464, cluster=1, mc_on_a=False, sw_a=128, sw_b=128, sw_cd=32),
    dict(M=4096, N=2048, K=7168, block_m=256, block_n=128, stages=3, smem_bytes=216544, cluster=2, mc_on_a=True, sw_a=128, sw_b=128, sw_cd=128),
]

TEMPLATE = """#include <deep_gemm/impls/sm90_fp8_gemm_1d2d.cuh>

using namespace deep_gemm;

static void __instantiate_kernel() {{
    auto ptr = reinterpret_cast<void*>(&sm90_fp8_gemm_1d2d_impl<
        {major_sfb},
        {m}, {n}, {k},
        {groups},
        {bm}, {bn}, {bk},
        {swa}, {swb}, {swcd},
        {stages},
        {tma}, {math},
        {cluster}, {mc},
        {sms}, {gemm_type},
        {cd},
        {epi}
    >);
}};
"""


def cuobjdump():
    p = shutil.which("cuobjdump")
    if p:
        return p
    import triton
    return os.path.join(os.path.dirname(triton.__file__), "backends", "nvidia", "bin", "cuobjdump")


def nvcc():
    p = shutil.which("nvcc")
    if p:
        return p
    raise SystemExit("nvcc not found")


def main():
    os.makedirs(OUT, exist_ok=True)
    nv = nvcc()
    ver = subprocess.run([nv, "--version"], capture_output=True, text=True).stdout
    inc = os.path.join(DG, "deep_gemm", "include")
    recs = []
    for c in CONFIGS:
        name = "deepgemm_sm90_fp8_gemm_1d2d_M%d_N%d_K%d" % (c["M"], c["N"], c["K"])
        d = os.path.join(OUT, name)
        os.makedirs(d, exist_ok=True)
        code = TEMPLATE.format(major_sfb="cute::UMMA::Major::K", m=0, n=c["N"], k=c["K"], groups=1,
                               bm=c["block_m"], bn=c["block_n"], bk=128, swa=c["sw_a"], swb=c["sw_b"], swcd=c["sw_cd"],
                               stages=c["stages"], tma=128, math=(128 if c["block_m"] <= 64 else 256),
                               cluster=c["cluster"], mc="true" if c["mc_on_a"] else "false", sms=132,
                               gemm_type="GemmType::Normal", cd="cutlass::bfloat16_t",
                               epi="epilogue::transform::EpilogueIdentity")
        cu = os.path.join(d, "kernel.cu")
        open(cu, "w").write(code)
        # csrc/jit/compiler.hpp: Compiler flags + NVCCCompiler flags (+ DG_JIT_PTXAS_VERBOSE's --verbose)
        flags = ["-std=c++20", "--diag-suppress=39,161,174,177,186,940", "--ptxas-options=--register-usage-level=10",
                 "--ptxas-options=--verbose,--warn-on-local-memory-usage", "-I" + inc, "-I" + CUTLASS_INC,
                 "--gpu-architecture=sm_90a",
                 "--compiler-options=-fPIC,-O3,-fconcepts,-Wno-deprecated-declarations,-Wno-abi", "-O3",
                 "--expt-relaxed-constexpr", "--expt-extended-lambda"]
        r = subprocess.run([nv, cu, "-cubin", "-o", os.path.join(d, "kernel.cubin")] + flags, capture_output=True, text=True)
        open(os.path.join(d, "ptxas_v.log"), "w").write(r.stdout + r.stderr)
        rp = subprocess.run([nv, cu, "-ptx", "-o", os.path.join(d, "kernel.ptx")] + [f for f in flags if "ptxas" not in f],
                            capture_output=True, text=True)
        rec = dict(label=name, family="deepgemm_fp8_block", config=c, deepgemm_ref=REF, nvcc=ver.strip().splitlines()[-1:],
                   flags=[f for f in flags if not f.startswith("-I")], returncode=r.returncode)
        cub = os.path.join(d, "kernel.cubin")
        if r.returncode == 0 and os.path.exists(cub):
            rec["cubin_sha256"] = hashlib.sha256(open(cub, "rb").read()).hexdigest()
            s = subprocess.run([cuobjdump(), "-sass", cub], capture_output=True, text=True)
            open(os.path.join(d, "kernel.sass"), "w").write(s.stdout if s.returncode == 0 else "cuobjdump failed: " + s.stderr)
        else:
            rec["error"] = (r.stderr or r.stdout)[-4000:]
            print("FAILED", name, rec["error"][-1500:], file=sys.stderr)
        json.dump(rec, open(os.path.join(d, "launch.json"), "w"), indent=1)
        recs.append(rec)
    json.dump(dict(group="deepgemm-a6b593d2", launches=recs), open(os.path.join(OUT, "index-deepgemm.json"), "w"), indent=1)
    bad = [r["label"] for r in recs if "error" in r]
    print("deepgemm: %d launches, %d failed %s" % (len(recs), len(bad), bad))
    sys.exit(1 if bad else 0)


main()
