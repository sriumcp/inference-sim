# Kernel coverage basis (vLLM 3b3ffc97)

`coverage.json` lists, for every primitive the pinned vLLM launches, the rows of
`../kernel_impls_layered.json`; `gen_kernel_impls.py coverage` writes that table and
`triton_names.json.gz` (every `@triton.jit` / `@gluon.jit` kernel in the vLLM tree, with its
`path:line@commit`). The layered table is not embedded and no run reads it: today's cost model
reads `../kernel_impls.json` alone.

Regenerate, or check on a Mac (about 40 s):

    python3 -I engines/vllm/kernels/gen_kernel_impls.py coverage <vllm checkout at 3b3ffc97> \
        --facts substrate/registry/kernelfacts --source deep_gemm=<DeepGEMM> --source flashkda=<FlashKDA> \
        --source triton=<triton> --source vllm-flash-attn=<flash-attention> --source flashinfer=<flashinfer> \
        --out engines/vllm/kernel_impls_layered.json --names engines/vllm/kernels/triton_names.json.gz [--check]

Each source checkout needs only to hold the library's pinned commit (the generator reads git
objects at that commit, not HEAD).

## How a row is identified

- `binary` rows built from a shipped cubin take the kernel-facts group's hash inputs (wheel
  sha256 + members) from `substrate/registry/kernelfacts`; a group of more than 8 members is named
  by its kernel-facts code hash instead.
- `source` rows hash the git objects of their paths at the library's pinned commit.
- `estimated` (in `coverage.json`) marks kernels built at run time (Triton, Gluon, CuTe DSL,
  TileLang, NVRTC-generated cuBLAS `nvjet`, DeepGEMM JIT, driver PTX JIT) or read from a proxy
  build (FlashInfer jit-cache cu130 wheels; Marlin MoE's sm_80 SASS). Their resources come from
  rules, not from a cubin the release ships.

Notable facts behind rows:

- Marlin MoE (`_moe_C.moe_wna16_marlin_gemm`, the gpt-oss MXFP4 path and the MxFp8 Marlin
  path) ships SASS for sm_75/sm_80 and PTX for compute_80 only. On H200 and B200 the driver
  JIT-compiles the PTX, so the facts are the sm_80 proxy build's.
- cuBLAS 13.4 `nvjet_*` kernels are not in any cubin of the wheel: libcublasLt formats their
  names at run time and the toolkit pulls in NVRTC. The row is a candidate set, seeded from the
  names profilers record.
- FA4 (`flash_attn/cute`) and MSA prefill (`vllm/third_party/fmha_sm100`, from
  vllm-project/MSA 14437868) are CuTe DSL kernels compiled at run time.

- Humming (`humming-kernels`, `humming[jit]`): the int4 group-32 WNA16 MoE kernel vLLM picks
  first on sm90 for compressed-tensors experts (`model_executor/layers/fused_moe/oracle/priority.py:11-49`
  at 3b3ffc97, `prioritize_humming`). The pin requires `humming-kernels==0.1.20`
  (`requirements/cuda.txt:33`; sdist sha256 40c1fc66609bef617dc09ff8b9e32bde08db1c58f85a0e97a604f8995b5f838b).
  Layer 4 (`kernels/moe/humming.go`) ports its sm_90 selection for the indexed bf16 x int4-g32 GEMM
  (overlap config, `select_moe_a16`, the small-M schedule, `fit_sm90_tile`, the compact config,
  the shared-memory estimator), with expectations in place of its 16 seeded routing draws. Layer 3
  (`motif/moe/humming.go`) prices the instance by the kernel's Scheduler partition
  (`scheduler.cuh:99-144`). The wheel compiles no GEMM (NVRTC JIT), so there are no compiled facts;
  residency is the launch bound. The launch sequence (align, w13, activation, w2, sum) is still
  Marlin's.
- Dense latent attention (FLASH_ATTN_MLA, `kernels/mla`): the absorbed decode and the MHA prefill
  run vllm-flash-attn's FA3 build on the FA3 row with head dims 576/512 and 192/128; the latent
  KV write runs `_C.reshape_and_cache_flash` and the absorbed `torch.bmm`s run cuBLAS. The split
  op's Python work outside a full graph is charged with the FA3 path's eager counts
  (`plan.HostActions.EagerAttention`); the MLA backend's own counts are not yet measured.

## Names that resolve to no row

`kernrec_test.go` resolves every kernel name in the vLLM CI kernel-recording tables at the pin
(H200 rows committed in `kernrec_h200.json.gz`; H100 and B200 from the cache when present) to a
row's regex, to `triton_names.json.gz`, or to one line of this table. A name outside all three
fails the test.

| pattern | reason | issue |
|---|---|---|
| `^cudnn_` | cuDNN runtime-generated kernels: `nvidia-cudnn-frontend>=1.33.0` is a floor, not a pin, and cuDNN is closed | none filed |
| `^_ZN\d+(deep_ep\|nixl_ep)\d+` | DeepEP / NIXL-EP all-to-all: optional, installed only by `docker/Dockerfile.efa`, no version pin in the release image | none filed |
| `nvshmemi_` | NVSHMEM init kernels of the optional EP libraries above | none filed |
| `^kernel_cutlass_(device_kernel\|_\|candidate_top_k\|key_sample\|kv_indices\|thresholds\|union_masks\|index_qk_write\|decode_gen\|kernel_prep)` | CuTe DSL kernels whose mangled name does not name their Python module; origin not identified | none filed |
| `^memcpy32_post$` | unmangled copy kernel in 49 of 6726 expert-parallel MoE rows of OperatorX at 8ca76632, absent from every pinned library binary held (NCCL 2.30.7, cuBLAS 13.4.0.1, the vLLM wheel); likely a CUDA driver copy, not a library launch | none filed |
| `^_ZN\d+m\d+m\d+_topk_kernel` | top-k kernel not found in the release wheel or the pinned sources | none filed |
| `^(_div_kernel\|encode\|load_values\|rotary_kernel\|triton_\|exp2_kernel_kernel\|exp2_kernel_vectorized\d+_kernel\|dg_arange_int\d+_kernel\|position_gather_kernel\|_bmm_outer_product_kernel\|_per_token_nvfp4_gather_kernel\|_situ_reference_kernel)$` | JIT kernels not defined by a decorated function in the vLLM tree (library Python JIT, or generated) | none filed |

## DeepSeek-V4 (kernels/csa)

The rule answers the problems motif/csa tags (Shape.Flags bits 24-31) on the rows that run them,
ported from round 3's v0.25.1 branch (`step/recipes/_arch_deepseek_v4.py`, `lower_sparse.py`):
TileLang mHC on `vllm-csrc mhc.tilelang[jit]`; DeepGEMM's tf32 prenorm GEMM, MQA logits, paged
schedule and fp8 batched einsum on `deep_gemm fp8_gemm_nt[jit]` (its regex covers every DeepGEMM
kernel); FlashMLA's SM90 sparse decode, combine, prefill and planner on `flashmla
flash_mla_with_kvcache`; top-k and index kernels on `_C_stable_libtorch[other]` and
`triton.elementwise[jit]`. A tagged problem on another row is an error; a tagged streaming kernel
on another row goes to the other rules. Gaps:
- No CuTe DSL elementwise row exists; the pin's CuTe DSL kernels (MLA compressor at head 512,
  indexer q, prefill KV gather) are priced on the Triton row, as v0.25.1 ran them.
- `dsv3_router_gemm` is priced on the cuBLAS bf16 row (round 3's `gemm` of the router).
- `hc_sinkhorn_iters` (20) is not in the catalog graph; lowering states it with its citation.
- The pin (3b3ffc97) moved DSV4 to `models/deepseek_v4/` with the delayed and reuse-residual mHC
  variants (`tilelang.py:251,1012`); the port prices v0.25.1's mHC.
- Expert parallelism stays refused at Layer 6 (FlashInfer CUTLASS experts).
- Eager host work (Layer 6 `dsv4EagerHost`, L5 `eager_host`): compilation mode is NONE for this
  architecture at the pin and FULL_DECODE_ONLY replays no graph for a prefill or mixed step, so
  those steps run the Python forward. Its framework actions per call are round 3's counts read
  from v0.21.0 (guessed), less the two RMSNorm calls a layer the pin fuses into mHC.

## Nemotron-H (kernels/mamba, FlashInfer's non-gated experts)

vllm@3b3ffc977c, H200, the FP8 checkpoint under expert parallelism. What the source does not settle:

- The Mamba2 scan's tiles are autotuned on head dims alone (`mamba_mixer2.py:620-650`), so the winner is not in the source.
  `kernels/mamba` takes each set's smallest tile; another choice moves a prompt step by at most 1.1%. Unverified.
- `selective_state_update` reads its tuned file, H200's (`mamba_ssm.py:60-158`). Not autotuned.
- FlashInfer's `cutlass_fused_moe` and CuTe DSL experts run the autotuner's tactic. Both take the shared proxy
  (`substrate/kernel/layered/dispatch/fimoe`): the smallest token tile holding an active expert's expected rows. Unverified.
- The CuTe DSL experts (the MTP module's, bf16) are the row `flashinfer cute_dsl_fused_moe_bf16[cute-dsl]`, priced as launches
  outside the captured graph's kernel links, like FlashInfer CUTLASS's.
- The router at 16 tokens or fewer and the latent projections are priced on the cuBLAS rows.
- A prefix-cache checkpoint is placed without the hash lookahead beyond one token; mixed verify widths run at the widest.

## MiniMax-M3 on compute capability 9.0 (Triton indexer and attention, FlashInfer's gated bf16 experts)

vllm@3b3ffc977c, H100 and H200, bf16 and MXFP8 checkpoints. What the source does not settle:

- The Triton kernels' instruction counts are those compiled for the same programs at 93d8f834, with the pin's grids; the tiled
  prompt attention's tile loop (`nvidia/ops/sparse_prefill.py`) uses the decode kernel's counts an element. Unverified.
- The blocks a tile of 16 prompt rows attends to are the union of its rows' top 16. Its size follows FlashInfer's own union
  model for these kernels (`msa_ops`), not a measurement of a checkpoint.
- The CuTe DSL experts run the autotuner's tactic, taken as Nemotron-H's are above.
- Weights in host memory (`cpu_offload_gb`) and vLLM's Triton attention in the first layers are refused, not priced.

## MiniMax-M3.1-Flash with NVFP4 caches and its DSpark drafter, on compute capability 10

vllm@3b3ffc977c, B200, B300 and GB200. The packed caches run the MSA kernels already counted for SGLang's M3.1 (`csa.blockSparse`
over NVFP4). What the source does not settle, or is priced in parts:

- The epilogue fused to the first projection from 512 tokens, the experts' last kernel folded in the next norm up to 32
  tokens and the fused dense and shared MLP above 256 tokens are priced as the launches they replace.
- The decode's per-step plans of the block selection are not priced; the Python at the attention's break is the fp8 path's.
- The drafter's attention is FlashAttention 4's CuTe kernel in fp8, with the counts of the same kernel on compute capability 9.0
  but the tile of 10 (128x128).
- Drafter attention on FLASHINFER_TS and a drafter cache in the target's NVFP4 are refused, not priced.
