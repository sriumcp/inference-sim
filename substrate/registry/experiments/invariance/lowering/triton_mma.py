"""Which tensor-core instruction a Triton tl.dot uses on sm_90 (Hopper).

Rule from triton-lang/triton @ release/3.7 (f797708c0):
  lib/Dialect/TritonGPU/Transforms/AccelerateMatmul.cpp:34-60 getMMAVersionSafe: sm_90 tries
    MMAv3 (wgmma) first, else MMAv2 (warp-level mma.sync).
  lib/Analysis/Utility.cpp:925-951 supportMMA(op, 3): MMAv3 requires
    - the dot is rank 2 (a 3-D batched dot falls back to MMAv2),
    - num_warps % 4 == 0,
    - result tile per CTA: M % 64 == 0 and N % 16 == 0,
    - K >= 256 / bitwidth(A) (bf16/fp16: 16, fp8: 32),
    - A dtype in {fp8 e4m3/e5m2, int8, fp16, bf16, fp32},
    - for fp8 with an fp32 accumulator, max_num_imprecise_acc >= 32 (sm_90 default for fp8
      is 2**30, so this only fails if a kernel sets it low).
Callers must check the rule at the Triton version their collection pins (torch pin); it is the
same code path in Triton 3.3-3.7 as far as checked; differences, if found, go in the caller's
LOWER_*.md with a citation.
"""
from __future__ import annotations

import numpy as np


def mma_version(block_m, block_n, block_k, num_warps, bits=16, rank=2, max_num_imprecise_acc=2 ** 30,
                is_fp8=False):
    """Vectorised: returns 3 (wgmma) or 2 (mma.sync) per element."""
    block_m, block_n, block_k, num_warps = (np.asarray(x) for x in (block_m, block_n, block_k, num_warps))
    ok = (rank == 2) & (num_warps % 4 == 0) & (block_m % 64 == 0) & (block_n % 16 == 0)
    ok = ok & (block_k >= 256 // bits)
    if is_fp8:
        ok = ok & (max_num_imprecise_acc >= 32)
    return np.where(ok, 3, 2)
