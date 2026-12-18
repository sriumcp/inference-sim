"""Vectorised numpy port of the CUDA occupancy calculator for sm_90 (H100 / H200).

Source reproduced (logic only, re-expressed; no code copied verbatim):
  HDR = cuda_occupancy.h shipped in the NVIDIA wheel
        nvidia-cuda-runtime-cu12==12.9.79 (manylinux2014_x86_64),
        wheel sha256 25bba2dfb01d48a9b59ca474a1ac43c6ebf7011f1b0b8cc44f54eb6ac48a96c3,
        header path nvidia/cuda_runtime/include/cuda_occupancy.h,
        header sha256 ab4894501e14145facc8e3edbc66c6ba68b4197d4d6145d3708cd96285c04590,
        header declares __CUDA_OCC_MAJOR__ 12 / __CUDA_OCC_MINOR__ 1 (HDR:584-585).
  The header is NVIDIA-licensed ("Licensed Deliverables", HDR:1-50); this file
  cites line numbers and re-implements the arithmetic, it does not redistribute it.

Scope: cudaOccMaxActiveBlocksPerMultiprocessor (HDR:1618-1777) for computeMajor 9.
What the header does NOT model (so neither does this port): thread-block-cluster
co-scheduling (cudaOccupancyMaxActiveClusters is a driver/runtime query, not in
the header), and the register count the driver may add at load ("the register
count may change due to internal tools requirements", HDR struct comment ~l.404).

Usage: python3 occupancy.py   -> runs the self-checks.

Differential check: occupancy_difftest_harness.cpp compiles the real header on the
host (clang++ -std=c++14 -I <wheel>/nvidia/cuda_runtime/include) and
occupancy_difftest.py feeds 200,000 random sm_90 launches (block size 1..1099,
regs 0..259, static/dynamic smem, carveouts, opt-in on/off, maxDynamicSharedSizeBytes,
0..4 barriers) to both: 0 mismatches in activeBlocksPerMultiprocessor (seed 0).
"""
from __future__ import annotations

import numpy as np

KB = 1024
INT_MAX = np.iinfo(np.int32).max

# --------------------------------------------------------------------------
# sm_90 device properties (cudaOccDeviceProp fields, HDR:302-318).
# Values and their sources:
SM90 = dict(
    compute_major=9,
    compute_minor=0,
    max_threads_per_block=1024,          # CUDA Prog. Guide 5.1 Table 33 (9.0)
    max_threads_per_sm=2048,             # Table 33: 2048 threads / 64 warps per SM
    warp_size=32,                        # Table 33
    regs_per_block=64 * 1024,            # Table 34: 64 K regs per thread block
    regs_per_sm=64 * 1024,               # Table 34: 64 K regs per SM
    smem_per_block=48 * KB,              # Prog. Guide Table 39 "without opt-in (48 KB)"
    smem_per_sm=228 * KB,                # Table 34: 228 KB; Hopper Tuning Guide 1.4.1.1
    smem_per_block_optin=227 * KB,       # Table 34: 227 KB; Hopper Tuning Guide 1.4.1.1
    reserved_smem_per_block=1 * KB,      # Hopper Tuning Guide 1.4.2.4 "CUDA reserves 1 KB ... per thread block"
)

# Architectural constants the header hard-codes for computeMajor 9:
SMEM_ALLOC_GRANULARITY = 128   # HDR:613-637 (case 9 -> 128 bytes)
REG_ALLOC_MAX_PER_THREAD = 256 # HDR:642-666 (case 9 -> 256; docs say usable max is 255, Table 34)
REG_ALLOC_GRANULARITY = 256    # HDR:671-693 (case 9 -> 256 regs per warp)
SUB_PARTITIONS = 4             # HDR:698-722 (case 9 -> 4)
MAX_BLOCKS_PER_SM = 32         # HDR:728-779 (case 9 -> 32); Table 33 "32"
BARRIERS_PER_BLOCK_SLOT = 2    # HDR:1584-1585 (case 9: numBarriersAvailable = ctaLimitBlocks * 2)
# sm_90 shared-memory capacities (carveouts), HDR:886-1005 (case 9);
# Prog. Guide Table 35 "9.0 | 256 | 0, 8, 16, 32, 64, 100, 132, 164, 196, 228".
SM90_CARVEOUTS_KB = (0, 8, 16, 32, 64, 100, 132, 164, 196, 228)

# Limiting-factor bits (HDR cudaOccLimitingFactor enum)
OCC_LIMIT_WARPS, OCC_LIMIT_REGISTERS, OCC_LIMIT_SHARED_MEMORY, OCC_LIMIT_BLOCKS, OCC_LIMIT_BARRIERS = 1, 2, 4, 8, 16

# Carveout / cache-config enums (HDR cudaOccCarveoutConfig, cudaOccCacheConfig)
CARVEOUT_DEFAULT, CARVEOUT_MAX_L1, CARVEOUT_HALF, CARVEOUT_MAX_SHARED = -1, 0, 50, 100
CACHE_PREFER_NONE, CACHE_PREFER_SHARED, CACHE_PREFER_L1, CACHE_PREFER_EQUAL = 0, 1, 2, 3


def _div_round_up(x, y):          # HDR:596-599 __occDivideRoundUp
    return (x + (y - 1)) // y


def _round_up(x, y):              # HDR:601-604 __occRoundUp
    return y * _div_round_up(x, y)


def align_up_smem(size_bytes, carveouts_kb=SM90_CARVEOUTS_KB):
    """cudaOccAlignUpShmemSizeVoltaPlus (HDR:784-1005), case 9 at HDR:886-1005.

    Returns (aligned_bytes, ok). size==0 -> 0; otherwise the smallest supported
    capacity >= size; above the largest capacity the header returns
    CUDA_OCC_ERROR_INVALID_INPUT (ok=False here).
    """
    size = np.asarray(size_bytes, dtype=np.int64)
    caps = np.asarray(carveouts_kb, dtype=np.int64) * KB
    idx = np.searchsorted(caps, size, side="left")          # first cap >= size
    ok = idx < len(caps)
    out = np.where(ok, caps[np.minimum(idx, len(caps) - 1)], -1)
    return np.where(size == 0, 0, out), ok | (size == 0)


def smem_preference(carveout=CARVEOUT_DEFAULT, cache_config=CACHE_PREFER_NONE,
                    props=SM90, carveouts_kb=SM90_CARVEOUTS_KB):
    """cudaOccSMemPreferenceVoltaPlus (HDR:1010-1051)."""
    carveout = np.asarray(carveout, dtype=np.int64)
    cache_config = np.asarray(cache_config, dtype=np.int64)
    if np.any((carveout < CARVEOUT_DEFAULT) | (carveout > CARVEOUT_MAX_SHARED)):
        raise ValueError("carveout must be -1 or 0..100 (HDR:1020-1022)")
    # Map legacy cacheConfig when carveout is default (HDR:1024-1040)
    mapped = np.select(
        [cache_config == CACHE_PREFER_L1, cache_config == CACHE_PREFER_SHARED,
         cache_config == CACHE_PREFER_EQUAL],
        [CARVEOUT_MAX_L1, CARVEOUT_MAX_SHARED, CARVEOUT_HALF], CARVEOUT_DEFAULT)
    eff = np.where(carveout == CARVEOUT_DEFAULT, mapped, carveout)
    smem_sm = props["smem_per_sm"]
    pref = np.where(eff == CARVEOUT_DEFAULT, smem_sm, (eff * smem_sm) // 100)  # HDR:1041-1046
    aligned, _ = align_up_smem(pref, carveouts_kb)                             # HDR:1048
    return aligned


def max_active_blocks_per_sm(block_size, regs_per_thread, static_smem=0, dynamic_smem=0,
                             carveout=CARVEOUT_DEFAULT, cache_config=CACHE_PREFER_NONE,
                             shmem_optin=True, max_dynamic_smem=None,
                             num_block_barriers=1, props=SM90,
                             carveouts_kb=SM90_CARVEOUTS_KB):
    """Vectorised cudaOccMaxActiveBlocksPerMultiprocessor for sm_90 (HDR:1618-1777).

    All arguments broadcast against each other (numpy arrays or scalars).

    block_size         threads per CTA
    regs_per_thread    cudaFuncAttributes.numRegs
    static_smem        cudaFuncAttributes.sharedSizeBytes
    dynamic_smem       dynamic shared memory requested at launch
    carveout           cudaFuncAttributePreferredSharedMemoryCarveout (-1 = default, 0..100 %)
    shmem_optin        cudaOccFuncAttributes.shmemLimitConfig == FUNC_SHMEM_LIMIT_OPTIN.
                       The header's converting constructor from cudaFuncAttributes sets
                       OPTIN (HDR:475); the C default is DEFAULT.
    max_dynamic_smem   cudaFuncAttributeMaxDynamicSharedMemorySize. None -> assume the
                       caller raised it to exactly dynamic_smem (usual practice for
                       >48 KB kernels). Real default without cudaFuncSetAttribute is
                       48 KB - static_smem.
    num_block_barriers HDR:477 converting constructor default is 1.

    Returns dict of int arrays: blocks, limit_warps, limit_regs, limit_smem,
    limit_blocks, limit_barriers, regs_alloc_per_block, smem_alloc_per_block,
    limiting_factors (bit field), occupancy (active warps / max warps).
    """
    bs, regs, s_static, s_dyn, carve, cache, optin, nbar = np.broadcast_arrays(
        *(np.asarray(a, dtype=np.int64) for a in
          (block_size, regs_per_thread, static_smem, dynamic_smem, carveout,
           cache_config, shmem_optin, num_block_barriers)))
    if np.any(bs <= 0):
        raise ValueError("blockSize must be > 0 (HDR:1636-1638)")
    if np.any(regs < 0):
        raise ValueError("numRegs must be >= 0 (HDR:1216-1219)")
    max_dyn = s_dyn if max_dynamic_smem is None else np.broadcast_to(
        np.asarray(max_dynamic_smem, dtype=np.int64), bs.shape)

    W = props["warp_size"]
    warps_per_cta = _div_round_up(bs, W)                                 # HDR:1307, 1480

    # ---- registers (cudaOccMaxBlocksPerSMRegsLimit, HDR:1437-1555; GC off on sm_90, HDR:1170-1184)
    regs_alloc_per_warp = _round_up(regs * W, REG_ALLOC_GRANULARITY)     # HDR:1486-1487
    regs_alloc_per_cta = regs_alloc_per_warp * warps_per_cta              # HDR:1488
    regs_assumed_per_cta = regs_alloc_per_warp * _round_up(warps_per_cta, SUB_PARTITIONS)  # HDR:1496
    reg_fail = ((props["regs_per_block"] < regs_assumed_per_cta)          # HDR:1498-1500
                | (props["regs_per_block"] < regs_alloc_per_cta)
                | (regs > REG_ALLOC_MAX_PER_THREAD))
    regs_per_subpart = props["regs_per_sm"] // SUB_PARTITIONS             # HDR:1509
    safe_rapw = np.maximum(regs_alloc_per_warp, 1)
    warps_per_subpart = regs_per_subpart // safe_rapw                     # HDR:1510
    lim_regs = (warps_per_subpart * SUB_PARTITIONS) // warps_per_cta      # HDR:1540-1541
    lim_regs = np.where(regs_alloc_per_warp > 0, lim_regs, INT_MAX)       # HDR:1544-1546
    lim_regs = np.where(reg_fail, 0, lim_regs)

    # ---- warps (cudaOccMaxBlocksPerSMWarpsLimit, HDR:1284-1330; GC off)
    max_warps_sm = props["max_threads_per_sm"] // W
    lim_warps = np.where(bs > props["max_threads_per_block"], 0,          # HDR:1297-1299
                         max_warps_sm // warps_per_cta)                   # HDR:1323

    # ---- blocks (cudaOccMaxBlocksPerMultiprocessor, HDR:728-779)
    lim_blocks = np.full(bs.shape, MAX_BLOCKS_PER_SM, dtype=np.int64)

    # ---- shared memory (cudaOccMaxBlocksPerSMSmemLimit, HDR:1334-1435)
    user_pref = smem_preference(carve, cache, props, carveouts_kb)        # HDR:1359-1363
    static_total = s_static + props["reserved_smem_per_block"]            # HDR:1370
    smem_alloc = _round_up(static_total + s_dyn, SMEM_ALLOC_GRANULARITY)  # HDR:1371-1372
    max_usage = static_total + max_dyn                                    # HDR:1374
    dyn_exceeded = (optin != 0) & (s_dyn > max_dyn)                       # HDR:1382-1385
    # cudaOccSMemPerBlock (HDR:1125-1165): DEFAULT -> sharedMemPerBlock;
    # OPTIN -> optin limit iff the function's max usage exceeds sharedMemPerBlock;
    # then + reservedSharedMemPerBlock for computeMajor >= 8 (HDR:1160-1162).
    per_block_limit = np.where((optin != 0) & (max_usage > props["smem_per_block"]),
                               props["smem_per_block_optin"], props["smem_per_block"])
    per_block_limit = per_block_limit + props["reserved_smem_per_block"]
    total_exceeded = smem_alloc > per_block_limit                         # HDR:1392-1394
    aligned_alloc, _ = align_up_smem(smem_alloc, carveouts_kb)            # HDR:1411-1415 (Volta+ path)
    smem_sm = np.where(user_pref >= smem_alloc, user_pref, aligned_alloc) # HDR:1403-1416
    lim_smem = np.where(smem_alloc > 0, smem_sm // np.maximum(smem_alloc, 1), INT_MAX)  # HDR:1422-1427
    lim_smem = np.where(dyn_exceeded | total_exceeded, 0, lim_smem)       # HDR:1396-1398

    # ---- overall (HDR:1721)
    blocks = np.minimum(lim_regs, np.minimum(lim_smem, np.minimum(lim_warps, lim_blocks)))
    factors = (np.where(blocks == lim_warps, OCC_LIMIT_WARPS, 0)          # HDR:1725-1737
               | np.where(blocks == lim_regs, OCC_LIMIT_REGISTERS, 0)
               | np.where(blocks == lim_smem, OCC_LIMIT_SHARED_MEMORY, 0)
               | np.where(blocks == lim_blocks, OCC_LIMIT_BLOCKS, 0))
    # ---- barriers, computeMajor >= 9 only (HDR:1559-1612, 1740-1759)
    bars_avail = lim_blocks * BARRIERS_PER_BLOCK_SLOT                     # HDR:1584-1585
    lim_bars = np.where(nbar > 0, bars_avail // np.maximum(nbar, 1), INT_MAX)  # HDR:1605-1607
    blocks_b = np.where(nbar > 0, np.minimum(lim_bars, blocks), blocks)   # HDR:1750
    factors = factors | np.where((nbar > 0) & (blocks_b == lim_bars), OCC_LIMIT_BARRIERS, 0)
    blocks = blocks_b

    return dict(blocks=blocks, limit_warps=lim_warps, limit_regs=lim_regs,
                limit_smem=lim_smem, limit_blocks=lim_blocks, limit_barriers=lim_bars,
                regs_alloc_per_block=regs_alloc_per_cta, smem_alloc_per_block=smem_alloc,
                limiting_factors=factors,
                occupancy=blocks * warps_per_cta / max_warps_sm)


# --------------------------------------------------------------------------
def _self_check():
    ok = True

    def check(name, got, want):
        nonlocal ok
        good = np.array_equal(np.asarray(got), np.asarray(want))
        ok &= good
        print(f"[{'PASS' if good else 'FAIL'}] {name}: got {np.asarray(got).tolist()} want {np.asarray(want).tolist()}")

    # (1) CUDA C++ Best Practices Guide 11.1.1 "Calculating Occupancy"
    # (https://docs.nvidia.com/cuda/cuda-c-best-practices-guide/index.html#calculating-occupancy):
    # "on a device of compute capability 7.0, a kernel with 128-thread blocks using 37 registers
    #  per thread results in an occupancy of 75% with 12 active 128-thread blocks ..., whereas a
    #  kernel with 320-thread blocks using the same 37 registers per thread results in an
    #  occupancy of 63% because only four 320-thread blocks can reside".
    # The example is for cc 7.0, but every input to the register/warp path is identical for
    # cc 9.0: reg granularity 256 (HDR:671-693, cases 7 and 9), 4 sub-partitions
    # (HDR:698-722), alloc max 256 (HDR:642-666), 64 K regs and 64 warps/SM (BPG text; Table 33/34).
    r = max_active_blocks_per_sm([128, 320], 37)
    check("BPG 37-reg example: blocks", r["blocks"], [12, 4])
    check("BPG 37-reg example: occupancy % (75, 62.5~'63')",
          np.round(r["occupancy"] * 100, 1), [75.0, 62.5])
    check("BPG 37-reg example: limiter is registers", r["limiting_factors"] & OCC_LIMIT_REGISTERS,
          [OCC_LIMIT_REGISTERS, OCC_LIMIT_REGISTERS])

    # (2) CUDA Programming Guide 3.2.6 "Configuring L1/Shared Memory Balance":
    # "for devices of compute capability 12.0, which have a maximum shared memory capacity of
    #  100KB, setting the carveout to 50% will result in 64KB of shared memory" (capacities
    #  0, 8, 16, 32, 64, 100). Same next-larger-capacity rule (HDR:1045-1048) with cc 12 table.
    cc12 = dict(SM90, smem_per_sm=100 * KB)
    check("PG 3.2.6 cc12.0 carveout 50% -> 64 KB",
          smem_preference(50, props=cc12, carveouts_kb=(0, 8, 16, 32, 64, 100)), 64 * KB)
    # sm_90 analogue (derived, same rule): 50% of 228 KB = 114 KB -> 132 KB.
    check("sm_90 carveout 50% -> 132 KB", smem_preference(50), 132 * KB)
    check("sm_90 carveout default -> 228 KB", smem_preference(-1), 228 * KB)

    # (3) Hopper Tuning Guide 1.4.1.1: max smem per thread block 227 KB (opt-in);
    # 1.4.2.4: CUDA reserves 1 KB per block, SM capacity 228 KB.
    r = max_active_blocks_per_sm(128, 32, dynamic_smem=[227 * KB, 227 * KB + 1, 113 * KB, 48 * KB])
    check("227 KB fits once; 227 KB+1 fails; 113 KB x2 (2*114=228); 48 KB -> 4 (4*49=196)",
          r["blocks"], [1, 0, 2, 4])
    r = max_active_blocks_per_sm(128, 32, dynamic_smem=49 * KB, shmem_optin=False)
    check("no opt-in: 49 KB dynamic exceeds 48 KB(+1 KB reserved) default", r["blocks"], 0)

    # (4) Table 33 limits: 32 blocks/SM, 64 warps/SM, 1024 threads/block.
    r = max_active_blocks_per_sm([32, 64, 1024, 1025], 16)
    check("blocks/warps limits: 32-thr->32, 64-thr->32, 1024-thr->2, 1025-thr->0",
          r["blocks"], [32, 32, 2, 0])

    # (5) Register edge: 255 regs (Table 34 max) x 256 threads: 255*32=8160 -> 8192/warp,
    # 16384/8192 = 2 warps per sub-partition -> 8 warps/SM -> 1 CTA of 8 warps.
    r = max_active_blocks_per_sm([256, 288], 255)
    check("255 regs: 256 thr -> 1 CTA, 288 thr (9 warps) -> 0", r["blocks"], [1, 0])
    return ok


if __name__ == "__main__":
    import sys
    sys.exit(0 if _self_check() else 1)
