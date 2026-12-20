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
  at 3b3ffc97, `prioritize_humming`). Its kernels are compiled at run time and their source is not
  in the pinned tree, so the layered core prices the row with the Marlin MoE motif and rule
  (`kernels/moe/rules.go`), as round 3 did (`step/recipes/_arch_kimi.py:20-27`, marked guessed).
  The resources are the Marlin sm_80 proxy's: a stand-in until a Humming build is held.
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
