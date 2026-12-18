# Per-token FP8 activation quant before CutlassFP8ScaledMMLinearKernel (H200)

Model: `lowering/inductor_fp8_quant.py` → `quant_launch(M, K, vllm_version, mode="collector", hint_M=None, hint_K=None)`. The module docstring cites a source line for every rule.

## Torch pins
| vLLM | torch | source |
|---|---|---|
| v0.24.0, v0.25.0 | 2.11.0 | pyproject.toml:10, CMakeLists.txt:71 |
| v0.30.0, v0.31.0 | 2.13.0 | pyproject.toml:10, CMakeLists.txt:71 |

## What the AISimulate GEMM collector runs: Inductor, not CUDA and not eager
- `collect_gemm.py:342-354` builds the layers inside `set_current_vllm_config(VllmConfig())`. That default config sets O2, then `VLLM_COMPILE`, then the inductor backend, so `custom_ops=["none"]`. Nothing adds `+quant_fp8` for per-tensor weights.
- So `QuantFP8` is disabled. `CustomOp.dispatch_forward` then returns `maybe_compile(forward_native)`, because QuantFP8 sets `compile_native=True`. That call is `torch.compile(forward_native, dynamic=True, backend="inductor")` (custom_op.py:172-266 @v0.31.0).
- The forward is called eagerly and captured in a CUDA graph. Result: **one standalone Inductor Triton kernel with dynamic shapes, not fused with any preceding op**. The rms_norm+quant fusion passes run only on a model graph in VllmBackend, which this collector never builds.
- `TORCH_COMPILE_DISABLE=1` would switch the path to `eager_torch_ops`. `+quant_fp8` or `all` in `custom_ops` would switch it to `cuda_custom_op`.

## Inductor lowering (dynamic M and K; M==1 compiles its own specialised graph)
- **Never a persistent reduction.** `should_use_persistent_reduction` needs `statically_known_leq(K, 1024)`, which is False for a symbolic K.
- **One fused looped kernel.** It runs an r-loop that computes the amax, then a second r-loop that re-loads x and writes the fp8 output. The scale epilogue is fused too.
  - Input bytes issued: **2·M·K·2** (x is read twice; the second read may hit L2).
  - Bytes written: M·K + 4M.
- **Split reductions:**
  - torch 2.13 (vLLM 0.30/0.31): never. The lowering uses `argmax_value`, which `num_splits` will not split.
  - torch 2.11 (vLLM 0.24/0.25): yes when M_hint < 264 and K_hint > 8192. This gives 3 kernels: a partial amax, a persistent final reduction plus scale, and a pointwise quant. x is read twice. The configs of stages 2 and 3 are chosen by runtime autotuning.
- **Config (INNER hint, no max-autotune or coordinate descent; vLLM enables neither):**
  - XBLOCK = 2 if next_pow2(K) ≤ 2048, else 1. It is also capped at next_pow2(M).
  - R0_BLOCK = min(next_pow2(K), 2048).
  - num_warps = next_pow2(clamp(R0/128, 2, 16)), so 512 threads for K > 1024.
  - num_stages = 1.
  - Grid = ceil(M / XBLOCK) CTAs.
- **Undeterminable from source (flagged in the output):**
  - The split decision and all block sizes are fixed at the first compile in each worker process, using hint sizes from that call. The model defaults to "compiled at the queried shape"; `hint_M`/`hint_K` override this.
  - For M_hint ≥ 8448 the hint is DEFAULT, which can mean up to 6 configs benchmarked at runtime. Those values are returned as -1.
  - `dynamic_scale_rblock` can halve R0 when ptxas uses more than 32 registers per thread and the grid exceeds 132 CTAs.

## Round 2 (audit/audit_dense.json, gemm/gemm FIX items)

- **CutlassFp8BlockScaledMMKernel, vLLM 0.25.0 / 0.30.0 / 0.31.0: the group-128 activation quant is
  an Inductor kernel, not the CUDA `per_token_group_quant`.** The kernel's `QuantFP8(group 1x128,
  column_major_scales=True, use_ue8m0=False)` (vllm@dd10e03f95 and v0.30.0
  `vllm/model_executor/kernels/linear/scaled_mm/cutlass.py:279-285`, v0.31.0 `:280-286`) is disabled
  as a custom op: `+quant_fp8` is only added when `has_blocked_weights()` sees a `quant_config`
  (vllm@dd10e03f95 `vllm/config/vllm.py:1150-`, v0.30.0 `:1576-`, v0.31.0 `:1756-1771`), and the
  collector's `VllmConfig()` has none (aisim@cbaf51b64f `collector/vllm/collect_gemm.py:254`,
  aisim@ee219cc60e `:253`, aisim@bf65f5b0e `:342`). So `forward_native -> _quantize_group_native`
  (`input_quant_fp8.py` dd10e03f95 `:233-266`, v0.30.0 `:230-263`, v0.31.0 `:233-266`, identical) is
  compiled by Inductor (torch 2.11.0 for 0.25, 2.13.0 for 0.30/0.31). vLLM 0.25.0 runtime is
  vllm@dd10e03f95 (v0.25.0rc3+1).
- New `group_quant_launch(M, K, v)`: reduction over a STATIC rnumel 128, numel M*G. Hint INNER when
  M*G < 8448 (IR:1374-1377 / 1493-1497) -> persistent reduction (CH threshold 1024 INNER, 64 else:
  T@v2.13.0 CH:412-469), x read once; DEFAULT otherwise -> looped, x re-read in the pointwise loop
  (issued 2x, charged to L2). Configs: XBLOCK in {1,8,32} benchmarked at first launch (T@v2.13.0
  TH:4686-4820) -> runtime-tuned; stand-in XBLOCK = largest with >= 132 CTAs. Scale transpose
  `.transpose().contiguous()` = a second pointwise kernel (8 B per scale; bs rule TH:3929); whether
  `loop_ordering_after_fusion` (on by default, IC:782 / 923) fuses it is not resolved. Launches
  flagged guessed=1.
- Routed in `gemm_hw._lowered` and `breadth/lower_gemm.py` (quant to HBM = compulsory bytes, L2 =
  issued bytes; transpose clone emitted as its own launch).
- Collector cites changed from AISimulate HEAD 8ae6b658 to the collection commits (aic@d5bad971c,
  aisim@cbaf51b64f, aisim@ee219cc60e, aisim@bf65f5b0e).
- Effect at PRIOR_MU, waves (median measured/predicted): CutlassFp8BlockScaledMMKernel 1.026 -> 0.766
  (0.25.0 1.103 -> 0.809, 0.30.0 1.013 -> 0.743, 0.31.0 0.988 -> 0.726). Not tuned.
