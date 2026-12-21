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

## Topology of the measured systems

All collections in these tables were measured on one HGX H200 SXM system type (aisimulate `systems/h200_sxm.yaml`). Sources:
- Per node: 8 GPUs (`num_gpus_per_node: 8`). Intra-node bandwidth 450 GB/s per GPU per direction (`intra_node_bw`).
  This is NVLink4, 18 links per GPU, through 4 third-generation NVSwitch chips (NVIDIA HGX H200 datasheet / DGX H200 user guide).
- NVLS (NVSwitch SHARP multicast and ld_reduce) is available on gen-3 NVSwitch. NCCL enables it for more than 2 GPUs (N:src/transport/nvls.cc:157).
- NICs: `inter_node_bw: 50e9` per GPU, "1:1 CX7 NDR 400Gb/s" (h200_sxm.yaml:18). The collector's Slurm script binds one HCA per GPU
  (COL/network/slurm/slurm_nccl_test_1node4gpu.sh:21 `NCCL_IB_HCA=mlx5_0,mlx5_1,mlx5_4,mlx5_5`). That gives 8 NICs per node, 1 per GPU.
- PCIe 5.0 x16, 64 GB/s (`pcie_bw`).
- Rail-optimised fabric: **assumed** (DGX SuperPOD reference architecture). Nothing in the collector states it, so it is guessed=1.

| collection | GPUs used | nodes | tiers exercised |
|---|---|---|---|
| comm/nccl 2.23 / 2.26.2 / 2.29.2, torch 2.30.7 | 2, 4, 8 (`-g`/`-t num_gpus`) | 1 | NVLink; NVLS for n>2 |
| comm/custom_allreduce vllm/sglang/trtllm | 2, 4, 8 (torchrun) | 1 | NVLink; NVLS for symm-mem multimem / FI mnnvl |
| comm/moe_a2a vllm 0.24, trtllm 1.3.0rc11 | EP 8 (`node_num 1`) | 1 | NVLink, PCIe (host-mapped counters) |
| comm/wideep_deepep_* sglang 0.5.12 | EP 8 | 1 | NVLink |
| comm/wideep_deepep_* sglang 0.5.6.post2 | EP 8/16/32/64 (`node_num` 1/2/4/8) | **1-8** | NVLink + RDMA (one rail per GPU) |

Only the sglang 0.5.6.post2 wideep rows with node_num>1 are multi-node.

## How comm launches are represented (SCHEMA.md "Topology")

- `link_bytes` counts unicast NVLink bytes in the busiest **direction** of one GPU (the larger of egress and ingress), including wire overhead: NCCL LL ×2, LL128 ×128/120.
- `nvls_bytes` counts NVSwitch multicast or in-switch reduction traffic at the GPU's own ports. It never goes in link_bytes.
  - With `ld_reduce`, every GPU sends its copy of the chunk and the reducer receives one reduced chunk.
  - With `multimem.st`, the storer sends once and every other GPU receives once.
  - This gives NVLS AR (n+1)/n·S, NVLS AG/RS (n-1)/n·S, and multicast one-shot (n-1)·S.
- `link_steps` counts dependent round trips:
  - one-shot 1, two-shot 2;
  - NCCL hops × HOP_RT (LL and LL128 = 1, since flags travel with the data; Simple = 2, data plus a credit/flag round trip);
  - DeepEP LL 2; DeepEP HT 1 + chunks per channel.
- `net_bytes`/`net_steps` hold per-rail RDMA bytes and round trips. There is no fold into NVLink.
- `comm_sms` is the number of SMs driving the transfer:
  - NCCL: CTAs after channel trimming;
  - custom AR: blocks;
  - DeepEP: `num_sms` / the `sms` column (HT), or the LL grid.
- `hbm_bytes` is this GPU's local DRAM traffic. No tier gets a software-specific coefficient.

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
  - 1-stage: link (n-1)S, steps 1, comm_sms = blocks.
  - 2-stage: 2(n-1)/n·S, steps 2, comm_sms = blocks.
- Symm-mem (S < 64M/32M/64M): copy-in, `multimem_all_reduce_` for n∈{4,6,8} on 9.0 (two-shot for n=2), copy-out
  (symm_mem.py:117-156). The multimem AR goes to nvls_bytes; two-shot goes to link. The kernel structure is guessed.
- 0.31: `VLLM_ALLREDUCE_USE_FLASHINFER` defaults to 1 (envs.py:1915). Backend auto → mnnvl. The sm90
  max is 64M/2M/0.5M for n = 2/4/8 (compilation/passes/fusion/allreduce_rms_fusion.py:104-109). It is one-shot iff S·n ≤ 1 MiB
  (flashinfer@v0.7.0.post1:flashinfer/comm/trtllm_mnnvl_ar.py:44-51). The multicast goes to nvls_bytes, and comm_sms = SM count. guessed=1: is_buffer_size_sufficient and the workspace-init outcome were not modelled.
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

nccl-tests runs back-to-back (`-c 0`), so it is GPU-bound and graph=1. All lowering is in `nccl_graphs`/`nccl_choose`/`nccl_launch`. The constants below are identical at
2.23.4, 2.26.2, 2.29.2 and 2.30.7 (checked in N at each tag). Cites are templated with the collection's version.

**Graph search** (intra-node, no NET):
- SM90 NVLink bandwidth is 20.6 GB/s per link × 18 links (topo.h:17). Speed array {60,50,40,30,24,20,...} (search.cc:918).
- Ring:
  - The search reaches 6 channels at speed 60.
  - ncclTopoDupChannels doubles this to 12 × 30 (search.cc:897-910).
  - connect.cc:452 doubles nChannels again, giving **24 CTAs**.
- NVLS:
  - Channels min = max = min(32, n) when there is no NET (search.cc:975-982), with bw scaled by n/(n-1) (:1011). That is 8×50 at n=8 and 4×60 at n=4.
  - The kernel runs `nvlsChannels` = NVLS_NCHANNELS_SM90 = **16 CTAs** (nvls.cc:144,176).
- These are not the old 16 × 20 GB/s.

**Tuning** (tuning.cc):
- Latency tables:
  - baseLat: Tree {6.8,14,8.4}, Ring {6.6,14,8.4} µs.
  - NVLink hwLat: Tree {.6,1.25,4}, Ring {.6,1.9,3.4}; NVLS 25.
- Bandwidth adjustments:
  - Ring: LL ×0.5, capped by Hopper llMaxBw 141; LL128 ×0.92, capped at 36.7 per channel.
  - Tree: AR ×0.92 (38.7 per channel); LL /3.8; LL128 ×7/9.
- busBw ratios: ring n/nsteps, NVLS AR 5/6, tree 0.5.
- The choice is the argmin over (algo, proto). Tree/NVLS-tree/CollNet are never selected single-node (no NET, no CollNet), but they remain in the argmin.

**Channel trimming** (enqueue.cc:1734-1770):
- `while nBytes < nc·nt·thr: nc--`, with thresholds LL 8 (×nRanks for ring LL), LL128 8, Simple 64 B/thread (device.h:37-39).
- Max threads: LL 512, LL128 640, Simple 512.
- comm_sms = the trimmed CTA count.

**Bytes and steps:**
- Ring AR: 2(n-1)/n·S·wire to link_bytes; steps 2(n-1)·HOP_RT.
- Ring AG/RS: (n-1)/n·S·wire; steps (n-1)·HOP_RT.
- NVLS: nvls_bytes as above; steps 2 (AR) or 1 (AG/RS) × HOP_RT.
- Alltoall: P2P, LL when per-peer bytes ≤ 16 KiB; steps 1.

The tuning model picks ring LL for small messages and NVLS for large ones (n=4, 8). A 1 GiB AR on 8 GPUs measures busbw 460 GB/s, which a ring cannot reach on 450 GB/s links, so the NVLS choice is consistent with the data.

What is still guessed:
- The NVLS kernel's internal round trips.
- That per-channel caps are applied before the n/(n-1) scaling.
- `tuner` plugins / env overrides are assumed absent.

## comm/moe_a2a, wideep_deepep_normal, wideep_deepep_ll (DeepEP v1.2.1)

**HT (normal)** (DE:csrc/kernels/intranode.cu:480-504, internode.cu; deep_ep/buffer.py:233-270 config table):
- Kernel: grid = `sms` column (or num_sms), 768 threads → comm_sms = sms. Channels = sms/2.
- Chunk sizes by rank count:

  | ranks | dispatch nvl chunk | dispatch rdma chunk | combine nvl chunk | combine rdma chunk |
  |---|---|---|---|---|
  | 8 | 6 | - | 4 | - |
  | 16 | 36 | 20 | 4 | 12 |
  | 32 | 32 | 32 | 1 | 8 |
  | 64 | 20 | 28 | 1 | 20 |

- Payload per token: dispatch fp8 H + H/128·4 + topk·12; combine 2H.
- Intranode: each token goes once per distinct remote local rank → link_bytes.
- Internode:
  - Each token goes once per distinct remote node: net_bytes = T·k_nodes·(nodes-1)/nodes·payload on this GPU's rail.
  - net_steps = 1 + rdma chunks per channel.
  - Then an NVLink forward to the local experts' ranks → link_bytes.
- Routing:
  - DeepEP tests use uniform random top-k intranode. test_internode limits each token to `num_topk_groups` nodes; k_nodes = min(nodes, 4) is guessed, since the default is None.
  - moe_a2a (vLLM collector, collect_moe_a2a.py:560-600) applies the model's grouped top-k. DeepSeek-V3/R1 (H 7168, E 256, k 8) uses n_group 8, topk_group 4 (model configs). Distinct ranks are computed under that grouping.

**LL** (DE:csrc/kernels/internode_ll.cu:351-390, 932-940):
- Kernel: grid = ceil(E/ceil(E/132)) → comm_sms.
- One message per (token, expert): dispatch H+H/128·4+16 (fp8), combine 2H. The table's bandwidth columns confirm this (2128 and 4096 B/selection at H=2048).
- Same-node peers → link_bytes, remote nodes → net_bytes; steps 2 per tier used.

**Timing.**
- wideep_*: bench_kineto kernel time → graph=1.
- moe_a2a: CUDA events around eager prepare/finalize (COL/wideep/vllm/collect_moe_a2a.py:610-664) → graph=0. HT dispatch also adds get_dispatch_layout and notify_dispatch (1+R CTAs).

**Host busy-wait (HT dispatch).** The CPU spins on the host-mapped `moe_recv_counter` until notify_dispatch writes it, then allocates the outputs (DE:csrc/deep_ep.cpp, intranode_dispatch). It is represented as follows:
- The notify launch carries pcie_bytes = R·4+8 and pcie_steps = 1 (the device→host counter write and the host's read round trip).
- The dispatch launch is graph=0, so it pays the full launch cost after the wait.
- The spin's extra host latency (polling interval, allocation) has **no field and is unrepresentable**.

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

## Self-check (full data, PRIOR_MU, "waves", topology schema)

Every row has at least one launch and all fields are finite. Medians of measured/predicted (p10-p90 in `selfcheck()` output):
- **custom_allreduce:** 0.49-0.96 (most 0.50-0.72). TRT-LLM 0.52-0.57.
- **nccl:**
  - AR 0.68; AG 0.82-0.87; RS 0.77-0.85.
  - alltoall 1.20-1.22 (now under-predicted).
  - torch.distributed AR 1.06.
- **moe_a2a:**
  - HT dispatch 1.12-1.18, combine 0.83-1.21.
  - LL 1.5-3.2. The worst is TRT-LLM LL dispatch at 3.17.
- **deepep_normal:** 1.48-1.56 at 0.5.12 (1 node); 1.23-1.32 at 0.5.6.post2 (1-8 nodes). p90 2-4.
- **deepep_ll:** 1.07-1.21 (p10-p90 0.89-1.58).
- **Non-comm tables** are unchanged:
  - scale_matrix 0.39-0.56;
  - computescale: vLLM 0.33, TRT-LLM 0.58-0.66, SGLang 0.02-0.07;
  - mlp 0.54;
  - mhc 0.72-1.45 (mostly about 0.96).

Structural unknowns (no tuning was done):
- LL dispatch/combine are under-predicted by about 2-3×. The likely causes are per-(token, expert) message issue cost and the recv-side polling in moe_a2a eager timing. The schema has no per-message cost apart from steps.
- The HT host spin is unrepresentable.
- The NVLS kernel's internal round trips and the internode `num_topk_groups` default are guessed.
- Rail-optimised fabric is assumed.
- NCCL alltoall's P2P channel count is guessed.

## Round 2

This round applies the audit FIX verdicts (`audit/AUDIT_moe_sparse_comm.md`). The runner already drops the EXCLUDE rows (eager custom all-reduce, moe_a2a, the 0.5.6.post2 TRTLLM row, dev-*). No collector source was run on a GPU, and no parameter was fitted to data.

### custom_allreduce

- **vLLM 0.31 (`VLLM_USE_NCCL_SYMM_MEM=1`), graph rows.** `all_reduce_symmetric_with_copy` runs in two steps:
  1. A `cudaMemcpyAsync` into the window.
  2. An NCCL 2.30.7 symmetric kernel. `symk_pick(n, S)` reproduces `ncclSymkPickKernel` and its sm90 cost model (`NVIDIA/nccl@v2.30.7-1:src/sym_kernels.cc:151-165,337-421,539-640`; `symmetric_sched.cc:86-160`). It chooses among AGxLL_R, AGxLLMC_R, RSxLD and RSxLDMC_AGxSTMC, with `comm_sms = nBlocks × busMultiplier`.

  The symm-mem gate is n=4: S≤16K or S≥512K; n=8: S≤16K or S≥128K. Otherwise the rows fall through to CA, then torch symm-mem, then pynccl.

  Multicast kernels carry `hbm_bytes=0`, because the DRAM traffic is initiated by the switch and is not SM loads. Without this, the per-SM DRAM cap would price the data a second time (4× over-prediction).

  FlashInfer MNNVL is kept as alt 1 with guessed=1. The `FI_MNNVL_ALLREDUCE_MAX_SIZE_MB` table at v0.31.0 has only sm103 keys, so sm90 uses the PassConfig default.
- **SGLang 0.5.20 CustomAllReduceV2.** `sgl20_pick` implements the graph heuristic, clipped to the 16 MiB workspace. It selects:
  - push (grid = num_sm) or pull (grid 64), both guessed=0;
  - 2shot multicast: copy-in (PDL memcpy) + MC kernel (grid 128//n, guessed=1) + copy-out;
  - otherwise in-place pynccl.
- **TRT-LLM 1.2.0rc5.** AUTO uses the 4-D table (Fusion=NONE) and a workspace limit of 16e6 bytes for n≤2 and 8e6 otherwise. guessed=0 for rc5 and rc20.

  The rc10 cite is marked UNVERIFIABLE and guessed=1.

### DeepEP (v1.2.1)

**Normal mode, SGLang 0.5.12.**
- Timing is eager: `utils.bench`, graph=0.
- Each row is lowered as a cached-notify kernel plus the main kernel:
  - dispatch notify: grid 1, 2 steps (`intranode.cu:130-161`).
  - combine notify: grid 1+ch, with a per-token `u_chain` (`intranode.cu:509-575`).
- The collector autotunes the chunk size, so the chunk grids become alts (min over alts).
  - intranode: dispatch 4..32 step 2, combine 1..16.
  - internode: nvl × rdma grids.

**Normal mode, SGLang 0.5.6.post2.** graph=1, and DeepEP is unpinned, so guessed=1.

**LL mode.**
- A non-split fused launch (`return_recv_hook=False`, bench_kineto) with graph=1.
- `deepep_ll_gdep` gives the per-message dependent round trips. These come from the partial round-1 patch, re-verified against v1.2.1.
- guessed=1 for 0.5.6.post2 and for multi-node rows.

**What was not ported from the round-1 partial patch:**
- The eager host_ops work, because those rows are excluded.
- The NCCL prologue `dep=3`, because it has no source.

### mlp (sglang 0.5.6.post2)

The DeepGEMM bundled in sgl-kernel 0.3.19 is `sgl-project/DeepGEMM@ffe2b6b9`. `get_best_config` (waves / last-wave utilisation) picks the block, grid = ceil(blocks / waves), multicast 2 for M≥512. graph=1.

Cites: AIC@85bee563e `collect_wideep_mlp.py:156-240`, `helper.py:162-280`.

### scale_matrix

Each collection now cites its own version.

The SGLang path is three PyTorch 2.11/2.13 TensorIterator kernels. Their launch geometry is 128 threads, 4–8 elements per thread, and grids of N/512 or N/1024:
- `div_bf16_by_fp32`
- `clamp_fp32`
- `to_fp8`

Each is followed by a memcpy (guessed=1).

### mhc

Each collection's lowering now follows its own engine at its own tag (`mhc_cite`):
- **vLLM 0.30.0 / 0.31.0.** Line ranges are repointed to those tags.
  - The 0.31 `norm=fused` rows (pre and fused_post_pre) use `mhc_pre_big_fuse_with_norm_tilelang` (`tilelang_kernels.py:299-353`). This adds:
    - 2 passes over H per token;
    - the norm-weight read;
    - a block-reduction chain.
  - `hc_expand` and `hc_contract` follow `layers/mhc.py:969-976`.
- **SGLang 0.5.14 / 0.5.21.** These follow SGLang's own `_mhc_pre_impl`:
  - `SGLANG_OPT_DEEPGEMM_HC_PRENORM` defaults to True.
  - `_compute_num_split_for_mhc_pre`.
  - `hc_pre` always passes the layer norm, so these are the `*_with_norm` big-fuse variants.
  - `mhc_post_tilelang` uses 128 threads.

  guessed changes 1 → 0.
- **SGLang 0.5.20.** Cites `sglang/kernels/ops/layernorm/mhc.py`. `hc_expand` is `x.repeat(1, n)`.
- **TRT-LLM rc20 / rc29** (`mhc_cuda.py`, `mhcKernels.cu`, identical tactic space). These are lowered from `MhcPreMappingRunner`. The autotuner picks the tactic, so every valid tactic of the recorded backend is an alt:
  - fma: `mhcGemmSqrsumFmaKernel<TN>`, grid (M, N/TN) × 256, CUDA-core FMA.
  - dg_splitk: DeepGEMM with `_DG_NUM_SPLITS=16`.
  - dg_nosplit: DeepGEMM with 1 split.

  In all three cases the GEMM is followed by `mhcBigFuse` (grid M × {128, 256, 512}). Post is the single `mhcPostMappingKernel` (grid B × 256).
- **Still guessed=1:** vLLM 0.31 and SGLang 0.5.20. The producing collector 572c7ba is unrecoverable, and the nearest is aisim@71650b7c8.

### Self-check

The check runs on the full data (audit EXCLUDE rows dropped), at PRIOR_MU, form "waves". problems = [].

Each table gives the median measured/predicted, before → after.

custom_allreduce:

| kernel_source | before | after |
|---|---|---|
| SGLang_CustomAllReduce_graph | 0.55 | 0.55 |
| TRTLLM | 0.54 | 0.54 |
| vLLM_custom_graph | 0.60 | 0.61 |

Per collection:
- vLLM 0.31: 0.51 → 0.48. At large S the ratio is 0.88 for n=4 and 1.1 for n=8.
- SGLang 0.5.20: 0.49 → 0.48.
- TRT rc5: unchanged, but the guessed share falls from 1.00 to 0.33.

DeepEP:

| table | before | after |
|---|---|---|
| wideep_deepep_ll | 1.16 | 0.92 |
| wideep_deepep_normal | 1.43 | 0.91 |

Per collection:
- normal 0.5.12: 1.52 → 0.89.
- normal 0.5.6.post2: 1.27 → 1.34.

mlp and scale_matrix:

| table / kernel_source | before | after |
|---|---|---|
| wideep_context_mlp | 0.54 | 0.92 |
| wideep_generation_mlp | 0.54 | 0.92 |
| scale_matrix/sglang | 0.54 | 0.50 |
| scale_matrix/static_scaled_fp8_quant | 0.52 | 0.52 |
| scale_matrix/torch_ops | 0.39 | 0.39 |
| nccl | 0.81 | 0.81 |

mhc_module:

| kernel_source | before | after |
|---|---|---|
| trtllm_mhc_pre_dg_splitk | 1.14 | 1.02 |
| trtllm_mhc_pre_fma | 0.78 | 0.71 |
| trtllm_mhc_post_mapping | 0.96 | 0.94 |
| sglang_tilelang_mhc_pre | 0.98 | 0.97 |
| sglang_tilelang_mhc_post | 0.96 | 0.96 |
| vLLM pre / post | 0.97–1.01 | 0.97–1.01 |
| expand / contract | 1.05–1.22 | 1.05–1.22 |

### Still unexplained

1. **Small-message all-reduce sits at about 0.5 in every engine.** The prior's per-step latency is systemic. No source-backed launch term accounts for it.
2. **TRT fma pre sits at 0.71.** The autotuned tile is unobserved, and the FMA K-loop's per-iteration overhead is not in the schema.
3. **DeepEP normal 0.5.6.post2 sits at 1.34.** DeepEP was built from unpinned main.
4. **Expand/contract are over-predicted by about 1.2.** The TensorIterator geometry used for the strided repeat and the mean is a guess.

## Round 3

Source: BOUNDS_R3.md section 3 item 1. Change justified by code; no data tuning.

**mhc_module, vLLM 0.31 `fused_post_gemm` (6 rows, T <= 32).** The round-2 lowering was wrong in two ways:
- It wrote the whole T x hc(hc+2) x hc*H GEMM (`2*T*(2+hc)*hc*hc*H`) into `u_tc_tf32`, a per-unit field, on a grid of T x split units. That over-counts by the grid size, 8-256x.
- The kernel issues no tensor-core instructions at all.

What the code does, at vllm@v0.31.0:
- `vllm/model_executor/kernels/mhc/tilelang.py:814-983` (`mhc_fused_post_pre_tilelang`; fused branch `:914-926`): the fused kernel, then `_MHC_PRE_BIG_FUSE_TILELANG_KERNEL` with n_splits partials.
- `kernels/mhc/tilelang_kernels.py:63-95` (`mhc_fused_post_pre_split_config`, also the compile key at `:1660-1691`):
  - n_thr = 128;
  - (tile_n, n_splits) = (2, 8) for T < 16 and (6, 8) otherwise;
  - tile_n shrinks until it divides hc(hc+2); n_splits halves until H % (n_splits * 128) == 0.
- `tilelang_kernels.py:667-786` (`mhc_fused_tilelang`):
  - `T.Kernel(T, hc(hc+2)/tile_n, n_splits, threads=128)`.
  - Each thread walks H/n_splits/128 hidden positions. At each position it rebuilds the hc new residuals (hc(hc+1) FMAs, recomputed by every projection-tile CTA), then does tile_n*hc FP32 FMAs into its accumulators. The i_nt == 0 CTA also writes residual_out and accumulates its sum of squares.
  - The end is a warp_reduce_sum, one barrier, and a shared-memory cross-warp sum.

New lowering (`_mhc_fused_post_gemm`):
- u_cc per CTA from these counts; skew from the i_nt == 0 CTA's extra work; u_chain = 7.
- DRAM: residual_in, x, the fp32 weight, residual_out and the split partials.
- L2: residual_in and x re-read by every projection tile; the weight slice re-read by every token's CTA.
- Then `mhc_pre_big_fuse_with_norm`, unchanged, with n_splits partials.
- guessed stays 1, because the v0.31 collector is absent.

The SGLang (`_mhc_gemm`: per 64-row tile, K/split) and TRT-LLM (`mhcGemmSqrsumFma`: per (token, tile_n) CTA) GEMM lowerings already count FLOPs per unit, so they do not share the bug. Nothing else changed.

Self-check: every row has a launch and all fields are finite.

Measured/predicted at the r2-light theta (waves). Before the change eps_tf32 was pinned at its 1.1 bound, which hid the over-count.

| (table, kernel_source) | before | after |
|---|---|---|
| mhc_module / `vllm.mhc_fused_post_pre_tilelang[fused_post_gemm,norm=fused]` (6) | 1.168 (0.97-1.22 over T) | 1.113 (1.08-1.15 over T) |

After this fix eps_tf32 is identified only by the DeepGEMM `tf32_hc_prenorm_gemm` rows; expect weak identification.

## Round 3 (b): comm_misc structure from code, and the r3c light refit

Scope: the comm_misc share of the error budget (15.8% at r3b). Every change below cites the code at the
version that ran. Nothing was tuned. Scratch scripts are in `$BLIS_INV_CACHE/scratch-comm-r3c/`
(`ev.py`, `car.py`, `ls.py`, `dec.py`); they are not committed.

### 1. Small all-reduce at ~0.5x: the shared cause

**What the data show.** Look at graph rows with S <= 4 KiB, medians in microseconds at n = 2/4/8:
- Legacy custom AR (vLLM 0.14-0.24, SGLang 0.5.9/0.5.10): 4.4-4.8.
- Lamport/push kernels (SGLang V2 0.5.14/0.5.20, TRT-LLM): 2.1-3.6.
- vLLM 0.31 (FlashInfer or NCCL symk): 2.9-3.2.

At r3b the prediction was about 4.5 for all of them, so only the newer kernels sat near 0.5x.

**Why.** Round 2 gave every one-shot kernel `link_steps = 1`. The fit then absorbed the legacy kernel's
protocol latency into the per-launch constant: t_launch + c_cta = 3.27 us. That constant over-predicts
every small graph kernel by about 2x, including the Lamport all-reduce and all three scale_matrix families
(their floors measure 1.2-1.9 us per kernel).

**The protocols, read from code.** The unit is one dependent one-way NVLink traversal; a remote load
counts 2, and a release fence after remote stores adds 1. This is the unit ring hops already used.
`CA_STEPS` holds the counts:
- Legacy CA 1-stage = 4: start-flag barrier 1 + pull loads 2 + end barrier 1. Legacy 2-stage = 6
  (vllm@v0.24.0:csrc/custom_all_reduce.cuh:199-242 barriers, :298-365 kernels).
- Lamport one-shot push = 1: posted stores to every peer, then a local poll on the -0 sentinel.
  This is TRT-LLM `allreduce_fusion_kernel_oneshot_lamport`
  (TensorRT-LLM@v1.3.0rc20:cpp/tensorrt_llm/kernels/communicationKernels/allReduceFusionKernels.cu:447-524)
  and SGLang V2 push (sglang@v0.5.14:python/sglang/jit_kernel/csrc/distributed/custom_all_reduce_push.cuh:105-190).
- SGLang V2 pull 1-shot = 4.
- Two-shot kernels = 6: SGLang V2 pull 2-shot, TRT-LLM `twoshot_sync` (:527-590), and NCCL symk
  RSxLD(MC)_AGxST(MC) (nccl@v2.30.7-1:src/device/symmetric/all_reduce.cuh:393-505). Each is barrier 1,
  then RS loads 2, then AG stores 1, then a fence ack 1, then a flag 1 (common.cuh:49-90 `PullController::sync`).
- NCCL symk AGxLL(MC)_R = 1 per 512-pack epoch (:507-575).

The round-2 `dep` stand-ins were removed: the latency now sits in `link_steps`.

**Check (`ls.py`).** Fit only (per-launch, per-step) by least squares on all small graph rows:

| lowering | per launch | per step | median abs log err | worst engine |
|---|---|---|---|---|
| r3b | -0.32 us | 3.68 us | 0.277 | ±0.31 to 0.35 |
| r3c | 1.80 us | 0.67 us | 0.073 | TRT +0.21 to 0.34, vLLM 0.31 alt0 -0.39 |

With the r3c counts, two physical numbers explain every engine. The 1.80 us per launch matches the
scale_matrix floors.

**Also unrepresentable: PDL.** TRT-LLM (`getEnvEnablePDL` defaults to true on sm90, envUtils.cpp:234-258),
SGLang V2 (`is_arch_support_pdl`, jit_kernel/all_reduce.py:100-126) and the TRT scaleMatrix
(cudaFp8Utils.cu:120-165) launch with programmatic stream serialisation. Inside a graph, the next kernel's
launch overlaps this kernel's tail. That fits TRT scaleMatrix at 1.2 us against 1.8 us for vLLM's kernel
without PDL. The schema has no field for it.

### 2. Other structure changes (code-cited)

- **TRT-LLM all-reduce grid.** Round 2 used SMS for every row. The grid now comes from the cluster
  launcher (`trt_ar_grid`; allReduceFusionKernels.cu:627-700, the same on sm90 at v1.2.0rc5). For example,
  a 1x4096 input runs 4 CTAs. TWOSHOT falls back to ONESHOT when tokens < tp (allreduceOp.cpp@rc20:1417-1422, @rc5:963-966).
- **Lamport local DRAM traffic is (3n+2)S.** The parts are: input S, own copy S, peers' pushes (n-1)S,
  poll nS, output S, and the clear of the previous epoch's nS buffer. Round 2 counted (n+1)S.
- **SGLang 0.5.14 V2.** It now runs the same push/pull kernels as 0.5.20, through `_determine_algo`
  (custom_all_reduce_v2.py:162-173). Push and pull are now distinct.
- **NVLS bytes.** Every multicast byte count is the busiest port direction: ld_reduce + multimem.st is
  (n+1)/n S, against 2(n-1)/n S unicast; LL multicast one-shot is (n-1)S ingress. This is the form the
  nvls_bw = link_bw merge needs; the r3c theta ties them.
- **mhc tf32 (coordinator's request).** I read DeepGEMM `sm90_tf32_hc_prenorm_gemm` at the vLLM pins
  891d57b4, a6b593d2 and e1f418c2 (identical kernel; csrc/jit_kernels/impls/sm90_tf32_hc_prenorm_gemm.hpp:20-40,
  deep_gemm/include/deep_gemm/impls/sm90_tf32_hc_prenorm_gemm.cuh:170-245).
  - The instruction is a tf32 **wgmma** m64 n=align16(N) k8, RS form (A from registers).
  - For N=24, BLOCK_N=32, so the tensor work is **1.33x MORE** than round 2 counted. The audit's
    over-count hypothesis is refuted.
  - The A tile is bf16, and the CUDA cores convert it to fp32 and add the row sum of squares
    (u_cc = 2 per A element). That conversion overlaps the previous stage's wgmma, because `warpgroup_wait<0>`
    comes after the conversion (ilp 2).
  - The K-split rule is unchanged and correct.
  - After the fix eps_tf32 rises from 0.225 to 0.305. Even with eps_tf32 = eps_bf16 the tensor term never
    binds: the rows are HBM-bound. The remaining 8-11% under-prediction at mid T (3k-20k tokens, wave
    tails) is not tensor work, and no lowering change explains it yet.
- **Quant occupancy from cubins** (lowering/cubin_facts.yaml, through occupancy.py):
  - sgl per_token_group_quant (256 threads, 34 regs): 8 -> 6 CTAs/SM. The figure is from
    sglang-kernel 0.4.4; 0.3.19 was not extracted, so guessed=1.
  - vllm scaled_fp8 (32 regs): 8, unchanged.
  - dynamic_per_token (32): 8.

### 3. Measured/predicted at the r3b theta, before -> after the lowering change

Each cell is the median, with p10-p90 in brackets.

| family | r3b lowering | r3c lowering |
|---|---|---|
| custom_allreduce vLLM graph | 0.98 [0.77-1.19] | 0.75 [0.60-1.07] |
| custom_allreduce SGLang graph | 0.96 [0.56-1.18] | 0.76 [0.57-1.10] |
| custom_allreduce TRTLLM | 0.88 [0.64-1.44] | 0.82 [0.64-1.21] |
| mhc vllm pre 0.24-0.30 | 1.04 [0.97-1.25] | 1.00 [0.88-1.23] |
| mhc trtllm dg_nosplit / dg_splitk | 0.95 / 1.06 | 0.87 / 0.98 |
| wideep mlp (context, generation) | 0.95 | 0.93 |
| nccl, deepep, scale_matrix, other mhc | unchanged | unchanged |

The AR shift at r3b theta is expected: r3b's t_launch was fitted around the old steps.

### 4. Light joint refit r3c, PROVISIONAL (`run_breadth.py --per-family 300 --forms waves --folds 3 --starts 3 --jobs 3 --init r3b --tag r3c`)

Median abs relative error, in-sample / S2, r3b -> r3c:

| group | in-sample | S2 |
|---|---|---|
| comm_misc | 0.113 -> 0.138 | 0.118 -> 0.162 |
| attention | 0.232 -> 0.221 | 0.236 -> 0.239 |
| gemm | 0.154 -> 0.168 | 0.152 -> 0.150 |
| linear | 0.163 -> 0.181 | 0.188 -> 0.179 |
| mla | 0.164 -> 0.165 | 0.165 -> 0.183 |
| moe | 0.139 -> 0.147 | 0.152 -> 0.137 |
| sparse | 0.201 -> 0.174 | 0.222 -> 0.183 |
| all families | 0.166 -> 0.172 | 0.178 -> 0.178 |

At r3c, nvls_bw = link_bw. Other groups' lowerings and launch.py changed concurrently, so moves outside
comm_misc are not attributable to this file.
**Provisional:** r3c ran on the live tree while launch.py was being edited, so it may have read a half-edited
file. It is superseded by r3g (Round 3 (c)), run from a frozen copy.

comm_misc families, in-sample (S2):
- **Worse:** vLLM CA 0.065 -> 0.351 (0.115 -> 0.421); SGLang CA 0.097 -> 0.310 (0.150 -> 0.148); TRT CA 0.283 -> 0.307 (0.288 -> 0.211).
- **Better:** DeepEP normal dispatch 0.415 -> 0.314; LL combine 0.349 -> 0.304; LL dispatch 0.292 -> 0.268; NCCL int8 0.233 -> 0.202, half 0.199 -> 0.179; mlp 0.11 -> 0.08.
- **Unchanged:** scale_matrix 1.18 / 0.63 / 0.65.

**Why custom AR got worse in the joint fit.** The fit keeps t_launch + c_cta = 3.33 us, because the other
groups need it, and link_alpha = 1.0 us. The comm data alone ask for 1.8 us per launch and 0.67 us per step.
The named missing input is the per-replay launch cost.
- t_launch today stands for both the host graph-launch cost, paid once per replay, and the GPU cost of one
  kernel node inside a graph.
- The AR and scale_matrix collectors put 5 ops in each graph and replay it 20 times back to back, so the host
  cost is amortised (collect_all_reduce.py@aisim 71650b7c8:531-640; trtllm collect_computescale.py@aic dec5f4cd2
  `outside_loop_count = 5`).
- Most other collectors replay one op per graph (helper.py benchmark_with_power, repeat_n = 1, num_runs 6).
- Superseded (Round 3 (c)): this is a measurement-harness cost, not a new coefficient. A graph replay pays
  t_drv (cudaGraphLaunch, the P3 driver share of t_host) once; each node pays t_launch on the GPU. That is now
  in launch.py (harness fields tm / rep_k), so no split coefficient is proposed.

### 5. Still unexplained, worst first

1. **scale_matrix (all three).** The lowering matches the code: one kernel, the exact grid, bytes and occupancy.
   The miss is evaluator-side:
   - the small-kernel floor (section 4);
   - waves x c_cta. TRT scaleMatrix runs 65536 CTAs at occ 8, which is 62 waves x 0.97 us = 60 us of a 130 us row,
     while the kernel actually streams at 4.36 TB/s. The per-wave cost is additive in the evaluator, but it is
     hidden in a streaming kernel.
   - PDL (section 1).
2. **DeepEP normal/LL (0.27-0.38).** Not re-lowered this round.
3. **NCCL.** The small-message data give a ~4.4 us intercept plus 0.83-0.92 us per ring hop, against the
   custom kernels' 1.8 + 0.67. The NCCL prologue (work-struct load, channel setup) has not been read, and
   alltoall P2P Simple is under-predicted 2x at 64K-512K.
4. **TRT mhc dg_splitk.** rc20 measures 1.8x slower than rc29 at the same shape, but mhc_cuda.py / mhcKernels.cu
   differ between them (+792/-506 lines). Round 2's "identical tactic space" claim is wrong, and rc20 must be
   read separately.
5. **mhc expand/contract (0.14-0.22).** The TensorIterator geometry is still guessed.

## Round 3 (c): the measurement harness in launch.py, DeepEP / NCCL from code, and refit r3g

### 1. Harness pricing (launch.py; SCHEMA.md "Harness fields")
The per-replay cost is the collector's, not a coefficient. Every collector's timing code was read at the commit
that ran (`breadth/timing_protocols.json.gz`, 385 entries = every audit entry; 55 at the nearest named commit,
`verified: false`). `launch.harness_fill` turns each entry into per-row fields: tm (0 graph replays back to
back, 1 eager back to back, 2 synced per call, 3 profiler kernel time), rep_k (measured ops per replay, as the
collector divides), py_ops (0 for C harnesses: nccl-tests). Every sampled row is covered (none left at tm -1).
Pricing with the existing P3 split only: each kernel pays t_launch on the GPU; a replay pays t_drv once
(host, concurrent with the GPU: max(gpu, t_drv/rep_k)); an eager launch pays t_drv + py_ops*t_pyop on the host.
Physical check: graph rows with many ops per replay floor at 0.8-2.2 us per op, 1-op replays near 4 us; r3g
fits t_launch 2.0 us and t_drv = t_host - t_pyop = 4.4 us. No amendment-8 case: no extra coefficient.
PDL as a prologue overlapped with the predecessor's tail (pdl, pdl_tail): TRT-LLM AR and scaleMatrix trigger at
exit (trigger_completion_at_end defaults True, functional.py:3952) -> no overlap; SGLang V2 push 0.5 (trigger
before the poll), pull 1-shot 0.25, pull 2-shot 1/3 (cites in lower_comm_misc.py SGL_PDL_CITE).
L2: the aggregate L2 bound already exists in every form and both evaluator paths (launch.py t_l2 =
l2_bytes / min(l2bw, 2*active*l2bw/SMs)); nothing added. r3g fits l2bw 10.1 TB/s.
MMA k-chains (after r3g, not in it): new field u_mchain = dependent MMA k-steps on the tensor pipe; the latency
path is max(pipe time, u_mchain*t_chain) + u_chain terms (SCHEMA.md). Moved there: flashkda K2 (11/chunk,
lower_linear.py), the Triton mma2_kchain terms and the FA3 two-level-fp8 wgmma chain (lower_attention.py).
At the r3g theta, flashkda_fwd with B*H < 132 and L > 1024 goes from 1.73-1.82x over to 1.29-1.39x; with
B*H >= 132 from 0.95-1.04 to 0.86-0.88 (t_chain was fitted under the sum). Attention family median error
0.2065 -> 0.2084 (waves): Triton context/generation better (0.47 -> 0.36, 0.46 -> 0.39), FA3 bf16 worse
(0.18 -> 0.21, generation 0.11 -> 0.16). Not refit.

### 2. DeepEP and NCCL
- DeepEP normal (sglang 0.5.12, v1.2.1): one eager Python call issues cached_notify_* and the kernel from C++,
  so the notify launch has py_ops 0. Its 7 / 2 torch::empty and 2 stream waits are C++ allocator work, not
  priced (no coefficient). 0.5.6.post2 internode and all LL rows are kineto kernel time (tm 3, no dispatch).
- NCCL NVLS single node (all_reduce.h:388-454 @v2.26.2): link_steps from the scatter / switch / gather FIFO
  hand-offs, AR 7, RS 6, AG 5 (was 2 x hop); guessed=1. Algorithm/protocol selection was already from
  tuning.cc and enqueue.cc (nccl_choose), unchanged.

### 3. Refit r3g (frozen copy of the tree; `--per-family 300 --forms waves --folds 3 --starts 3 --jobs 3
--init r3b --tag r3g`, theta-map physical-safe). Median abs relative error, r3b -> r3g:

| group | in-sample | S2 |
|---|---|---|
| attention | 0.237 -> 0.231 | 0.266 -> 0.270 |
| comm_misc | 0.213 -> 0.225 | 0.214 -> 0.261 |
| gemm | 0.130 -> 0.132 | 0.141 -> 0.134 |
| linear | 0.171 -> 0.152 | 0.208 -> 0.173 |
| mla | 0.152 -> 0.169 | 0.165 -> 0.184 |
| moe | 0.165 -> 0.162 | 0.179 -> 0.170 |
| sparse | 0.217 -> 0.182 | 0.214 -> 0.191 |
| all families (median) | 0.166 -> 0.159 | 0.178 -> 0.174 |

comm_misc: TRT CA 0.283 -> 0.192 (S2 0.288 -> 0.169); vLLM and SGLang CA back within 0.03 of r3b (the r3c
regression is gone); DeepEP normal dispatch 0.415 -> 0.320. Worse: NCCL half / int8 0.20 / 0.23 -> 0.37
(S2 0.18 / 0.20 -> 0.38 / 0.36) and DeepEP LL 0.29 / 0.35 -> 0.43.

### 4. Still unexplained
1. **NCCL small messages, 1.5-2.5x under-predicted on every op and n.** With custom AR now explained, link_alpha
   falls to 0.31 us, and the 7-17 us nccl-tests floor has nothing to land on. Its host side is only t_drv here.
   NCCL's own model has a fixed per-collective baseLat of 6.6-14 us (tuning.cc) that our launch structure does
   not have: the host enqueue (ncclGroupEnd planning) and the kernel's work-fetch prologue are not lowered.
2. **DeepEP LL kernel time** (kineto) is about 1.4x under at T = 1 (10-11 us measured). Removing the dispatch
   cost made it worse, so the fused send/recv critical path is missing steps.
3. scale_matrix and mhc are as in Round 3 (b).

### 5. mHC TileLang kernels, read at the pinned TileLang (after r3g)
Pins: vLLM v0.24/v0.25 tilelang 0.1.9, v0.30/v0.31 0.1.12 (requirements/cuda.txt:15/17/20); SGLang v0.5.14
0.1.8, v0.5.20/21 0.1.12 (python/pyproject.toml:73/84/85). No vLLM mHC TileLang kernel calls T.gemm: they are
CUDA-core FMA and reductions, with TL_DISABLE_WARP_SPECIALIZED and TL_DISABLE_TMA_LOWER set
(v0.31.0 vllm/tilelang_utils/__init__.py:55-60; v0.24.0 tilelang_kernels.py:43-49). T.Pipelined(num_stages=2)
therefore lowers to a cp.async double buffer (tilelang v0.1.9 engine/phase.py:180-181). The GEMM runs in
DeepGEMM tf32_hc_prenorm_gemm (wgmma tf32, Round 3 (b)). SGLang's TileLang T.gemm fallback (M = 32) would be
mma.sync m16n8k8 (tilelang v0.1.8 src/op/gemm.cc:115-122); the collected rows take the DeepGEMM path.
Change: mhc_pre_big_fuse occupancy from its shared memory (xs 2 stages, and for with_norm output_shared[H] and
w_shared; tilelang_kernels.py:299-500 @v0.31.0) via lowering/occupancy.py: 6-7 CTAs/SM for with_norm
(was 16), 21 for the plain kernel. At the r3g theta, cycle form, median measured/predicted: vLLM 0.31 pre
1.107 -> 1.081, fused post+pre 1.040 -> 1.020, SGLang 0.5.14 pre 1.081 -> 1.058, 0.5.20 1.077 -> 1.070;
v0.24 plain pre unchanged at 1.068. The remaining 2-8% is not explained.

## Round 3 (d): NCCL small messages and DeepEP LL, from code (no refit; r3g theta; frozen snapshots)

**NCCL (v2.26.2-1, nccl-tests eager, host timer).** Selection (nccl_choose, tuning.cc/enqueue.cc, defaults, no
env): below 1 MB, ring LL for AR/AG/RS at n = 2/4/8, NVLS Simple from about 1 MB at n = 8 (NVLS-tree is
multi-node only), p2p LL/Simple for alltoall. Channels trimmed to 1-2 at small sizes. LL packs 8 B data + 8 B flag
per 16 B (WIRE 2). One LL hop = the one-way NVLink store plus the receiver's volatile poll load that observes it.
Kernel prologue = 2 dependent load rounds (common.h:295-343 comm/channel copy, then the peer connection pointers).
Added: u_gdep = 2 + hops. Host side per call (enqueue.cc:1362-1614): ncclLaunchPrepare stream-waits-stream
(cudaEventRecord + cudaStreamWaitEvent), cuLaunchKernelEx, ncclLaunchFinish (cudaEventRecord +
cudaStreamWaitEvent). No proxy host function on NVLink P2P, and implicit launch order is off by default.
Data: measured = about 5.3 us + 0.83 us per LL hop (AR n = 2/4/8: 7/10/17 us). Alltoall is flat at 6.6 us for
every n, so it is host-bound. Priced now: 0.54 us per hop (link_alpha 0.31 + lat 0.23) and a host floor of
t_drv = 4.4 us. Missing:
  (a) the 4 non-launch CUDA API calls plus plan building, about 2.2 us. There is no coefficient for a non-launch
      runtime call. A candidate under amendment 8 is t_api, one cudaEventRecord/StreamWaitEvent, expected about
      0.3-0.8 us; not added.
  (b) about 0.3 us per hop that no counted step explains.
NCCL half / int8: median measured/predicted 1.578 -> 1.430 / 1.580 -> 1.445, error 0.366 -> 0.301 / 0.367 -> 0.308.
Alltoall at 16-128 KB per rank is still 2.2-2.5x (p2p round scheduling not lowered).

**DeepEP LL (v1.2.1, internode_ll.cu).** Single node runs on NVLink P2P: allow_nvlink_for_low_latency_mode is
True, and the collector never passes --disable-nvlink. num_sms = ceil(E / ceil(E/132)). The FP8 cast is in the
send loop (already counted).
Added from code:
- dispatch: the count hand-off. The finish-counter release add, its ld_acquire poll, the counting warp's topk
  read and release add, and the returning atomicAdd on packed_recv_count: +4 u_gdep (:176-233, :276-290).
- combine: the clean-flag release and poll, +1 (:604-613, :742).
- both: st_release_sys waits for the acks of earlier puts, so link_steps 2 -> 3.
Dispatch 1.753 -> 1.640, error 0.429 -> 0.398. Combine 1.735 -> 1.706, error 0.424 -> 0.414.
By regime: multi-node rows are at 0.73-1.04. Single node with T <= 8 measures 10.5/11.5 us against a
predicted 4-5 us (2.2-2.5x). Missing: the kineto time of a kernel that waits on its peers includes their issue
skew. The 30 back-to-back eager calls are host-issued per rank, and a fast rank's recv poll spins until the slow
rank sends. Code gives no skew magnitude, so it is unpriced. This is the floor at small T, not GPU work.


## Round 3 (e): evaluator tests on the per-node constant (frozen snapshots, light refits; not kept)
- c_cta for (waves - 1) only (t_launch covers the first wave): refit t_launch 2.15 -> 3.13 us (= old t_launch +
  c_cta), c_cta 0.97 us unchanged; S2 0.1653 -> 0.1634; over-charged families unchanged. Not kept: t_launch above
  the measured per-node floors (<= 2.1 us).
- the same plus serial graph dispatch across streams (row GPU time >= sum of every node's t_launch): t_launch
  3.12 us, c_cta 0.96 us, S2 0.1655 -> 0.1649; only DSV4 csa generation compressed_flashmla improves
  (0.200 -> 0.162). Not kept, same reason.
- shared-memory bandwidth term smem_bytes (128 B/clk/SM x 1.983 GHz, architectural): added, default 0.
Ranking of the families that hold the constant up: LEVERAGE.md, "Per-node constant drivers".

## Round 10: NCCL selection from source (breadth/nccl_tune.py)

Cites are `file:line` at **v2.29.2-1**; [28] = v2.28.9-1 line, [26] = v2.26.2-1 line, when they differ.
Port: `nccl_tune.py` (`choose(ver, op, n, S, graph)`; `__main__` prints the table, (`python3 -I nccl_tune.py` prints the table)).

### 1. Graph search result (identical for sm90 at all three tags)
- Link model: one GPU<->NVS link of 18 x SM90_NVLINK_BW = 18 x 20.6 = 370.8 GB/s (topo.h:20 [28 :19, 26 :17], topo.cc:612).
  maxBw = totalBw = 370.8 (search.cc:19-52).
- sm90 intra speeds {60,50,40,30,24,20,15,12,11,6,3} (search.cc:981 [26 :918]).
- **Ring** (search.cc:1014 ncclTopoCompute [28 :991, 26 :928]; init.cc:1061 maxChannels=32): each channel uses every
  GPU's uplink and downlink once, so 6 x 60 = 360 <= 370.8 (7 x 60 does not fit). Lower speeds never give a strictly
  larger nCh x bw (search.cc:419-437 compare). ncclTopoDupChannels (search.cc:961-979): bw 60 >= 25, not (<50 and >4) ->
  **12 ch x 30 GB/s**. Pass 2 cannot raise bw (12 x 40 > 370.8). Same for n = 2, 4, 8 (the NVSwitch neighbour-only
  search, search.cc:282-306, does not change link usage).
- **Tree** (BALANCED_TREE, min = max = 12 ch, init.cc:1066-1070): 12 x 30. No dup (bw < 50 and nCh > 4).
- comm->nChannels = min(tree, ring) = 12 (init.cc:1243 [28 :1192, 26 :1010]), then doubled in ncclTopoPostset
  (connect.cc:452, all tags) -> **24 coll channels**. No further doubling on one node (connect.cc:473-480 need nNodes > 1).
  maxCTAs = MAXCHANNELS = 64 (device.h:86), so not capped. graphs[RING]->nChannels stays 12, bwIntra 30: the tuning
  model uses **12 x 30 = 360 GB/s**, not 24 channels.
- **NVLS graph**: min = max channels = nHeads = min(32, n) (search.cc:1064-1071). ncclTopoSearchTryNvls (search.cc:386-417)
  charges every GPU's NVS link bw per channel and the head 2x -> (n+1) x bw <= 370.8: n = 2, 4 -> bwIntra 60;
  n = 8 -> bwIntra 40 (9 x 50 = 450 fails). Pass 2 NVLS branch (search.cc:1201-1204) raises bwInter only, up to 60.
  DupChannels skips NVLS.
- **nvlsChannels** = NVLS_NCHANNELS_SM90 = 16 (nvls.cc:148, 194-199; [26] nvls.cc:144,176-178), capped by maxCTAs 64.
  NVLS on by default: NCCL_NVLS_ENABLE = 2 (nvls.cc:152) -> CU_DEVICE_ATTRIBUTE_MULTICAST_SUPPORTED (nvls.cc:172);
  only other checks are gpuCount >= 2 (nvls.cc:161) and NVLS graph nChannels > 0 (init.cc:1241). So NVLS is enabled
  for n = 2 too; no size threshold; NVLS buffer = 16 ch x nHeads x 128 KiB chunk. If multicast bind fails, 2.29 WARNs and
  fails; 2.28 silently disables NVLS unless NCCL_NVLS_ENABLE=1 (nvls.cc diff).
- p2p: per peer 2 x (370.8/20.6) = 36 -> pow2 -> 32 per peer, p2pnChannels = pow2Up(24) = 32 (paths.cc:825-900).

### 2. Tuning model (tuning.cc ncclTopoTuneModel :230-576; [28] same lines up to 561; [26] :197-520)
- Constants for Hopper/NVLink (tuning.cc:142-199; [26] static tables): baseLat Tree {6.8,14,8.4}, Ring {6.6,14,8.4},
  NVLS 0; hwLat NVLINK Ring {.6,1.9,3.4}, Tree {.6,1.25,4.0}, NVLS Simple 25; llMaxBw (single node, Hopper) 141;
  perChMaxRingLL128 36.7; perChMaxTreeLL128 36.7; perChMaxTree 38.7; nvlsEfficiency[Hopper] = 0.85 (:134-139, 2.28+).
- busBw = nCh x bw, with bw = graph bwIntra (one node), then (:304-310):
  Ring LL min(141, 0.5 busBw); Ring LL128 min(0.92 busBw, 12 x 36.7); Tree AR min(0.92 busBw, 12 x 38.7) then
  LL /3.8 (cap 141), LL128 x7/9 (cap 12 x 36.7); no 0.85 tree penalty (pattern stays BALANCED_TREE).
- NVLS, 2.28/2.29 (:285-300): `intra = bwIntra*0.85*(nCh-1)/nCh`; AR: x2; AG/RS: x(ppn-1)/ppn; bw = min(intra, bwInter);
  needs nCh >= 2. 2.26 ([26] :251): bw = min(bwIntra, bwInter), no efficiency.
- busBw -> algBw (:345-351): Ring and NVLS (2.28+) x n/nsteps (AR nsteps = 2(n-1), AG/RS n-1); Tree x0.5; NVLS AG/RS
  not converted. 2.26 ([26] :293): NVLS AR x5/6.
- Latency (:353-401): Ring = baseLat + nsteps x hwLat (nNodes = 1: no inter steps); Tree AR = baseLat + 2(n-1) hwLat;
  NVLS = 25 flat. Time = lat + S/(1000 x bw) (:586-604), Tree AR bw x treeCorrectionFactor[proto][log2(S/64)].
- Resulting algBw (GB/s) / lat (us), AR: n=2 Ring LL 141/7.8, LL128 331/17.8, Simple 360/15.2, NVLS 102/25;
  n=4 Ring 94/10.2, 221/25.4, 240/28.8, NVLS 204/25; n=8 Ring 80.6/15.0, 189/40.6, 206/56.0, **NVLS 272/25**
  (2.26: 267). AG/RS n=8 Ring 161/10.8, 378.5/27.3, 411/32.2, NVLS 208/25 (2.26: 320).
- Protocols: LL, Simple always; LL128 default-on (:478-494, LL128_C2C=1, typeInter PIX <= PXN, typeIntra NVL <= NVB,
  uniform sm90). PAT off: needs nNodes == nRanks (:202-209). NVLS_TREE off on one node (:466); CollNet off.
- Threads (:231-243, :542-549): Simple 512 (+32 sync warp for Ring), LL 512, LL128 640, NVLS 640; thresholds
  LL 8 x nRanks (ring), LL128 8, Simple 64 (comm.h:42-44).

### 3. Selection (enqueue.cc)
- ncclPrepareTasks :357 [28 :~330]; numPipeOps = divUp(nTasks, nChannels) = 1 for a lone call (:420).
- updateCollCostTable :1892-1927 [28 :1785]: NVLS allowed when nvlsSupport && bf16/half/fp32 sum (device.h:564);
  topoGetAlgoInfo :1929-2019 [28 :1822]: min time, strict `<`, order Tree,Ring,...,NVLS x LL,LL128,Simple.
- Channels: Ring/Tree `while (S < nc*nt*thr) nc--` from 24, then `nt /= 2` while nt%128==0 (:1995-2007); NVLS nc = 16
  (:1986-1992). So Ring LL reaches 24 ch only at S >= 24*512*8n bytes (n=8: 768 KiB).
- scheduleCollTasksToPlan :566-824 then splits into "cells": cell = 32 KiB traffic in 2.29 (:576, :609, :648), 16 KiB
  and `max(16K, traffic/nCh)` in 2.28 [28 :529, :562, :601] and 2.26 [26 :497]. Rounding cells up per channel means the
  kernel can use fewer than nMaxChannels (e.g. 22 instead of 24); this is the **only** 2.28.9 -> 2.29.2 difference in
  the decision for this machine (algo/proto identical; see table).
- calcCollChunking :2086-2349 (called per channel with nChannels = 1): stepSize = buffSize/8 -> LL 64 KiB step,
  32 KiB data chunk; LL128 614400 B step, 576000 B data; Simple 512 KiB step x CHUNKSTEPS 4 = 2 MiB chunk (slice = 2
  steps). NVLS: chunk min(128K, step), shrunk to 64K/32K/16K when channel bytes < 64/8/2 x nHeads x chunk (:2148-2162).
  nLoops = ceil(channelBytes / (n x chunk)) for Ring, / (nHeads x chunk) for NVLS (:2234-2235). Device side shrinks the
  last loop's chunk to divUp(rem, n) (device/all_reduce.h:36).
- Symmetric kernels: not used by default. 2.28.9 requires both buffers in NCCL_WIN_COLL_SYMMETRIC windows
  ([28] scheduler/symmetric_sched.cc:30). 2.29.2 considers LL symmetric kernels for unregistered buffers
  (sym_kernels.cc:409-416) but falls back unless NCCL_SYM_NOWIN_ENABLE=1 (default 0) and the legacy pick is LL
  (symmetric_sched.cc:14, :114-115). Copy-engine collectives need CTAPolicy ZERO or Blackwell (enqueue.cc:2919-2968).
- CUDA graph capture: same algo/proto (tuner absent, default CTA policy). After selection, ncclRegisterCollNvlsBuffers
  (:483) graph-registers NVLS buffers (GRAPH_REGISTER=1) and sets nMaxChannels = DIVUP(32, nHeads) for AR/AG,
  DIVUP(40, nHeads) for RS (nvls.cc:891-907) -> **NVLS AR n=8 runs on 4 CTAs, zero-copy**; [26] fixed 4/5. Ring Simple
  AG and out-of-place AR get IPC user-buffer registration (register/coll_reg.cc:181-235). Needs one rank per process
  (init.cc:964-992).
- alltoall = n send/recv p2p tasks (enqueue.cc:2936-2943); channels per peer from 32 (min 32/n), part >= 64 KiB;
  LL if bytes <= nChannels x 16 KiB in 2.29 (`P2P_LL_THRESHOLD`), <= 32 x 16 KiB in 2.28; else Simple, p2pChunkSize
  512 KiB (init.cc:736-760).

### 4. Device critical path (2.29.2 src/device)
- Ring AR loop = 2(n-1) dependent hop steps (all_reduce.h:42-81); AG/RS n-1. Each hop is one NVLink one-way write.
- P2P on sm90 is **write**: read is enabled only for sm80 pairs (paths.cc:371 [26 :354]); P2P_READ_ENABLE unset.
  So Simple sender writes into the receiver's FIFO and then the tail.
- LL: 8 B data + 4 B flag per 16 B line, receiver polls flag in the data itself (prims_ll.h:89, :126); 1 traversal/hop.
  LL128: 120 B data + 8 B flag per 128 B line (prims_ll128.h); 1 traversal/hop.
- Simple: data stores, fence_acq_rel_sys, st_relaxed_sys tail (prims_simple.h:173-179); receiver waits tail, sender waits
  head with NCCL_STEPS = 8 credits (prims_simple.h:109-116). Per hop: data + flag write (ordered, same direction);
  credit (head) return only gates the sender once 8 steps are outstanding, which a 1-loop message never reaches.

### 5. Selection summary (2.29.2 = 2.28.9 algo/proto; channels may differ by 22 vs 24)
| op | n | choice by size (exact switch points from the model) |
|---|---|---|
| AR | 2 | Ring LL <= 1.64 MiB; Ring Simple above |
| AR | 4 | Ring LL <= 2.39 MiB; Ring LL128 <= 8.97 MiB; Ring Simple above (NVLS never wins) |
| AR | 8 | Ring LL <= 1.10 MiB; **NVLS Simple** above (16 ch, graph: 4) |
| AG, RS | 2 | Ring LL <= 2.04 MiB; Ring Simple above |
| AG, RS | 4 | Ring LL <= 3.03 MiB; Ring Simple above |
| AG, RS | 8 | Ring LL <= 4.43 MiB; Ring LL128 <= 22.2 MiB; Ring Simple above (NVLS never wins) |
2.26.2 gives the same algo/proto at every point (NVLS numbers differ slightly: AR n=8 267 vs 272 GB/s).

### 6. The measured jumps vs the code
- AR n=2 1->2 MiB (14.3 -> 26.8 us): **protocol switch Ring LL -> Ring Simple** at 1.64 MiB. Model 15.2 -> 21.0 us.
- AR n=8 1->2 MiB (27.6 -> 38.3 us): **algorithm switch Ring LL -> NVLS** at 1.10 MiB. Model 28.0 -> 32.7 us.
- AG n=2 2->4 MiB (16.5 -> 26.5): **LL -> Simple** at 2.04 MiB. Model 14.6 -> 17.6.
- AG n=8 2->4 MiB (24 -> 36-41): **no switch**. Both sizes are Ring LL on 24 channels; the rise is LL's 161 GB/s slope
  (model 23.8 -> 36.8 us, which matches). LL128 starts at 4.43 MiB.
- So NCCL's own model predicts a rise at 1->2 MiB, not a drop: the switch happens where the two model lines cross.
  Measured times after each switch are 5-9 us above the model (Simple ring and NVLS cost more than the model's 15.2/25 us).
  Endpoints agree: small AR 7.8/10.2/15.0 us (meas ~6/10/16), AR n=8 512 MiB 1999 (2040), AG n=8 512 MiB 1337 (1392);
  AR n=2 512 MiB 1507 (1682) is about 10% optimistic.
- vs 2.26.2: decisions identical. Changes: NVLS bw formula (eff 0.85, (nCh-1)/nCh, ratio n/nsteps instead of 5/6),
  NVLS AG/RS bw 320 -> 208, MinTrafficPerChannel 16K -> 32K (2.29 only), graph-NVLS channel rule. A port that sends AR
  n=8 to NVLS at ~2 MiB *and* predicts a lower time there disagrees with NCCL's own 2.26 model (LL 28.0 us at 1 MiB,
  NVLS 32.9 us at 2 MiB).

### 7. Not determined from code / guesses (flagged)
- GUESS: NVML shows all 18 links of each GPU going to NVSwitch, so NCCL builds one NVS node at 370.8 GB/s. A
  `NCCL_DEBUG=INFO` run should print "24 coll channels, 24 collnet channels, 16 nvls channels, 32 p2p channels,
  32 p2p channels per peer" and NVLS support is available. Not run.
- GUESS: the driver reports multicast support (fabric manager up). If it does not, AR n=8 stays Ring LL and then
  Ring LL128/Simple (no NVLS).
- The graph search is reproduced by closed-form reasoning over ncclTopoCompute (link budget per speed), not by a
  line-by-line port of the recursive search and its timeouts. Timeouts cannot change the result here because every
  ring/tree/NVLS layout costs the same per-link bandwidth.
- float32 rounding is emulated with struct; an exact tie in the model could resolve differently (none seen on the grid).
- nccl-tests size convention assumed: AR = buffer, AG = total recv, RS = total send. Graph-mode channel override
  assumes one rank per process (nvlsRegSupport = 1).
- Real kernel time is not modelled: per-hop latency, the Simple fence/tail cost and NVLS multimem latency are not in
  the code beyond the constants above. Why measured Simple/NVLS exceed the model by 5-9 us is not determinable from code.
- Runtime connection (lazy connect on first use) and the NVLS buffer allocation are one-time costs, not per call.
