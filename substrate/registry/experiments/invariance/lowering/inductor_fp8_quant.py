"""Lowering of vLLM's per-token dynamic FP8 activation quant (QuantFP8, PER_TOKEN, dynamic)
that precedes CutlassFP8ScaledMMLinearKernel, on H200 (sm_90, 132 SMs). Source analysis only.

Every rule cites ``repo@tag:path:line``. Repositories / commits read:
  V   = github.com/vllm-project/vllm        v0.24.0=ee0da84ab9 v0.25.0=702f4814fe
                                             v0.30.0=ced6857afa v0.31.0=db9527a468
  T   = github.com/pytorch/pytorch           v2.11.0=70d99e998b v2.13.0=cf30153c4c
  A   = AISimulate collector (python/aisimulate/collector/...) at the collection commits
        (audit/audit_dense.json): aic@d5bad971c (0.24.0), aisim@cbaf51b64f (0.25.0, runtime vllm@dd10e03f95),
        aisim@ee219cc60e (0.30.0, pr/228), aisim@bf65f5b0e (0.31.0; hash-verified stand-in for 572c7ba30e).
        CG line numbers below are at bf65f5b0e (= the 0.31.0 collector); at cbaf51b64f / ee219cc60e the
        same code is CG:254-263 / 253-262.
Path abbreviations:
  CO  = vllm/model_executor/custom_op.py         QF = vllm/model_executor/layers/quantization/input_quant_fp8.py
  VC  = vllm/config/vllm.py                      SK = vllm/model_executor/kernels/linear/scaled_mm/ScaledMMLinearKernel.py
  CH  = torch/_inductor/choices.py               IR = torch/_inductor/ir.py
  TH  = torch/_inductor/runtime/triton_heuristics.py   IC = torch/_inductor/config.py
  LW  = torch/_inductor/lowering.py              SD = torch/_inductor/codegen/simd.py
  EF  = torch/_dynamo/eval_frame.py              CG = A:collector/vllm/collect_gemm.py

=== 1. Torch pin per vLLM tag ======================================================
  V@v0.24.0, v0.25.0: pyproject.toml:10 "torch == 2.11.0"; CMakeLists.txt:71 TORCH_SUPPORTED_VERSION_CUDA "2.11.0"
  V@v0.30.0, v0.31.0: pyproject.toml:10 "torch == 2.13.0"; CMakeLists.txt:71 "2.13.0"

=== 2. Which path the AISimulate collector exercises (decisive) =====================
  CG:342-349  run_gemm enters set_current_vllm_config(VllmConfig()) -- a DEFAULT VllmConfig, no
              CompilationConfig override (collect_gemm never calls create_vllm_config /
              enable_engine_fused_ops, grep CG) -- and CG:353-354 builds the RowParallelLinear layers
              (and hence their QuantFP8) INSIDE that context.
  VC defaults: optimization_level = O2 (V@v0.24.0 VC:364, v0.25.0:361, v0.30.0:440, v0.31.0:442) ->
              mode = VLLM_COMPILE (v0.24.0 VC:1136-1137, v0.25.0:1170-1171, v0.30.0:1596-1597,
              v0.31.0:1776-1777); backend "" -> current_platform.get_compile_backend() = "inductor"
              (V@v0.31.0 vllm/config/compilation.py:1063-1064, platforms/interface.py:170,252-254;
              cuda.py does not override it); custom_ops gets "none" (v0.24.0 VC:1153, v0.25.0:1187,
              v0.30.0:1613, v0.31.0:1788-1795). +quant_fp8 is only added for BLOCK weights
              (v0.31.0 VC:1764-1771, 2314-2321) and VllmConfig().quant_config is None -> not added.
  => QuantFP8.enabled() is False (V@v0.31.0 CO:268-307), so CustomOp.dispatch_forward returns
     maybe_compile(forward_native, enable=compile_native) (v0.31.0 CO:172-192; v0.24/25/30 CO:174-194),
     and QuantFP8 passes compile_native=True (QF:45-60 @v0.31.0, QF:46-61 earlier tags).
     maybe_compile (v0.31.0 CO:207-266; earlier CO:209-269): mode != NONE and backend != "eager", so
     forward_native is wrapped in torch.compile(fn, dynamic=True, backend="inductor",
     options={"graph_partition": False}) (quant_fp8 registers no dynamic_arg_dims -> the
     dynamic=True branch, CO:260-266).
  SK:115-119 creates the QuantFP8 in FP8ScaledMMLinearKernel.__init__; SK:161 calls it directly
     from apply_weights (not inside an opaque torch custom op). CG:388-390 calls op.forward(x)
     eagerly; CG:396-406 wraps it in a CUDA graph (Inductor's Triton launch is captured).
  => The collector runs path 'inductor_looped' (an Inductor Triton kernel of forward_native compiled
     standalone with DYNAMIC shapes), NOT the CUDA custom op scaled_fp8_quant and NOT eager torch ops.
     It is NOT fused with any preceding op: the compiled region is forward_native alone, and vLLM's
     fuse_norm_quant pass (V@v0.31.0 VC:156-163, 280-326) only runs in VllmBackend on a model graph,
     which the bare-layer collector never builds.
  Conditions that would change it: TORCH_COMPILE_DISABLE=1 -> mode NONE (V@v0.31.0 VC:1714-1719)
     -> 'eager_torch_ops'; compilation_config.custom_ops containing '+quant_fp8' or 'all' ->
     'cuda_custom_op'.

=== 3. What Inductor emits for the collector's dynamic-shape graph ==================
  dynamic=True => assume_static_by_default=False (T@v2.11.0 EF:659-661, v2.13.0 EF:708-710): M and K
  are symbols, except a size of 1 is specialised (0/1 specialisation; T@v2.13.0
  torch/fx/experimental/symbolic_shapes.py:3932 specialize_zero_one=True), so M==1 compiles a
  separate graph with static M=1 and symbolic K.
  Graph: aten.max.dim(abs(x)) -> only values used. Lowering: T@v2.11.0 LW:6856-6861 -> reduce_amax
  (reduction_type "max"); T@v2.13.0 LW:7644-7653 -> reduce_argmax_value (reduction_type
  "argmax_value") because index output is unused (LW:7617-7648). Unused argmax is never realised.
  Persistent? CH.should_use_persistent_reduction ends in statically_known_leq(rnumel=K, 1024 for
  INNER) (T@v2.11.0 CH:361-418, v2.13.0 CH:412-469). K is a free symbol (range [2, inf)) -> False ->
  ALWAYS a looped (non-persistent) reduction. Cooperative reductions off by default
  (T@v2.11.0 IC:1677-1679, v2.13.0 IC:1997-1999); multi_kernel=0 (IC:1689 / 2016).
  Splits (IR.num_splits, T@v2.11.0 IR:1291-1460, v2.13.0 IR:1387-1597) use HINTS of the symbols
  (symbolic_hint / optimization_hint), i.e. the sizes of the call that triggered compilation:
    v2.13.0: "argmax_value" is in arg_reduction_types -> should_split False (T@v2.13.0 IR:1430-1434) -> never split.
    v2.11.0: "max" -> should_split (IR:1305-1313); split factor CH.reduction_split_factor
             (CH:421-470): 1 unless M_hint < 2*132 and K_hint > 8192 (CH:449-452).
  ReductionHint: numel_hint==1 -> INNER; K_hint<=32 or M_hint >= 132*2*32 = 8448 -> DEFAULT
    (IR:1374-1377 / 1493-1496); else stride analysis -> INNER for row-major x (IR:1451 / 1590).
  Fusion: the out = clamp(x*recip(scale)).to(fp8) pointwise (numel M*K) fuses into the reduction
    (numel M, rnumel K) because numel1 == numel2*rnumel2 (T@v2.11.0 SD:1435-1459, v2.13.0 SD:2141-2163),
    and the scale epilogue (numel M) likewise -> ONE kernel when not split. In a looped reduction the
    pointwise runs in a second r-loop after the reduction loop (SD.generate_node_schedule,
    v2.11.0 SD:1470, v2.13.0 SD:2176) and re-loads x: the input is read TWICE (second pass may hit L2).
  Configs (INNER, no max-autotune: IC max_autotune env-only T@v2.11.0 IC:482 / v2.13.0 IC:514;
    coordinate_descent_tuning env-only IC:688 / 756; vLLM sets neither -- V env_override.py only sets
    TORCHINDUCTOR_COMPILE_THREADS=1 and TRITON_CACHE_AUTOTUNING (V@v0.31.0 vllm/env_override.py:168,176)):
    TH._reduction_configs returns [contiguous_config] only (T@v2.11.0 TH:3233-3234, v2.13.0 TH:4328-4329);
    the extra add_persistent_rblock config needs statically_known_leq(K, 32768) (T@v2.11.0
    torch/_inductor/codegen/triton.py:5537-5551, v2.13.0 :6285-6333) -> not added for symbolic K.
    contiguous_config = make_config(XBLOCK0 = 2 if np2(K_hint)<=2048 else 1, R0 = min(np2(K_hint), 2048))
      (T@v2.11.0 TH:3197-3201, MAX_R0_BLOCK=2048 TH:3079; v2.13.0 TH:4292-4296, MAX_R0_BLOCK=2048 on
      sm_90 TH:4175; register_intensive only if xs>=1024 and loads+reductions>=10, TH:3083/4176 -> no).
    triton_config_reduction (T@v2.11.0 TH:2545-2610, v2.13.0 TH:3477-3545): XBLOCK=min(XBLOCK0, np2(M_hint));
      num_warps = np2(clamp(R0//128, 2, 16)) (TH:2352-2361 / 3272-3289); num_stages=1. The two
      versions differ only cosmetically here (target computed after the XBLOCK clamp in both:
      v2.11.0 TH:2565-2573, v2.13.0 TH:3497-3503); identical numbers for this kernel.
    dynamic_scale_rblock (T@v2.13.0 TH:698-826, v2.11.0 TH:532-610) may add a half-R0 config at first
    launch if ptxas n_regs > 32 and the grid exceeds the register-limited residency
    (TH:780 / 604) -- then the two are benchmarked: RUNTIME-TUNED -> flagged, R0 reported as upper bound.
  Grid = ceil(M / XBLOCK) CTAs (1-D x grid), threads = 32*num_warps.

  HINT CAVEAT (undeterminable from source): with dynamic=True one graph serves all (M>=2, K); its
  split decision and XBLOCK/R0/num_warps come from the sizes of the FIRST call that compiled it in
  that worker process (collect.py workers process many cases, A:collector/collect.py:1534-1570), or
  from an Inductor cache hit. This module defaults to "compiled at the queried shape"
  (hint_M=M, hint_K=K) and returns hint_dependent=True; pass hint_M/hint_K to override.

=== 4. Reference paths (not exercised by the collector) =============================
  'cuda_custom_op': ops.scaled_fp8_quant -> dynamic_per_token_scaled_fp8_quant, grid=M,
     block=min(K,256), reads each row twice (V@v0.31.0 csrc/libtorch_stable/quantization/w8a8/fp8/
     common.cu:467-497; v0.24.0:383-413). Same as lowering/vllm_fp8_linear.py quant_pass('per_token_cuda').
  'eager_torch_ops': forward_native op by op (QF:184-231 @v0.31.0): abs, max.dim (values+int64
     indices), to(f32), div, clamp_min, x.to(f32), reciprocal, mul, clamp, to(fp8) = 10 ATen kernels;
     launch geometry is ATen's, not derived here (-1).
"""
from __future__ import annotations

import math

import numpy as np

NUM_SMS = 132
MAX_THREADS_PER_SM = 2048  # sm_90; used by CH.reduction_split_factor
TORCH_FOR_VLLM = {"0.24.0": "2.11.0", "0.25.0": "2.11.0", "0.30.0": "2.13.0", "0.31.0": "2.13.0"}


def _norm(v: str) -> str:
    v = str(v).lstrip("v")
    if v not in TORCH_FOR_VLLM:
        raise ValueError(f"unsupported vLLM version {v!r}; known: {sorted(TORCH_FOR_VLLM)}")
    return v


def _np2(n: int) -> int:
    n = int(n)
    return 1 if n <= 1 else 1 << (n - 1).bit_length()


def _cdiv(a, b):
    return -(-a // b)


def _divisors(n: int):
    out = []
    i = 1
    while i * i <= n:
        if n % i == 0:
            out.append(i)
            if i != n // i:
                out.append(n // i)
        i += 1
    return sorted(out)


def _split_factor_v211(rn: int, numel: int) -> int:
    """T@v2.11.0 CH:421-470 reduction_split_factor(inner_reduction=True), sm_90 values."""
    warp, num_threads = 32, 32 * 8
    min_dev = warp * NUM_SMS * MAX_THREADS_PER_SM
    max_dev = 512 * NUM_SMS * MAX_THREADS_PER_SM
    if numel >= 2 * NUM_SMS:  # CH:449
        return 1
    if rn <= 8192:  # CH:451
        return 1
    if rn * numel <= min_dev:
        split_size = warp
    elif rn * numel < max_dev:
        target_blocks = NUM_SMS * MAX_THREADS_PER_SM // (2 * num_threads)
        bpo = _cdiv(target_blocks, numel)
        tmp = _cdiv(rn, num_threads * bpo)
        closest = min(_divisors(rn), key=lambda d: abs(d - tmp))
        split_size = max(closest, warp) if abs(closest - tmp) < 30 else tmp
    else:
        closest = min(_divisors(rn), key=lambda d: abs(d - 512))
        split_size = closest if abs(closest - 512) < 50 else 512
    return _cdiv(rn, split_size * num_threads)


def _inner_contig_config(xs: int, rp: int, torch_v: str):
    """INNER looped-reduction config: TH._reduction_configs contiguous_config ->
    triton_config_reduction (citations in module docstring §3). xs/rp = np2 size hints."""
    x0 = 2 if rp <= 2048 else 1
    r = min(rp, 2048)
    del torch_v  # same rule in both: T@v2.11.0 TH:2565-2573, T@v2.13.0 TH:3497-3503
    x = min(x0, xs)
    target = x * r
    if xs * rp < target:
        target //= 8
    while x < xs and x * r < target:
        x *= 2
    rr = r
    while rr < rp and x * rr < target:
        rr *= 2
    max_w = 16 if r <= 8192 else 32
    nw = _np2(min(max(r // 128, 2), max_w))  # num_warps from the r argument (INNER), _num_warps clamp
    while x * rr > target and rr > 1:
        rr //= 2
    return x, rr, nw


def _one(M, K, v, mode, hint_M, hint_K):
    tv = TORCH_FOR_VLLM[v]
    res = dict(path="", kernels_launched=-1, grid_ctas=-1, threads_per_cta=-1, xblock=-1,
               r0_block=-1, num_warps=-1, num_stages=-1, split=1, bytes_read=-1,
               bytes_written=M * K + 4 * M, reads_input_twice=False, reduction_hint="",
               hint_dependent=False, config_runtime_tuned=False, r0_block_may_halve=False,
               aux_kernels="", torch_version=tv)
    if mode == "cuda_custom_op":
        res.update(path="cuda_custom_op", kernels_launched=1, grid_ctas=M, threads_per_cta=min(K, 256),
                   bytes_read=2 * M * K * 2, reads_input_twice=True)
        return res
    if mode == "eager_torch_ops":
        # 10 ATen kernels; bytes per op as listed in the docstring §4 (issued = buffer sizes).
        rd = 2 * M * K + 2 * M * K + 2 * M + 4 * M + 4 * M + 2 * M * K + 4 * M + (4 * M * K + 4 * M) + 4 * M * K + 4 * M * K
        wr = 2 * M * K + (2 * M + 8 * M) + 4 * M + 4 * M + 4 * M + 4 * M * K + 4 * M + 4 * M * K + 4 * M * K + M * K
        res.update(path="eager_torch_ops", kernels_launched=10, bytes_read=rd, bytes_written=wr,
                   reads_input_twice=True, config_runtime_tuned=True)
        return res
    if mode != "collector":
        raise ValueError(mode)

    # --- collector: torch.compile(forward_native, dynamic=True) --------------------------------
    hM = 1 if M == 1 else (hint_M if hint_M is not None else M)  # M==1 is a specialised graph
    hK = hint_K if hint_K is not None else K
    res["hint_dependent"] = True
    res["path"] = "inductor_looped"  # never persistent: K is symbolic (docstring §3)
    if hM == 1:
        hint = "INNER"
    elif hK <= 32 or hM >= NUM_SMS * 2 * 32:
        hint = "DEFAULT"
    else:
        hint = "INNER"
    split = 1
    if tv == "2.11.0" and hint == "INNER":
        split = _split_factor_v211(hK, hM)
    res["reduction_hint"] = hint
    res["split"] = split

    if split == 1:
        res["kernels_launched"] = 1
        res["reads_input_twice"] = True
        res["bytes_read"] = 2 * (M * K * 2)
        res["num_stages"] = 1
        if hint == "DEFAULT":
            # May be upgraded to INNER by coalescing tiling scores (T torch/_inductor/codegen/simd_kernel_features.py:169-185);
            # otherwise TH._reduction_configs returns 6 configs benchmarked at first launch.
            res["config_runtime_tuned"] = True
            return res
        xs, rp = _np2(hM), _np2(hK)
        x, r0, nw = _inner_contig_config(xs, rp, tv)
        res.update(xblock=x, r0_block=r0, num_warps=nw, threads_per_cta=32 * nw, grid_ctas=_cdiv(M, x))
        res["r0_block_may_halve"] = bool(_cdiv(xs, x) > NUM_SMS and x * r0 > 64)
        res["config_runtime_tuned"] = res["r0_block_may_halve"]
        return res

    # --- torch 2.11 split reduction (M_hint < 264, K_hint > 8192): 3 kernels ---------------------
    # IR.create_multilayer: stage1 ranges (M, S) reduce ceil(K/S) (bf16 partials);
    # stage2 ranges M reduce S (static S -> persistent, fused scale epilogue);
    # stage3 pointwise out (numel M*K) reads x again + scale.
    S = split
    blk = _cdiv(hK, S)
    xs1, rp1 = _np2(hM * S), _np2(blk)
    x, r0, nw = _inner_contig_config(xs1, rp1, tv)
    res.update(kernels_launched=3, reads_input_twice=True, num_stages=1, xblock=x, r0_block=r0,
               num_warps=nw, threads_per_cta=32 * nw, grid_ctas=_cdiv(M * S, x))
    res["r0_block_may_halve"] = bool(_cdiv(xs1, x) > NUM_SMS and x * r0 > 64)
    res["bytes_read"] = (M * K * 2) + (M * S * 2) + (M * K * 2 + 4 * M)
    res["bytes_written"] = (M * S * 2) + 4 * M + M * K
    # stage2: TH._persistent_reduction_configs with rnumel=S<256 keeps all XBLOCK in {1,8,32,128}
    # passing the 4096 cap; the INNER filter needs rnumel >= 256 (T@v2.11.0 TH:3608-3621, 3653)
    # -> several configs, autotuned at first launch.
    # stage3: TH.pointwise 1-D with autotune_pointwise=True (IC:1606) -> 2 configs
    # (T@v2.11.0 TH:2873-2879) -> autotuned at first launch.
    bs = max(256, min(_np2(hM) * _np2(hK) // 128, 1024))
    res["aux_kernels"] = (f"stage2 persistent reduce over S={S} (grid/threads runtime-tuned); "
                          f"stage3 pointwise M*K, XBLOCK in {{{bs},{bs // 2}}} runtime-tuned")
    res["config_runtime_tuned"] = True
    res["hint_dependent"] = True
    if blk > 8192 and hM * S < 2 * NUM_SMS:
        res["aux_kernels"] += "; stage1 may split again (ceil(K/S) > 8192) -- not modelled"
    return res


_INT_KEYS = ("kernels_launched", "grid_ctas", "threads_per_cta", "xblock", "r0_block", "num_warps",
             "num_stages", "split", "bytes_read", "bytes_written")
_BOOL_KEYS = ("reads_input_twice", "hint_dependent", "config_runtime_tuned", "r0_block_may_halve")
_STR_KEYS = ("path", "reduction_hint", "aux_kernels", "torch_version")


def quant_launch(M, K, vllm_version, mode="collector", hint_M=None, hint_K=None):
    """Per-token dynamic FP8 activation quant before CutlassFP8ScaledMMLinearKernel, H200.

    M, K: array-likes (broadcast). vllm_version: '0.24.0' | '0.25.0' | '0.30.0' | '0.31.0'.
    mode: 'collector' (default; what AISimulate collect_gemm.py actually runs: Inductor,
          dynamic shapes), 'cuda_custom_op', 'eager_torch_ops'.
    hint_M / hint_K: sizes at the call that compiled the dynamic graph (default: the query itself).
    -1 marks a value that is runtime-tuned / not derivable from source.
    bytes_read = bytes the kernel(s) issue to global memory (x counted twice when re-loaded).
    """
    v = _norm(vllm_version)
    M, K = np.broadcast_arrays(np.asarray(M, np.int64), np.asarray(K, np.int64))
    hM = None if hint_M is None else np.broadcast_to(np.asarray(hint_M, np.int64), M.shape)
    hK = None if hint_K is None else np.broadcast_to(np.asarray(hint_K, np.int64), M.shape)
    rows = [
        _one(int(m), int(k), v, mode,
             None if hM is None else int(hM[idx]), None if hK is None else int(hK[idx]))
        for idx, (m, k) in zip(np.ndindex(M.shape), zip(M.ravel(), K.ravel()))
    ]
    out = {}
    for key in _INT_KEYS:
        out[key] = np.array([r[key] for r in rows], np.int64).reshape(M.shape)
    for key in _BOOL_KEYS:
        out[key] = np.array([r[key] for r in rows], bool).reshape(M.shape)
    for key in _STR_KEYS:
        out[key] = np.array([r[key] for r in rows], object).reshape(M.shape)
    return out


# ===================================================================================================
# Round 2 (audit/audit_dense.json, CutlassFp8BlockScaledMMKernel vllm/0.25.0, 0.30.0, 0.31.0):
# the GROUP-128 activation quant of CutlassFp8BlockScaledMMKernel in the collector is ALSO Inductor.
#
# Path. The kernel builds self.quant_fp8 = QuantFP8(static=False, group 1x128,
#   num_token_padding=get_output_padding(), use_ue8m0=False, column_major_scales=True)
#   (vllm@dd10e03f95 / v0.30.0:vllm/model_executor/kernels/linear/scaled_mm/cutlass.py:279-285;
#   v0.31.0:280-286). '+quant_fp8' is added to custom_ops only when has_blocked_weights(), which
#   reads self.quant_config (vllm@dd10e03f95:vllm/config/vllm.py:1150-; v0.30.0:1576-;
#   v0.31.0:1756-1771); the collector's VllmConfig() has quant_config None
#   (aisim@cbaf51b64f:python/aisimulate/collector/vllm/collect_gemm.py:254,
#   aisim@ee219cc60e:...:253, aisim@bf65f5b0e:...:342), so custom_ops gets 'none' and
#   QuantFP8.enabled() is False (custom_op.py:272- at dd10e03f95/v0.30.0, :269-307 at v0.31.0):
#   forward_native -> _quantize_group_native runs under torch.compile(dynamic=True, inductor)
#   (custom_op.py maybe_compile :209-266 / v0.31.0 :207-263). vLLM 0.25.0 runtime = vllm@dd10e03f95
#   (v0.25.0rc3+1); input_quant_fp8.py:_quantize_group_native is identical at dd10e03f95 (:233-266),
#   v0.30.0 (:230-263) and v0.31.0 (:233-266).
# Graph (QF:_quantize_group_native): F.pad to G*128 when K % 128 != 0 (inlined into the masked load,
#   constant_pad_nd lowering); view (M, G, 128); abs().max(dim=-1, keepdim) -> fp32 scale; x/scale,
#   clamp, to fp8 (pointwise, numel M*G*128, fuses into the reduction: numel1 == numel2*rnumel2,
#   T SD:1435-1459 / 2141-2163); slice + view; then scales.transpose(-2,-1).contiguous()
#   .transpose(-1,-2) = a permuted CLONE of the (M, G) scales into column-major storage.
# Reduction: rnumel = 128 is a STATIC size (group_size is a Python int), numel = M*G symbolic.
#   Reduction hint (T@v2.11.0 IR:1374-1377, T@v2.13.0 IR:1493-1497): DEFAULT if numel_hint >=
#   num_sm*2*32 = 8448, else INNER (stride analysis, row-major x).
#   should_use_persistent_reduction (T@v2.11.0 CH:361-418, T@v2.13.0 CH:412-469): threshold 1024 for
#   INNER, 64 otherwise -> INNER: PERSISTENT (x loaded once, pointwise reuses the registers);
#   DEFAULT: 128 > 64 -> LOOPED reduction, pointwise in a second r-loop re-loads x (issued 2x, L2).
#   No split: rnumel 128 <= 8192 (CH:451 at 2.11; 'argmax_value' never splits at 2.13, IR:1430-1434).
# Config. Persistent (T@v2.13.0 TH:4686-4820, T@v2.11.0 TH:3576-3680): rnumel 128 < 256 skips the
#   INNER filter -> XBLOCK in {1, 8, 32} (128*XBLOCK <= 4096, XBLOCK <= xnumel), num_warps 2
#   (INNER: r//128 = 1 -> _num_warps min 2, register_intensive) -> BENCHMARKED at first launch.
#   Looped DEFAULT: TH._reduction_configs returns several configs -> benchmarked. Either way the
#   config is runtime-tuned: we report the autotuner stand-in XBLOCK = largest of {1,8,32} that
#   still gives >= 132 CTAs (else 1) and flag config_runtime_tuned.
# Transpose clone: a separate pointwise kernel (numel M*G, 4 B read + 4 B write per element; grid
#   ceil(M*G / bs), bs = max(256, min(np2(M*G)//128, 1024)) T@v2.13.0 TH:3929). loop_ordering_after_
#   fusion is on (T@v2.11.0 IC:782-786, T@v2.13.0 IC:923-927) and MIGHT let the scheduler fuse it as
#   an epilogue of the reduction: NOT resolved from source -> 2 kernels assumed, flagged.
# Not modelled: whether apply_weights copies the sliced (strided) x_quant before CUTLASS when
#   K % 128 != 0 (the padded buffer is written: M*G*128 fp8 bytes).
def group_quant_launch(M, K, vllm_version, group=128):
    """Group-128 QuantFP8 forward_native under Inductor, as the vLLM collector runs it before
    CutlassFp8BlockScaledMMKernel. Returns dict of arrays (per row):
    path, kernels_launched (2: reduction+quant, scale transpose clone), grid_ctas, threads_per_cta,
    bytes_read (compulsory), bytes_read_issued, bytes_written, t_grid, t_threads, t_bytes
    (transpose clone), config_runtime_tuned, fusion_unresolved."""
    v = _norm(vllm_version)
    M, K = np.broadcast_arrays(np.asarray(M, np.int64), np.asarray(K, np.int64))
    G = _cdiv(K, group)
    MG = M * G
    persistent = MG < NUM_SMS * 2 * 32
    xb = np.where(_cdiv(MG, 32) >= NUM_SMS, 32, np.where(_cdiv(MG, 8) >= NUM_SMS, 8, 1))
    grid = _cdiv(MG, xb)
    # persistent INNER: num_warps 2; looped DEFAULT: num_warps from total_numel//128 = XBLOCK*R0/128
    # with R0 <= 128 -> XBLOCK, clamped to [2, 16] (TH:3477-3545 triton_config_reduction)
    nw = np.where(persistent, 2, np.clip(xb, 2, 16))
    rd = M * K * 2
    rd_issued = np.where(persistent, rd, 2 * rd)
    wr = MG * group + 4 * MG                         # padded fp8 buffer + row-major fp32 scales
    np2 = np.array([_np2(int(x)) for x in MG.ravel()], np.int64).reshape(MG.shape)
    bs = np.maximum(256, np.minimum(np2 // 128, 1024))
    return dict(path=np.where(persistent, "inductor_persistent_group", "inductor_looped_group"),
                kernels_launched=np.full(M.shape, 2, np.int64), grid_ctas=grid,
                threads_per_cta=32 * nw, bytes_read=rd, bytes_read_issued=rd_issued, bytes_written=wr,
                t_grid=_cdiv(MG, bs), t_threads=np.full(M.shape, 128, np.int64), t_bytes=8 * MG,
                config_runtime_tuned=np.ones(M.shape, bool), fusion_unresolved=np.ones(M.shape, bool),
                torch_version=np.full(M.shape, TORCH_FOR_VLLM[v], object))


if __name__ == "__main__":
    Ms = np.array([1, 8, 64, 256, 1024, 8192, 16384])
    for ver in ("0.24.0", "0.31.0"):
        for K in (4096, 16384):
            r = quant_launch(Ms, K, ver)
            print(ver, "K=", K)
            for i, m in enumerate(Ms):
                print(f"  M={m:6d} path={r['path'][i]} k={r['kernels_launched'][i]} split={r['split'][i]}"
                      f" hint={r['reduction_hint'][i]} grid={r['grid_ctas'][i]} thr={r['threads_per_cta'][i]}"
                      f" XB={r['xblock'][i]} R0={r['r0_block'][i]} rd={r['bytes_read'][i]}"
                      f" tuned={r['config_runtime_tuned'][i]}")
