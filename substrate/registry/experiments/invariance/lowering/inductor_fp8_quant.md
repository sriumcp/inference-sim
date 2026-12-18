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
