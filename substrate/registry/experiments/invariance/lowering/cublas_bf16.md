# How cuBLAS runs a bf16 `F.linear` on H200 (sm_90): what public sources settle

Scope: the AISimulate h200_sxm `gemm` rows with kernel_source `torch.nn.functional.linear` (vLLM 0.24/0.25/0.30/0.31), `sglang_torch_linear` (SGLang 0.5.14/0.5.20/0.5.21) and TRT-LLM `torch_flow` bf16 (1.3.0rc20/rc29). The op is y = x @ Wᵀ with x [M,K] and W [N,K] in bf16, no bias, bf16 output, timed under CUDA-graph replay.

Confidence: **H** = read directly in source, a header or a binary. **M** = stated by one external source, or a tight inference from several. **L** = an inference that fits the examples but is not confirmed.

Paths: `PT@vX` is pytorch/pytorch at tag vX, read from the blobless clone in `scratchpad/src-pytorch/repo` (extracted copies are in `scratchpad/src-pytorch/vX/`). `LT13103` is `nvidia-cublas==13.1.0.3` (PyPI wheel) and `LT12914` is `nvidia-cublas-cu12==12.9.1.4`; their headers and `strings` dumps are in `scratchpad/cublas-whl/`. `CLS` is NVIDIA/CUDALibrarySamples (`scratchpad/src-cudalibsamples`). `NVMMH` is the nvidia-matmul-heuristics 0.2.1.3 wheel (`scratchpad/nvmmh`). `CUTLASS` is NVIDIA/cutlass at v4.7.1 (`scratchpad/src-cutlass/x`).

---

## 0. Bottom line

1. **(H)** In every engine, the timed bf16 op reaches **`cublasGemmEx`** (the legacy cuBLAS API), not cublasLt, in its default configuration. The cuBLAS problem is the **transposed** one: `m_c = N`, `n_c = M`, `k_c = K`, `transa='t'`, `transb='n'`, beta = 0, fp32 compute, and a **32 MiB** workspace (§1).
2. **(M/H)** On sm_90 the kernel that does the work is an **nvjet** kernel, in the general case.
   - nvjet is a SASS **code generator inside libcublasLt** (§4.1). Kernel names are therefore formatted at run time, and their fields encode tile, BK×stages, cluster, raster and flags (§4.2).
   - A split-K nvjet kernel is followed by a separate `cublasLt::splitKreduce_kernel` launch (§5).
3. **(H)** The legal space is large: 528 tile enums and stage counts up to 16 (in BK=64 steps, from the names); a cluster enum of 51 shapes (the names show only 6), split-K, and four reduction schemes (§3).
4. **(H/M)** The *selection* is a closed heuristic. NVIDIA says nvMatmulHeuristics "powers some of the cuBLAS heuristics". Its output schema is the closest public mirror of the decision space (§6–7).
5. **(H)** No public rule predicts tile, split-K or cluster per shape. The `.py` encodes the evidenced space, the frame mapping and a fitted **stage rule**, which matches 19 of 20 named kernels. Its tile guess is **explicitly unvalidated**: it hits 2 of 7 public shape→tile pairs.

---

## 1. PyTorch call path (F.linear, bf16, no bias, CUDA)

### 1.1 Torch version and cuBLAS each image loads

| Engine / tag | torch | cuBLAS loaded | Evidence | Conf. |
|---|---|---|---|---|
| vLLM 0.24.0 / 0.25.0 | 2.11.0 (cu130) | nvidia-cublas 13.1.0.3 | `vllm@v0.24.0:requirements/cuda.txt` and `@v0.25.0` ("torch==2.11.0"); `docker/Dockerfile:25` CUDA_VERSION=13.0.2. torch 2.11.0+cu130 requires `cuda-toolkit[cublas,...]==13.0.2` (wheel METADATA at download.pytorch.org/whl/cu130), which requires `nvidia-cublas==13.1.0.3.*` (pypi.org/pypi/cuda-toolkit/13.0.2/json) | H (pins); M (that the pip cuBLAS, not the base image's, is the one loaded) |
| vLLM 0.30.0 / 0.31.0 | 2.13.0 (cu130) | nvidia-cublas 13.1.1.3 | `requirements/cuda.txt` "torch==2.13.0"; Dockerfile CUDA 13.0.3; torch 2.13.0+cu130 requires cuda-toolkit==13.0.3, which requires nvidia-cublas==13.1.1.3.* | H / M |
| SGLang 0.5.14 | 2.11.0 | 13.1.0.3 | `sglang@v0.5.14:python/pyproject.toml` "torch==2.11.0"; `docker/Dockerfile:1` CUDA 13.0.1, `:247` force-reinstall torch==2.11.0 from the cu${CUINDEX} index | H / M |
| SGLang 0.5.20 / 0.5.21 | 2.13.0 | 13.1.1.3 | pyproject "torch==2.13.0"; Dockerfile CUDA 13.0.3 | H / M |
| TRT-LLM 1.3.0rc20 | NGC 2.11.0a0+eb65b36914 | CUDA 13.1.1 system cuBLAS; the cuda-toolkit 13.1.1 pin is nvidia-cublas 13.2.1.1 | `TensorRT-LLM@v1.3.0rc20:docker/Dockerfile.multi:4` BASE_TAG=26.02-py3, `:39` TORCH_INSTALL_TYPE="skip" (NGC torch kept); NGC 26.02 release notes: CUDA 13.1.1, PyTorch 2.11.0a0 (https://docs.nvidia.com/deeplearning/frameworks/pytorch-release-notes/rel-26-02.html; no cuBLAS version listed) | H (base); M (cuBLAS version) |
| TRT-LLM 1.3.0rc29 | NGC 2.14.0a0+4fdf77b940 | CUDA 13.4.1, i.e. cuBLAS 13.7.0.27 by the cuda-toolkit 13.4.1 pin | `Dockerfile.multi:18` BASE_TAG=26.08-py3, `:58` TORCH_INSTALL_TYPE="skip"; rel-26-08 notes: CUDA 13.4.1 | H / M |

TRT-LLM bf16 `Linear` runs `F.linear(input, module.weight, bias)` unless `use_custom_cublas_mm` (default False) or the Blackwell CuTe-DSL path applies (`notes-trtllm/linear-v1.3.0rc20.py:495-536`; collector `aisim-src/.../trtllm/collect_gemm.py:202-209` builds `Linear(..., bias=False, dtype=bf16)`). **H**

### 1.2 Dispatch chain (`PT@v2.13.0`; 2.11 and 2.14 match on every point that matters)

- `at::linear`: `addmm` only when the input is 2-D **and** has a bias; otherwise `at::matmul(input, weight.t())` (`aten/src/ATen/native/Linear.cpp:85,106-108,132`). So the no-bias path is `mm`. **H**
- `mm_out_cuda` calls `addmm_out_cuda_impl(result, result, self, mat2, beta=0, alpha=1)` (`native/cuda/Blas.cpp:645-647`). **H**
- The Lt path in addmm requires `beta == 1` and a fusable bias (`Blas.cpp:157-229`, condition at :187). So `mm` with beta=0 takes the **non-Lt** branch, `launchGemmCublas` → `at::cuda::blas::gemm<BFloat16>` (`Blas.cpp:314-335,459-480`). **H**
- `gemm<BFloat16>` goes to TunableOp only if enabled (off by default), else `gemm_internal<BFloat16>` (`aten/src/ATen/cuda/CUDABlas.cpp:1629-1636`). That function uses cublasLt only if `blasPreferredBackend()==Cublaslt`, and otherwise `gemm_internal_cublas` (`CUDABlas.cpp:1470-1482`). **H**
- The default backend is `Cublas` on CUDA (`aten/src/ATen/Context.cpp:511-527`, where only ROCm prefers Lt). It becomes Cublaslt only with env `TORCH_BLAS_PREFER_CUBLASLT=1` (`aten/src/ATen/Context.h:516-522`) or `torch.backends.cuda.preferred_blas_library("cublaslt")`. **H**
  - Search results:
    - vLLM sets the latter only in batch-invariant mode (`vllm@v0.31.0:vllm/model_executor/determinism/batch_invariant.py:1137`; same block sets `CUBLAS_WORKSPACE_CONFIG`). **H**
    - Not found in the AISimulate collectors (`grep` over `aisim-src`). **H**
    - Not found in the SGLang/TRT-LLM files inspected. A full-repo search was not completed. **M**
- `gemm_internal_cublas_bfloat16_helper` calls `cublasGemmEx(handle, opa, opb, m, n, k, &alpha, a, CUDA_R_16BF, lda, b, CUDA_R_16BF, ldb, &beta, c, CUDA_R_16BF, ldc, CUDA_R_32F, CUBLAS_GEMM_DEFAULT_TENSOR_OP)` (`CUDABlas.cpp:1288-1338`). **H**
  - Math mode: by default `allow_bf16_reduction_cublas = AllowReducedPrecisionWithSplitK` (`Context.h:503-504`), so `CUBLAS_MATH_DISALLOW_REDUCED_PRECISION_REDUCTION` is **not** set (`CUDABlas.cpp:1300-1309`). Split-K with reduced-precision reduction is therefore permitted. **H**
  - cuBLAS docs: `CUBLAS_GEMM_DEFAULT_TENSOR_OP` is deprecated, and on sm_80+ algo enumerants "have no effect"; `CUBLAS_GEMM_DEFAULT` means "Apply Heuristics to select the GEMM algorithm" (https://docs.nvidia.com/cuda/cublas/index.html, cublasGemmAlgo_t). **H**
- **Layout.** `cublasCommonArgs` (`native/cuda/cuBlasCommonArgs.h:105-143`): the result [M,N] is row-major, so `transpose_result=true` and the operands are swapped. Then mata = Wᵀ view → `transa='t'`, `lda=K`; matb = x → `transb='n'`, `ldb=K`; `m=N`, `n=M`, `k=K`, `ldc=N`. So the cuBLAS problem is "TN", with weights on the cuBLAS-m side and tokens on the n side. **H**
  - This matches the `TN?` prefix in F.linear nvjet names, e.g. `_TNT` in pytorch#161134. **H**
- **Workspace.** cuBLAS handle workspace = `getChosenWorkspaceSize()`. Without `CUBLAS_WORKSPACE_CONFIG` it is `4096*8*1024` = **32 MiB** on sm_90; other archs get 8 MiB + 128 KiB. **H**
  - Sources: `cuda/CublasHandlePool.cpp@v2.11.0:149-150` (sm 9.0 only); `@v2.13.0:181-182` (major 9/10/12); `@v2.14.0:182-184`.
  - It is set per (handle, stream) via `cublasSetWorkspace` (`@v2.13.0:314-341`). Under graph capture the capture stream gets its own 32 MiB entry. **M**
  - cuBLAS docs recommend 32 MiB for sm90+ (cuBLAS docs, cublasSetWorkspace table). **H**
- **Lt path, when enabled.** For reference, since `TORCH_BLAS_PREFER_CUBLASLT=1` changes the path:
  - `bgemm_internal_cublaslt` asks `cublasLtMatmulAlgoGetHeuristic` for **one** result and runs it (`CUDABlas.cpp:406-615`, query at :559-581).
  - It sets `CUBLASLT_MATMUL_PREF_MAX_WORKSPACE_BYTES` to the Lt workspace (:543) and min-alignment prefs from pointer alignment (:533-540).
  - On sm≥100 with n==1 it fakes n=2 "to prevent cuBLASLt from dispatching to a GEMV kernel" (:551). This is direct evidence that cuBLASLt has GEMV dispatch for n==1. **H**

---

## 2. cuBLAS(Lt) public configuration space (`LT13103:nvidia/cu13/include/cublasLt.h`, CUBLAS_VERSION 13.1.0 build 3)

- **Tile IDs** `cublasLtMatmulTile_t` (:161-798): **528** enumerants, from 8x8 to 512x1024.
  - They include the dense sm90-style families `64xN` and `128xN` (N in steps of 8 up to 760/512); `Mx64` and `Mx128` with M in steps of 8; 192x8..336; 256x8..256; and 320..768 × 8..200.
  - These steps fit WGMMA's N-granularity of 8, with the other side a multiple of 64 (§4.3). **H** (enum); **M** (the WGMMA reading)
- **Stages IDs** `cublasLtMatmulStages_t` (:804-843): 16x1..6, 32x1..6, 64x1..6, 128x1..6, 32x10, 8x3/4/5, 16x10, and `{8,16,32,64,128,256,768}xAUTO`. Stage counts inside nvjet names (up to 16) exceed these explicit IDs, so nvjet stages are presumably expressed through `64xAUTO`. **H** (enum); **L** (the inference)
- **Cluster shapes** `cublasLtClusterShape_t` (:849-903): AUTO plus 51 shapes, from 1x1x1 to 16x1x1 / 1x16x1, and 2x8, 8x2, 4x4 etc. **H**
- **Reduction schemes** `cublasLtReductionScheme_t` (:1910-1929). **H**
  - `NONE` (0).
  - `INPLACE` (1): "using the output buffer ... and counters (in workspace)".
  - `COMPUTE_TYPE` (2): "Intermediate results are stored in compute type in the workspace and reduced in a separate step".
  - `OUTPUT_TYPE` (4).
- **Algo config attributes** (:2518-2570): `ID`, `TILE_ID`, `SPLITK_NUM` ("SPLITK_NUM parts ... computed in parallel ... accumulated according to REDUCTION_SCHEME"), `REDUCTION_SCHEME`, `CTA_SWIZZLING` ("possible values: 0, 1"), `CUSTOM_OPTION`, `STAGES_ID`, `INNER_SHAPE_ID` (MMA884..MMA16816 only), `CLUSTER_SHAPE_ID`. **H**
  - Persistence, stream-K, raster order and coop/pingpong have **no public config attribute**. If they exist for nvjet they are hidden inside the algo ID or `CUSTOM_OPTION`. **H** (absence); **L** (where they hide)
- **Capability attributes** (:2351-2487) include `SPLITK_SUPPORT`, `REDUCTION_SCHEME_MASK`, `CTA_SWIZZLING_SUPPORT`, `TILE_IDS`, `STAGES_IDS`, `CUSTOM_OPTION_MAX` and `MIN_ALIGNMENT_{A,B,C,D}_BYTES`. **H**
- **Preferences** (:2077-2151): `SEARCH_MODE`, `MAX_WORKSPACE_BYTES` (default 0, i.e. no workspace), `REDUCTION_SCHEME_MASK`, `MIN_ALIGNMENT_*`, `MAX_WAVES_COUNT` ("exclude algorithms that report device utilization higher than specified"), `IMPL_MASK`. **H**
  - The heuristic result carries `workspaceSize` and `wavesCount` ("1.0f suggests ... fully occupy the GPU") (:2217-2245). The heuristic therefore computes a wave count per candidate. **H**
- **How the space is enumerated** (CLS `cuBLASLt/Common/LtMatmulCustomFind.h`): `cublasLtMatmulAlgoGetIds` (:189), then per algo `CAP_TILE_IDS`, `CAP_STAGES_IDS`, `CAP_SPLITK_SUPPORT`, `CAP_REDUCTION_SCHEME_MASK`, `CAP_CTA_SWIZZLING_SUPPORT`, `CAP_CUSTOM_OPTION_MAX` (:213-243).
  - It nests loops tile × stages × cluster (only when cluster launch is supported, :200,255) × customOption × swizzle × splitK ∈ {2,3,4,5,6,8,12,16,32} (:162) × reduction scheme (:247-306).
  - This is the documented shape of the config space. **H**
- **Environment knobs in LT13103** (`strings`): `CUBLASLT_HEURISTICS_CACHE_CAPACITY`, `CUBLASLT_HEURISTICS_LUT_FILE`, `CUBLASLT_LOG_LEVEL`/`MASK`/`FILE`. The heuristic result is cached per problem, so graph replay re-runs a fixed choice. **H** (strings); **M** (the cache semantics)

---

## 3. nvjet

### 3.1 What it is

- **nvjet is a code generator inside libcublasLt.** LT12914 contains RTTI and symbols in namespace `nvjet::sm90` and `nvjet::base`: `nvjet::sm90::hgmma_new`, `nvjet::base::Code<sm90>::Emitter::reorder`, `InstructionStream`, and per-SASS-op emitters (`SYNCS_ARRIVE_TRANS64`, `BAR_SYNC`, `EXIT`). It also writes `cubin::meta_info_t` and `dwarf::line_info_t`, plus `nvjet_matmulAlgo<__nv_bfloat16, ..., cublasComputeType_t 68>` (68 = CUBLAS_COMPUTE_32F). (`scratchpad/cublas-whl/lt12914.strings`, around lines 3091388-3091623 and 3111175ff.) **H** for the symbols; **M** for "kernels are emitted at run time rather than pre-compiled".
- NVIDIA staff describe nvJet as "cuBLAS backends" (https://forums.developer.nvidia.com/t/conditions-on-nvjet-kernels-on-jetson-thor/350319). PyTorch staff say "not guaranteed that other algorithms exist for all workloads besides the nvjet engine" (https://discuss.pytorch.org/t/torch-matmul-calls-nvjet-tst-kernel-in-torch-2-7-1/220947). **M**
- **When nvjet replaced xmma.** nvjet replaced `sm90_xmma_gemm_*`/`cutlass_80_*` for H100 bf16 around CUDA 12.6 U2 to 12.8, i.e. torch 2.7.x (same PyTorch thread). cuBLAS 12.6 U2 release notes: "Broad performance improvement on all Hopper GPUs for FP8, FP16 and BF16 matmuls" (https://docs.nvidia.com/cuda/archive/12.9.1/cuda-toolkit-release-notes/). All engine images here (cuBLAS 13.1–13.7) are later. **M**
- **Alignment.** arXiv 2605.20799 says nvJet is "selected for most well-aligned shapes that can leverage TMA". bf16 TMA needs 16-byte-aligned row pitch, i.e. K%8==0 for both operands and N%8==0 for D. Shapes violating this may get `sm90_xmma`/`cutlass` kernels. **M** (statement); **L** (exact rule)

### 3.2 Name grammar (from the binaries)

Format strings next to the flag tokens, with flag strings listed in binary order:

- **LT12914**: `nvjet_%s_%dx%d_%dx%d_%dx%d_%c_%s%s%s%s%s%s%s%s%s%s_%c%c%c` and a variant `..._%dx%d%s_%c_...` (with `_2cta` inserted after the cluster).
- **LT13103 and LT13113**: `nvjet_sm90_%s_%dx%d_%dx%d_%dx%d_%c_%s×10_%c%c%c`, plus the generic `nvjet_sm%d_%s_..._%dx%d%s_%c_%s×8_%c%c%c`. This is why 12.x names read `nvjet_tst_…` and 13.x names read `nvjet_sm90_tst_…`. **H**
- Flag tokens:
  - `_auxh _auxt _auxq _auxr`, `_relubias _gelubias _reluaux _reluauxbias _geluaux _geluauxbias` (epilogues)
  - `_splitK`, `_ptrBatch`
  - `_Bblk128 _Bvec128 _ovscale _Avec128 _Ablk128` (fp8 scaling)
  - `_algo2`, `_coopA _coopB`, `ssched_`
  - `_[ABCD]vec{32UE8M0,16UE4M3}` (mx/nv fp4/fp8 scale)
  - `_2cta`
  - Elsewhere in the strings: `_bz`, `_bx`, `badd`/`_badd`, `_red _red_ws _red_ws_ndt _red_ndt _redD_ndt`, `_mma _2xacc _tmaAB _ldgstsAB_alignAB _alignCD`. The last group belongs to the generic sm100+/sm12x grammar, e.g. `nvjet_sm121_tst_mma_..._tmaAB_alignCD4_splitK_TNNN` (https://github.com/NVIDIA/hyperflare-inference/issues/266). **H**

### 3.3 Field decode for the sm90 grammar

| Field | Meaning | Evidence | Conf. |
|---|---|---|---|
| `tst` | A/B = bf16 (T), compute = fp32 (S), C/D = bf16 (T) | NVMMH precision letters: "T: 16-bit real bfloat16", "S: 32-bit real single", three-letter = A&B / compute / C&D (`nvMatmulHeuristics.h:688-722`); the same set of strings (`tss`, `hss`, `qqtst`, `qqhsh`, ...) sits in LT13103 near the format; every source stating bf16 shows `tst` (pytorch#161134, Megatron-LM#8867) | H (scheme); H (tst = bf16 for these sources) |
| `%dx%d` #1 | CTA tile, printed as **(cuBLAS-m side) x (cuBLAS-n side)**, i.e. (out features) x (tokens) for F.linear | Fills 132 SMs on TensorRT#4955 shapes: (M=1224,N=2560) with 256x96 gives 10×13=130 CTAs; (1224,2048) with 128x160 gives 16×8=128; SASS `HGMMA.64x8x16` for 512x8 at M=1 (verified-progress#186) | M |
| one tile side a multiple of 64 | WGMMA M side (warpgroups × 64); other side = WGMMA N, a multiple of 8 | PTX wgmma m64nNk16, N∈{8..256 step 8}; all 20 named tiles satisfy this | M |
| `%dx%d` #2 | BK × pipeline stages (BK=64 = one 128-byte swizzle row of bf16) | always `64x`; stage count falls with tile size; a fitted smem rule reproduces 19/20 (`cublas_bf16.py:stages_for_tile`) | M (BK); M (stages) |
| `%dx%d` #3 | thread-block cluster (CGA) shape | arXiv 2605.20799: "tile dimensions and CGA configuration are encoded in the kernel name (e.g. nvjet_sm90_hsh_256x160_64x4_2x1)"; values seen: 1x1 1x2 2x1 2x2 4x1 4x2 | H (that it is the cluster); L (which axis is x) |
| `_h`/`_v` (`%c`) | CTA raster order (horizontal/vertical), cf. nvMMH `ctaOrder` | single char after the cluster, before flags; no NVIDIA statement | L |
| `_bz` | beta == 0 (C not read) | the beta-related tokens `_bz`, `_bx`, `badd` occur together in the binary; every mm/linear (beta=0) example carries `_bz` | M |
| `_bias` / `_relubias` ... | epilogue | names with QKV bias have `_bias` (vllm#29181) | H |
| `_splitK` | split-K. An out-of-place scheme launches `cublasLt::splitKreduce_kernel` afterwards | Qwen down-proj nvjet `_splitK` + `cublasLt::splitKreduce_kernel` (DGK1105/accelsim-llm-perf-power); TensorRT#4955: "split-K 7.27 µs + reduce 1.85 µs"; 2609.11356: "nvjet split-K path ... followed by one splitKreduce launch", ALGO_ID 66 | H |
| `_coopA`/`_coopB` | two consumer warpgroups splitting the tile along A (m) or B (n), CUTLASS "cooperative". Absence suggests pingpong or a single consumer | only on tiles ≥128 on the 64-multiple side; CUTLASS cooperative "require[s] a minimum CTA-M of 128" (CUTLASS `python/cutlass_library/sm90_utils.py:408-410`) | L |
| `_algo2` | unknown variant flag (also in `sm90_xmma_..._algo2_...` names) | binary token list | unknown |
| `_TNT`/`_TNN`/`_NNT`/`_NTN` | first two letters = cuBLAS transa/transb. The third letter flips with which operand sits on the WGMMA-M side (T when the 64-multiple is on the m side, N when on the n side). Most likely the D layout in the kernel's own (possibly AB-swapped) frame | pytorch#161134: the same F.linear call gives H200 `64x8…TNT` and B200 `16x64…TNN`; all 20 examples follow the parity rule | H (letters 1-2); L (letter 3) |
| no `streamK`/`persistent` token | persistence/stream-K are not encoded in the sm90 name. `ssched_` and `_red_ws*` hint at scheduler/reduction variants in newer grammars | absence in the binary token list | H (absence); L (meaning) |

---

## 4. Public shape → kernel pairs (also as `examples` / `tile_only_examples` in the .py)

Collected by a web sweep and verified at the cited URLs for #161134 and TensorRT#4955. For the others the URL is the citation; I did not re-open every page. Frame: (M tokens, N out, K).

| Kernel | GPU | Shape | Derived CTAs | Source |
|---|---|---|---|---|
| `nvjet_tst_64x8_64x16_4x1_v_bz_TNT` | H200 | (1, 2048, 2048), 6.9 µs, torch 2.8+cu129 | 32 | https://github.com/pytorch/pytorch/issues/161134 (B200 got `nvjet_tst_16x64_64x16_4x1_v_bz_TNN`; NVIDIA: fix via "cuBLAS heuristics improvement ... CUDA 13.0 update 2") |
| `nvjet_sm90_tst_64x32_64x16_1x2_h_bz_NNT` | H100 | (64, 4096, 4096) | 128 | https://github.com/NVIDIA/Megatron-LM/pull/8867 (NN prefix: this caller's operand layout is not the TN of F.linear) |
| `nvjet_sm90_tst_512x8_64x3_2x1_v_bz_TNT` | GH200 | (1, 248320, 2560), SASS HGMMA.64x8x16 | 485 | https://github.com/SamMausberg/verified-progress/pull/186 |
| 256x96 / 128x160 / 192x208 / 128x160 / 32x64 / 24x64 / 64x56 (names abbreviated) | H100 bf16, torch 2.15+cu132 | (1224,2560,2048) 19.1 µs / (1224,2048,2048) 16.1 / (1224,32768,2048) 271.8 / (1224,2048,16384) 127.6 / (50,2560,1024) 4.6 / (50,1024,2048) 5.5 / (50,8192,1024) 10.8 | 130 / 128 / 1026 / 128 / 80 / 43 / 128 | https://github.com/NVIDIA/TensorRT/issues/4955 |
| nvjet split-K + reduce | H100 bf16 | (50, 1024, 4096): 7.27 + 1.85 µs | n/a | same |
| `nvjet_sm90_tst_64x8_64x16_4x2_h_bz_splitK_TNT` | H100 SXM5 | grid (8,12,1), block 384, 164,292 B smem, 168 regs | 96 | https://github.com/accel-sim/accel-sim-framework/issues/561 |
| `nvjet_sm90_tst_{64x8_64x16_4x2_h, 128x16_64x11_4x1_v, 128x8_64x12_4x1_v, 64x16_64x16_4x1_v_splitK}_bz_TNT` | H100 | Qwen2.5-0.5B o/gate-up/down | n/a | https://github.com/DGK1105/accelsim-llm-perf-power |
| `nvjet_sm90_tst_64x8_64x16_2x2_h_bz_TNT`, `nvjet_sm90_tst_64x16_64x16_2x1_v_bz_TNT` | H200 | DeepSeek-R1 serving, 3.9 / 3.4 µs | n/a | https://github.com/SemiAnalysisAI/InferenceX/issues/1004 |
| `nvjet_tst_256x128_64x4_1x2_h_bz_coopA_NNT` | H100 | JAX | n/a | https://github.com/NVIDIA/JAX-Toolbox/pull/2428 |
| `nvjet_hsh_384x8_64x4_2x1_v_bz_TNT` (fp16) | H100 | LM head m=512,n=128256,k=16384 (frame as reported) | n/a | https://forums.developer.nvidia.com/t/instruction-count-calculation-hgmma-64x8x16-f32/349777 |
| non-nvjet: `sm90_xmma_gemm_bf16bf16_bf16f32_f32_tn_n_tilesize64x64x64_warpgroupsize1x1x1_execute_segment_k_off_kernel__51_cublas` | H100 PCIe | pre-nvjet cuBLAS | n/a | https://github.com/accel-sim/accel-sim-framework/issues/584 |
| `gemmSN_TN_kernel` | H200 | strided-batched skinny bmm, N=8 | n/a | https://github.com/pegainfer-project/pegainfer/issues/310 |

Further sm90 names (192x96_64x5_4x1, 128x128_64x6_2x1, coopA/coopB variants, the hsh 192x192 and 128x128 splitK) are in the .py with their URLs.

**Patterns, from these few points only:** **(L)**

- The token tile tends to be just ≥ M at decode sizes (M=1→8, M=50→56 or 64, M=32→32).
- At M=1224 the tile is chosen so CTAs ≈ 128-130 (≤ 1 wave of 132) rather than many waves.
- Split-K appears with small M, small N (≈1–2.5k) and larger K.
- 4x1/4x2 clusters along the out-feature side dominate at decode.

---

## 5. Split-K, reduction kernels, small M

- **Two launches.** A split-K nvjet launch is followed by `cublasLt::splitKreduce_kernel`, so a CUDA graph carries 2 kernels for such shapes. **H** (TensorRT#4955; DGK1105 profile; arXiv 2609.11356 "followed by one splitKreduce launch")
  - LT13103 contains 128 bf16 instantiations of `cublasLt::splitKreduce_kernel<32,16,int, {float|bf16 partials}, bf16, float, bf16, ...>` (`c++filt` over `lt13103.syms`). Both fp32-partial (COMPUTE_TYPE) and bf16-partial (OUTPUT_TYPE) reductions therefore exist for bf16 output. **H**
- **Split-K needs workspace.** "The workspace is where split-K writes its partial results", and "a zero-size workspace keeps cuBLASLt whole" (arXiv 2609.11356). Torch's 32 MiB bounds `splitK·M·N·4 B` for fp32 partials: at M·N = 1M elements, at most 8 splits. **H** (needs workspace); **M** (the bound formula assumes COMPUTE_TYPE scheme)
- In 2609.11356, nvjet split-K is cuBLASLt ALGO_ID 66; ALGO_ID 23 on H100 was a CUTLASS kernel. Split-K counts observed: 9 (K=8648). **M**
- **cuBLAS docs.** "Some GEMM algorithms split the computation along the dimension K to increase the GPU occupancy ... summed deterministically" (cuBLAS docs, results reproducibility). **H**
- **GEMV / gemmSN for small M.** **H** (kernels exist); **M** (H200 F.linear behaviour); **unknown** (exact switch-over)
  - LT13103 contains bf16 `internal::gemvx::kernel` (192 instances), `gemv2N/gemv2T`, `gemvNSP`, `gemmSN_NN/TN` (bf16) and `gemmk1_kernel` instances.
  - For **H200 F.linear with M=1**, every public profile shows an **nvjet** kernel (64x8 at N=2048; 512x8 at N=248320), not gemv.
  - PyTorch's `lie_to_cublaslt` comment shows cuBLASLt does pick GEMV for n==1 on sm≥100 (`CUDABlas.cpp:551`).
  - gemmSN appeared on H200 only for strided-batched skinny bmm (pegainfer#310).
- **Wave quantization.** H200 has 132 SMs.
  - The heuristic reports `wavesCount` (§2).
  - arXiv 2609.12923 (vLLM on H100 NVL) reports decode QKV grids of 96, 132 and 80 CTAs, and says the nvjet heuristic "optimizes throughput rather than wave fill alone" (via the research sweep; not re-opened). **M**
- **CUTLASS stream-K as an open analogue, not cuBLAS.** Stream-K covers the first two waves when the tail is partial. Its heuristic "prefer[s] data-parallel decomposition if ... the tail wave is more than half full", needs ≥ `min_iters_per_sk_unit_ = 8` K-iterations, and picks split-K when `sk_units % sk_tiles == 0` (CUTLASS `include/cutlass/gemm/kernel/tile_scheduler_params.h:467,1066-1111,911-921`). Raster "Heuristic": `AlongM if tiles_n > tiles_m else AlongN` (:337-343). **H** that this is CUTLASS's rule; no evidence that cuBLAS/nvjet uses it.

---

## 6. Selection heuristics: what is known

- **(H)** `cublasGemmEx` with the default algo applies cuBLAS heuristics (cuBLAS docs). Torch's Lt path takes heuristic result #1 (`CUDABlas.cpp:559-581`), with no autotuning by default.
  - cuBLAS 13.0 added opt-in autotuning, in which "the library benchmarks a selection of available algorithms internally" (CUDA 13.0 release notes, via the research sweep). Torch does not enable it in the files read. **M**
- **(H)** nvMatmulHeuristics "powers some of the cuBLAS heuristics" (https://docs.nvidia.com/cuda/nvidia-matmul-heuristics/).
  - NVIDIA blog: with nvMMH picking 16 candidates, CUTLASS reaches 96% of peak on Llama-3-405B shapes on H100 (https://developer.nvidia.com/blog/improving-gemm-kernel-auto-tuning-efficiency-on-nvidia-gpus-with-heuristics-and-cutlass-4-2/, from a search summary; not opened).
- **(M)** The heuristic depends on (shape, layout, dtypes, alignment prefs, workspace limit, SM count target) and is cached (`CUBLASLT_HEURISTICS_CACHE_CAPACITY`). The decision changes across cuBLAS versions; pytorch#161134 was fixed by a heuristics update in CUDA 13.0 U2. So **vLLM 0.24/0.25 and SGLang 0.5.14 (cuBLAS 13.1.0.3) and vLLM 0.30/0.31 and SGLang 0.5.20/21 (13.1.1.3) and TRT-LLM rc20/rc29 (13.2.x / 13.7.x) may pick different kernels for the same shape.**
- **(M)** arXiv 2609.11356 treats cuBLAS's per-shape choice as "a closed cost model" with finitely many answers, and reconstructs (SM, shape) → numerical descriptor tables for H100. The tables cover numerics only (k-splits, partial dtype), not tile/cluster.
- The arXiv papers named in the task:
  - 2605.20799 decodes only the tile/CGA from the name and has no kernel table.
  - 2609.12923 names an `nvjet_hsh_*` family for bf16. That contradicts the explicit `tst`=bf16 evidence and is likely a slip. **M**

---

## 7. nvMatmulHeuristics (header `NVMMH:nvidia/nvMatmulHeuristics/include/nvMatmulHeuristics.h`, v0.2.1.3)

- **Problem** `nvmmhMatmulProblem_t {M, N, K, batchSize, matmulLayout}` (:271-277). Layout enum: NN/NT/TN/TT × row/col major (:249-258). **H**
- **Config** `nvmmhKernelConfiguration_t` (:283-292). **H**
  - `cta[3]` (M,N,K), `warp[3]`, `instr[3]`, `splitK` ("1 means no split-k").
  - `loadStages`, `gridSwizzle` ("Matches CUTLASS, nvFuser and Triton definition").
  - `ctaOrder` ("0=row major. 1=col major. Row major means that `TilesN` is mapped onto gridDim.x").
  - `cluster[2]` (clusterDim.x, y).
- **Split-K kinds** (:455-461): NONE, IN_PLACE, OUT_OF_PLACE, STREAM_K, SEGMENT_K. **H**
  - "SEGMENT_K" matches `execute_segment_k_off` in sm90_xmma cuBLAS kernel names (accel-sim#584). **M**
- **Backends/targets**: GENERIC, NVFUSER, CUTLASS, TRITON, CUTLASS3 (:409-419). Backend properties include `HAS_COL_MAJOR_RASTER`, `SUPPORTS_CLUSTER_CONFIG`, `SPLIT_K_KIND`, `CTA_SWIZZLER_BUILTIN_KIND`, `WORKSPACE_SIZE`, `SUPPORTS_ODD_CLUSTER_N`, `EPILOGUE_REGISTERS`, `CTA_TILE_{M,N}_DIV_REQUIREMENT`, `SMEM_CARVEOUT_SIZE` (:480-507). **H**
- **GPUs** include `NVMMH_NVGPU_H200_SXM = 9003` (:365). **H**
- **Flags** (:638-650): `PERF_MODEL_BASED_AUTO_TUNING`, `REFINE_CANDIDATES_USING_TIMING_MODEL`, `MAFI_SEEDS` ("explores more CTA tile size candidates"), `USE_PROBLEM_ROUNDING`. **H**
- **Metrics** (:1049-1065): runtime, L2 hit rate, compute/load/store seconds, GMEM/L2/SMEM bytes, "static latencies (kernel launch, split-k, etc)", energy. This shows the internal analytic model is roofline + L2 + fixed latencies. **H** (field list); **M** (the model reading)
- **Precision strings** (:688-767): `TST` means bf16 A/B, fp32 compute, bf16 C/D. **H**
- **Sample outputs** (CLS `nvMatmulHeuristics/README.md`). The selection is split-K-heavy when MN is small relative to SMs. **H**
  - Sample 1: split-K 108/54/27 chosen on A100 for a 128-tile problem.
  - Sample 2: tall-skinny `M=18080,N=16,K=18080` gets `CTA 128 16 128`.
  - Sample 4: 1024x2048x4096 NN gets `CTA 128x128x32, 8 stages, cluster 1x1`.
- **Cannot be run here** (Linux .so). Running `nvMatmulHeuristicsGetGemmConfig("TST", target=GENERIC/CUTLASS3, H200_SXM, TN)` on Linux would give the closest public proxy of cuBLAS's candidate list. That is a recommended next step. **H** (that it was not run)

---

## 8. CUTLASS design (hierarchy, pipelining, split-K vs sliced-K, epilogue)

- **Blog** (https://developer.nvidia.com/blog/cutlass-linear-algebra-cuda/, 2017 preview; its own update note says CUTLASS 1.0 "has changed substantially"). **H**
  - Decomposition into "thread block tiles, warp tiles, and thread tiles".
  - "software pipelining" and "double buffering at each level", where "the cost for double buffering is twice the shared memory capacity and twice the number of registers".
  - "larger tiles yield more opportunity for data reuse", while "physical capacities of the SM register file and shared memory limit the maximum tile size" and "high demand of on-chip storage limits occupancy".
  - An epilogue functor fuses elementwise ops.
  - "CUTLASS C++ achieves within a few percent of the performance of the hand-tuned assembly kernels in cuBLAS" (V100). cuBLAS kernels are hand-tuned assembly, which on Hopper now means nvjet-emitted SASS (§3.1).
  - Talk: GTC 2018 S8854 (http://on-demand.gputechconf.com/gtc/2018/presentation/s8854-cutlass-software-primitives-for-dense-linear-algebra-at-all-levels-and-scales-within-cuda.pdf).
- **CUTLASS `media/docs/cpp/efficient_gemm.md`** (v4.7.1). **H** (CUTLASS); **M** as an analogue for cuBLAS.
  - **Split-K** (:169-200): "For small problems ... too few threadblocks". "Parallel reduction splitK" partitions K and "requires the execution of 2 kernels: partitionedK GEMM, and batched reduction". This matches cuBLAS's `splitKreduce`.
  - **Sliced-K** (:202-219) targets "smaller M and N dimensions, but large K" by splitting CtaTileK across warps, with an intra-CTA reduction (no extra kernel).
  - **Rasterization/swizzle** (:157-165): it improves L2 reuse.
  - **Hopper**: warp-specialized producer (TMA) and consumer warpgroups. **Persistent cooperative**: "two consumer warp groups cooperating on the same output tile by splitting the tile in half across the M dimension". **Ping-pong**: consumers on different tiles, overlapping the epilogue (:222-246).
  - Cooperative requires CTA-M % 128 == 0 (`sm90_utils.py:408-410`). The `.py` uses this for `coop_allowed`.
- **Constraints the .py applies.** **M**
  - The WGMMA side is a multiple of 64 and the other side a multiple of 8 ≤ 256.
  - Accumulator tile ≤ 256×160 (largest observed 192×208).
  - BK = 64.
  - Stages chosen by a smem fit.
  - Cooperative needs ≥128 on the 64-multiple side.
  - Split-K adds a reduce kernel and needs fp32 workspace ≤ 32 MiB.
  - Sliced-K is internal to a CTA, does not change launch structure, and is not modelled.

---

## 9. Open reimplementations / models

- No public reimplementation of cuBLAS's sm90 selection was found. **M**
  - A web sweep found none.
  - The PyTorch maintainers' position is that the choice is internal ("cuBLAS selects the fastest kernel for the given workload via its heuristics").
- Closest proxies **(H)**:
  1. nvMatmulHeuristics (§7), which per NVIDIA powers part of cuBLAS heuristics.
  2. CUTLASS's stream-K/raster/swizzle heuristics (§5), an open analogue.
  3. arXiv 2609.11356's black-box reconstruction of numerical descriptors.
- Inductor and Triton benchmark-autotune their own kernels against aten/cuBLAS, so they do not model cuBLAS. AIConfigurator and AISimulate use measured tables. **M**

---

## 10. What remains unknowable from public sources

1. The per-shape choice of tile, stages, cluster, raster, swizzle, coop/pingpong, split-K factor, reduction scheme and persistence, for any cuBLAS version. Without the closed heuristic (or a Linux GPU box running `cublasLtMatmulAlgoGetHeuristic` / nsys) it cannot be derived. The library's `CUBLASLT_HEURISTICS_LUT_FILE` hook and nvMMH internals are undocumented.
2. Whether nvjet sm90 kernels are **persistent** (grid = #SMs with an internal tile scheduler) or one CTA per tile. One data point (grid 8×12 = 96 CTAs for a split-K 64x8 kernel) looks non-persistent; 2609.12923 reports 132-CTA grids. Both may occur.
3. The exact meanings of `h/v`, `_algo2`, `ssched_`, `coopA` vs `coopB`, the third layout letter, and which cluster axis maps to which tile axis.
4. Which reduction scheme (INPLACE vs COMPUTE_TYPE vs OUTPUT_TYPE) a given split-K choice uses, and hence the exact workspace bound and whether a reduce kernel follows. Every observed nvjet split-K was followed by `splitKreduce`.
5. Whether H200 (132 SMs, 4.8 TB/s) heuristics differ from H100's for the same cuBLAS. The SM-count target is an input, so they likely do, but no H200-vs-H100 pairing is public.
6. Whether a GEMV/gemmSN path is ever taken for H200 F.linear at M=1..16 under cuBLAS 13.1–13.7. The kernels exist; no public H200 trace shows them for this call.
7. Kernel selection under the NGC builds (TRT-LLM rows): the exact cuBLAS build (13.2.x / 13.7.x by toolkit pin), and whether NGC torch changes `blasPreferredBackend`. Not determinable from the release notes.
8. Whether every image actually loads the pip `nvidia-cublas` rather than the base image's `libcublasLt` (vLLM/SGLang: same major, different minor possible).

---

## 11. What `cublas_bf16.py` provides

- `candidate_configs(M,N,K)`: vectorised (shapes × 6312 candidates).
  - The candidates cover tile (WGMMA-legal, orientation T/N), fitted stages, split-K ∈ {1,2,3,4,5,6,8,9,10,12,16,32} and a persistent flag.
  - Per shape it returns output tiles, CTAs, waves, wave efficiency, padding efficiency, K-iterations per split, fp32 workspace, extra reduce kernels and a validity mask (32 MiB workspace, ≥2 K-tiles per split).
  - Also returned: the cluster/raster/coop options (they do not change the CTA count) and the auxiliary families (gemv for M==1, gemmSN, xmma/cutlass when unaligned).
- `predicted_config(M,N,K)`: **only evidence-fixed fields**. These are the cuBLAS frame (m=N, n=M, k=K, 't','n'), API, beta=0, expected family (nvjet when K%8==0 and N%8==0), workspace, and the split-K→reduce-kernel rule. Tile, stages, cluster and split-K are `None`, by design.
- `guess_config(M,N,K)`: an **unvalidated** prior (wave × padding × K-loop score). It gets 2/7 tiles right on TensorRT#4955 shapes: it hits 256x96 and 64x56 and misses 128x160, 192x208, 32x64 and 24x64. Treat it as a structured prior to fit, not a prediction.
- `stages_for_tile`: `min(16, floor(212992 / ((Tm+Tn)·64·2)))`, which matches 19/20 named sm90 kernels. The miss is `hsh_192x192` (observed 3, fit 4). (`nvjet_tst_128x128_64x4_1x2_coopA` from nsys-ai#575 is a second known exception, not in the table.)
- `decode_nvjet_name`, `examples` (20 named kernels with URLs), `tile_only_examples` (TensorRT#4955) and `check_examples()`, which runs the decode, space-membership, stage-rule and guess checks.

## Round 2 (audit/audit_dense.json)

The audit marks every cuBLAS/cuBLASLt row UNVERIFIABLE: a closed heuristic picks the kernel. This
covers vLLM F.linear 0.24/0.25/0.30/0.31, sglang_torch_linear 0.5.14/0.5.20/0.5.21, and TRT-LLM
bf16/fp8 rc20/rc29.

In `breadth/lower_gemm.py`, every launch of a row without a source-lowered GEMM config now carries
guessed=1, including its quant and split-K launches. Its cite starts with "UNVERIFIABLE
(audit/audit_dense.json)", so these rows are scored separately. The medians did not change.
