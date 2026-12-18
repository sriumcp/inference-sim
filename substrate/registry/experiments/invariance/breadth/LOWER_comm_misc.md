# Breadth lowering, group comm_misc (comm/*, quantize/*, mlp/*, mhc/*), H200 SXM

Code: `lower_comm_misc.py` (`TABLES`, `LOADERS`, `selfcheck()`). Abbreviations: V = vllm-project/vllm,
G = sgl-project/sglang, T = NVIDIA/TensorRT-LLM, N = NVIDIA/nccl, DE = deepseek-ai/DeepEP@v1.2.1,
COL = aisimulate@8ae6b65 `python/aisimulate/collector`. Clones are under `$BLIS_INV_CACHE` (default
`~/.cache/blis-invariance`).

## Loading: three tables need `LOADERS`, not `common.load`

| table | problem | loader |
|---|---|---|
| comm/wideep_deepep_normal, comm/wideep_deepep_ll | no `latency` column: separate `dispatch_*`/`combine_*` µs columns | melt into one row per phase, `t = *_transmit_us` (normal) or `*_avg_t_us` (LL) × 1e-6. Normal drops `notify_us`, which is timed as a separate kernel. sglang/0.5.6.post2 normal also holds H100 rows; they are filtered out. |
| mlp/wideep_*_mlp | `avg_ms`, no `latency` | `t = avg_ms × 1e-3` |
| comm/moe_a2a | `latency` is **µs** (`== transmit_us`, COL/wideep/vllm/collect_moe_a2a.py:406, :664-688) | `t = latency × 1e-6` (common.load is 1000× too large) |

**run_breadth.py currently calls `common.load` for every table.** For these five keys it either
raises KeyError (not the ValueError it catches) or gets moe_a2a 1000× wrong. It needs
`lower_comm_misc.LOADERS` (or `lower_comm_misc.load`).

## How comm launches are represented

- `link_bytes` counts the bytes crossing the busiest NVLink **direction** of one GPU (the larger of
  egress and ingress), including protocol overhead on the wire: NCCL LL ×2, LL128 ×128/120.
- NVLS/multimem (NVSwitch SHARP) is counted at the GPU's own ports, the same way. With `ld_reduce`, every GPU sends its
  copy of the chunk to the switch and the reducer receives one reduced chunk. With `multimem.st`, the storer sends once and every
  other GPU receives once. This gives NVLS all-reduce (n+1)/n·S per GPU (a ring is 2(n-1)/n·S) and NVLS AG/RS (n-1)/n·S. The switch's
  replication and reduction cost nothing in this model.
- `link_steps`: one-shot = 1, two-shot = 2, ring AR = 2(n-1), ring AG/RS = n-1, NVLS AR = 2,
  NVLS AG/RS = 1, alltoall = 1, DeepEP LL = 2, DeepEP HT = 1 + ceil(T / (channels·chunk)).
- `hbm_bytes` is this GPU's local DRAM traffic (its buffer read by local and peer SMs, plus local writes).
  Remote bytes go only in `link_bytes`.
- Inter-node RDMA bytes appear only in the sglang 0.5.6.post2 DeepEP rows with node_num>1. They are folded into
  `link_bytes` × (450 GB/s NVLink per direction / 50 GB/s CX7 400G NIC) = ×9 (guessed=1).

## comm/custom_allreduce (bf16, `message_size` = elements)

Shape: `[1,size]` if size ≤ 4096, else `[size/4096, 4096]` (COL/network/collect_all_reduce.py:get_input_shape_and_comm_size).

**Timing.**
- Graph rows: 5 all-reduces captured in one CUDA graph, time per call → graph=1, input buffers
  registered (no copy).
- Eager rows: `tensor_model_parallel_all_reduce(input.clone())` per call → a clone launch, plus the
  unregistered-input copy into the IPC buffer, plus the kernel, all eager (graph=0).

**vLLM.** Dispatch order (cuda_communicator.py `all_reduce`): FlashInfer AR (only from 0.31) → custom AR → torch symm-mem → pynccl.
- Custom AR is used iff S < min(8 MiB, CUSTOM_ALL_REDUCE_MAX_SIZES["9.0"][n] = 64M/32M/–/256K for
  n = 2/4/8) (V@v0.24.0:vllm/distributed/device_communicators/all_reduce_utils.py:31-37, custom_all_reduce.py:230-245).
- Kernel (V@v0.24.0:csrc/custom_all_reduce.cuh:529-600; v0.31.0 :238-306): blocks = min(36,
  ceil(numel/8/512)), 512 threads. 1-stage if n==2 or (n≤4 and S<512 KB) or (n≤8 and S<256 KB), else 2-stage.
  - 1-stage: link (n-1)S, steps 1.
  - 2-stage: 2(n-1)/n·S, steps 2.
- Symm-mem (S < 64M/32M/64M): copy-in, `multimem_all_reduce_` for n∈{4,6,8} on 9.0 (two-shot for n=2), copy-out
  (symm_mem.py:117-156). The multimem kernel structure is guessed.
- 0.31: `VLLM_ALLREDUCE_USE_FLASHINFER` defaults to 1 (envs.py:1915). Backend auto → mnnvl. The sm90
  max is 64M/2M/0.5M for n = 2/4/8 (compilation/passes/fusion/allreduce_rms_fusion.py:104-109). It is one-shot iff S·n ≤ 1 MiB
  (flashinfer@v0.7.0.post1:flashinfer/comm/trtllm_mnnvl_ar.py:44-51). guessed=1: is_buffer_size_sufficient and the workspace-init outcome were not modelled.
- Otherwise: the NCCL model below.

**SGLang.**
- ≤0.5.10: legacy CustomAllreduce, max 8 MiB (G@v0.5.10:.../custom_all_reduce.py:54-67). Same kernel and
  thresholds as vLLM (sgl-kernel/csrc/allreduce/custom_all_reduce.cuh:417-480).
- ≥0.5.14: CustomAllReduceV2 is the default (environ.py:624).
  - H200 table (custom_all_reduce_v2.py:211-219): n=8 push/pull 160K/160K, n=4 384K/256K, n=2 2M/∞.
  - Max size is 16 MiB pull. One-shot push → one-shot pull → two-shot pull.
  - Kernel grid and the eager copy are guessed.
- Above max: pynccl. The collector disables symm-mem and mscclpp.

**TRT-LLM** (also the `sglang/0.5.6.post2 TRTLLM` rows, whose values are identical to trtllm/1.2.0rc5).
- AUTO: NCCL if S > 64 MiB (customAllReduceUtils.h:37-49). Otherwise the SM90 lookup table
  [log2(tp)-1][log2(hidden)-7][log2(tokens)], fusion NONE (customAllReduceUtils.h:89-176,
  values 4=ONESHOT 5=TWOSHOT 0=NCCL, enum customAllReduceKernels.h:53-64). Out of range → NCCL.
- The table was read at v1.3.0rc20 only, so other versions are guessed=1.

## comm/nccl (nccl-tests; `message_size` = total bytes / elem size)

nccl-tests uses `-n iters -c 0` back-to-back, so it is GPU-bound and graph=1 (host enqueue assumed hidden).

The algorithm/protocol choice is the argmin of lat + nBytes/busBw over NCCL's own tables:
- Source: N@v2.26.2-1:src/graph/tuning.cc (baseLat :128-131, NVLINK hwLat :140-142, Hopper llMaxBw/LL128/tree caps,
  busBw/latency formulas :240-330).
- NVLS is off for ≤2 GPUs (src/transport/nvls.cc:157).
- Alltoall is P2P, LL when per-peer bytes ≤ 16 KiB.

What is **guessed**:
- The graph-search result is not computed: nChannels·bwIntra = 16×20 GB/s (search.cc:918, topo.h:17), and grid = 16.
- The same model is used for 2.23, 2.29 and 2.30.7 (only 2.26.2 was read).

The resulting choice is ring LL for small messages and NVLS for large ones on 4 and 8 GPUs (crossover about 1 MB for 8-GPU AR). The data is consistent with NVLS:
1 GiB AR on 8 GPUs gives busbw 460 GB/s, which a ring cannot reach on 450 GB/s links.

## comm/moe_a2a, wideep_deepep_normal, wideep_deepep_ll (DeepEP, intranode unless node_num>1)

**HT (normal)** (DE:csrc/kernels/intranode.cu:480-504, deep_ep/buffer.py:220-270):
- Kernel: grid = num_sms (768 threads), channels = num_sms/2, chunk 6 (dispatch) or 4 (combine) at 8 ranks.
- Each token goes once per distinct remote rank.
- Payload: dispatch fp8 H + H/128·4 + topk·12, combine 2H.
- Expected distinct ranks assume uniform routing (grouped top-k is ignored, guessed).

**LL** (DE:csrc/kernels/internode_ll.cu:351-390, 932-940):
- Kernel: grid = ceil(E/ceil(E/132)).
- One message per (token, expert): dispatch H+H/128·4+16 (fp8), combine 2H.
- Payload sizes are confirmed by the table's bandwidth columns: 2128 and 4096 B/selection at H=2048.

**Timing.**
- wideep_*: DeepEP tests via bench_kineto, i.e. kernel time only → graph=1.
- moe_a2a: CUDA events around eager prepare/finalize (COL/wideep/vllm/collect_moe_a2a.py:610-664) → graph=0. HT dispatch also adds
  get_dispatch_layout and notify_dispatch (1+R CTAs).
- The host busy-wait of HT dispatch is not represented.

## quantize/scale_matrix and computescale

CUDA graph, warm L2. No L2 residency is modelled, so hbm = compulsory bytes.
`computescale = max(0, dynamic − static)` is a difference, not a kernel. It is lowered as the extra work, and zero rows are
dropped by the loader.

**vLLM.**
- static_scaled_fp8_quant: grid M, 256 threads, read 2MK, write MK (V@v0.24.0:csrc/libtorch_stable/quantization/w8a8/fp8/common.cu:305-330).
- Dynamic per-token: grid M, min(K,256) threads, 2 passes over the row plus a BlockReduce (:138-180, :393-420).
  The extra work is a second L2 read plus the scale write (guessed).

**TRT-LLM.**
- Static: vectorised scaleMatrix, grid = min(ceil(MK/8/256), 65536) (T@v1.3.0rc20:cpp/tensorrt_llm/common/cudaFp8Utils.cu:34-45, 149-170).
- Dynamic per-tensor: memset + computeFP8QuantizeScale grid 1024×1024 with an atomicMax per CTA (dep=1), then the same scaleMatrix
  (:356-420, :536-545). Not guessed.

**SGLang** (all guessed).
- Static: 4 eager torch elementwise ops in the graph (div, clamp, to(fp8), copy_; COL/sglang/collect_computescale.py:21-24),
  each with grid ceil(N/512), occ 16.
- Computescale: sgl_per_token_quant_fp8 minus those 4 ops. Only the per-token kernel is emitted.

## mlp/wideep_context_mlp, wideep_generation_mlp (sglang 0.5.6.post2, DeepSeek-V3 shared expert)

No collector exists in the repo (op_backend_facts.yaml:4180 says "unverified"). The assumed sequence is all guessed=1, eager:
per-token-group fp8 quant → DeepGEMM gate_up (N=4096, K=7168) → silu_and_mul → quant → DeepGEMM down (N=7168, K=2048).
GEMM configs come from `../lowering/deepgemm_fp8_block.configs(..., "sglang/0.5.14")` (the nearest pinned ref).

## mhc/mhc_module (num_sites copies per row, CUDA graph)

Source for vLLM 0.24-0.30 (not guessed): V@v0.24.0:vllm/model_executor/kernels/mhc/tilelang.py:160-258, 303-325; tilelang_kernels.py:31-54, 55-100, 482-505.
- **pre** = 2 launches:
  - DeepGEMM `tf32_hc_prenorm_gemm` [T, 4H]×[24, 4H]^T, block_m 64, split-k = compute_num_split. Bytes: residual
    plus fp32 fn; the fn read dominates at small T.
  - `mhc_pre_big_fuse`: grid T, 96 threads, 20 Sinkhorn iterations on a 4×4 matrix, weighted sum of the residual.
- **post** = 1 launch: grid T, 128 threads, reads 4H+H, writes 4H.

Guessed=1 variants, with the same structure assumed:
- SGLang tilelang.
- TRT-LLM: pre_fma → CUDA-core FLOPs; dg_nosplit → split 1.
- vLLM 0.31 GLM:
  - fused_post_pre[fused_post_gemm] (T ≤ 32) = fused post+GEMM plus big_fuse.
  - [post+prenorm_gemm] = post + GEMM + big_fuse.
  - expand/contract = copies of (1+hc)·H·2 bytes per token.

## Self-check (full data, PRIOR_MU, "waves")

Every row has at least one launch and all fields are finite. Medians of measured/predicted:
- **custom_allreduce:** 0.33-0.85; p10 about 0.3.
- **nccl:** AG/RS/AR 0.44-0.55, alltoall 0.94, torch.distributed 0.75.
- **moe_a2a:** HT 0.49-0.71, LL 1.1-2.3 (TRT-LLM LL dispatch 2.3, p90 3.5).
- **deepep_normal:** 0.68-1.06 (p90 2.2-2.9).
- **deepep_ll:** 0.52-0.77.
- **scale_matrix:** 0.39-0.56.
- **computescale:** vLLM 0.33, TRT-LLM 0.58-0.66, SGLang 0.02-0.07 (17 non-zero rows; the measured quantity is a difference).
- **mlp:** 0.54.
- **mhc:** 0.89-1.2 for every variant.

Structural reasons predictions run high (no tuning was done):
- The link_bw prior is 150 GB/s; large messages achieve about 260-340 GB/s by this byte accounting.
- Every NCCL ring hop is priced at link_alpha (3 µs prior), but NCCL's own LL hop latency is 0.6 µs, so small ring rows are over-predicted. The schema has no
  protocol-dependent step cost.
- Each computescale "difference" launch still pays t_launch + c_cta.
