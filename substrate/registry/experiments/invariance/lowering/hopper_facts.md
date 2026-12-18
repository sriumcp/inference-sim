# sm_90: what NVIDIA says about achievable bandwidth and throughput, and what it leaves out

The sources and their keys are the same as in `hopper_facts.yaml`. Gathered on 2026-12-17.

## What NVIDIA documents about measurement

**Theoretical vs effective bandwidth.** CUDA C++ Best Practices Guide §9.2.1–9.2.2
(https://docs.nvidia.com/cuda/cuda-c-best-practices-guide/index.html#theoretical-bandwidth-calculation):
- Theoretical bandwidth = memory clock × (bus width / 8) × 2 (DDR). The guide's worked example is the V100: 0.877e9 × 512 × 2 = 898 GB/s. It warns against mixing 10^9 and 1024^3 divisors.
- Effective bandwidth = (B_r + B_w) / 10^9 / time, where B_r and B_w are bytes read and written per kernel.
- HBM has dedicated ECC with no ECC bandwidth overhead. Scattered writes to HBM2 still pay some ECC cost (§9.2.1 and its footnote; §9.2.2).
- For H100 the whitepaper and datasheet don't give the inputs to that formula (memory data rate is "Not Finalized" in WP Table 3). Only the datasheet totals are available: 3.35 TB/s for H100 SXM and 4.8 TB/s for H200 SXM.

**cuda-samples' `bandwidthTest` has been withdrawn.** NVIDIA/cuda-samples@0ec046d5e99d7214cc8e9fbac2cc1e66f3019878:
- `CHANGELOG.md:139-142` (CUDA 12.9): "bandwidthTest - this sample was out of date and did not produce accurate results. For bandwidth testing ... refer to NVBandwidth".
- `cpp/1_Utilities/README.md:14-15` says the same.
- `p2pBandwidthLatencyTest` was removed in CUDA 13.4 (`CHANGELOG.md:9`).

So there is no NVIDIA sample methodology left for HBM bandwidth.

**nvbandwidth** (NVIDIA/nvbandwidth@96b7eede230ed274be8ece738234d464c2a79d4b, `README.md`) measures interconnect copies, not on-device HBM streaming:
- **Copy methods (`README.md:279-283`):** copies use either the copy engine (CE, memcpy APIs) or the SM (kernels). SM copies truncate the size to fit uniformly on the target device.
- **Timing (`README.md:311-317`):** a spin kernel blocks the stream on a host flag until the start event, N memcpys and the stop event are all enqueued. This keeps enqueue overhead out of the measurement. The tool runs 3 trials by default and reports the median (`--useMean` switches to the mean). The default buffer is 512 MiB (`README.md:48`).
- **Bidirectional tests (`README.md:361-371`):** bandwidth is computed on the measured stream only, while a second stream drives traffic in the opposite direction.
- **Latency (`README.md:290-306`):** measured by pointer chasing, with TLB warm.

**Tensor-core throughput.** No NVIDIA document gives a recipe for achievable TFLOPS. The cuda-samples GEMMs only report FLOP = 2·M·N·K divided by CUDA-event time. For example `cpp/3_CUDA_Features/bf16TensorCoreGemm/bf16TensorCoreGemm.cu:834` uses the same formula as tf32/dmma/cudaTensorCoreGemm. These are teaching kernels (WMMA, not wgmma/TMA), so they are not a peak reference.

**Clocks during measurement.**
- Nsight Compute Profiling Guide §2.6.2 Clock Control (https://docs.nvidia.com/nsight-compute/ProfilingGuide/index.html): ncu "attempts to limit GPU clock frequencies to their boost value" by default. Nsight Systems does not lock clocks.
- The same guide says hardware thermal throttling "always overrides" the lock.
- Any throughput figure measured under ncu therefore reflects a locked clock, not the free-running clock.

**Occupancy and waves.**
- Nsight Compute defines a "Wave" as the number of CTAs that can run concurrently on the GPU, i.e. CTAs per SM × SMs (Profiling Guide, Launch Statistics).
- The `launch__occupancy_*` metrics are "computed using the CUDA Occupancy Calculator", the same logic as `cuda_occupancy.h`, which `occupancy.py` ports.
- Cluster occupancy (`launch__occupancy_cluster_*`) "is not guaranteed to be achievable", and the header does not model it.

**cuBLASLt.** cuBLAS docs §3.1.2–3.1.3 (https://docs.nvidia.com/cuda/cublas/index.html):
- Heuristic selection runs on the host and "could take tens of microseconds". A heuristics cache with 8192 entries by default avoids repeating it.
- `CUBLASLT_LOG_LEVEL` levels: 1 Error, 2 Trace (logs kernel-launching API calls), 3 Hints, 4 Info ("may contain details about heuristic status"), 5 API Trace.
- `CUBLASLT_LOG_MASK` is a bit-or of 1/2/4/8/16. `CUBLASLT_LOG_FILE` takes a path (`%i` is replaced with the pid); without it, the log goes to stdout.
- The docs don't describe how the heuristic chooses, nor the per-kernel tile/cluster/stage space.

## Derived figures (see the YAML for formulas)

- **Dense tensor FLOP/clk/SM on sm_90:** FP16/BF16 4096, FP8 8192, INT8 8192, TF32 2048, FP64 256.
  - Derivation: A100 published peaks give 2048/8192/4096/1024/128 per SM per clock. The whitepaper then states "2x the MMA rates of the A100 SM ... 4x ... FP8" (WP p.22).
- **The datasheet assumes two clocks.** The H100/H200 tensor peaks back out to **1830 MHz**: 989.5 TF = 132 × 4096 × 1.830 GHz. The FP32 and FP64 peaks back out to **~1980 MHz**.
  - NVIDIA never states either clock for H100 SXM.
  - A cost model that uses "datasheet TFLOPS" is implicitly using 1830 MHz for tensor work.
- **Occupancy:** `occupancy.py` matches the real header on 200k random launches. It reproduces the Best Practices Guide example (37 regs: 128-thread blocks give 12 CTAs/75%, 320-thread blocks give 4 CTAs/62.5%) and the Programming Guide carveout example (50% gives the next larger capacity).

## What is not published (a model must either fit these or leave them as free parameters)

- Achievable fraction of peak for HBM (3.35/4.8 TB/s), NVLink and PCIe on H100/H200. Neither the docs nor cuda-samples give one.
- Sustained tensor clock under load or power cap, and any clock vs. power/temperature curve. Max boost of 1980 MHz and base of 1590 MHz appear only on third-party sites.
- L2: number of partitions, near/far hit latency, cross-partition bandwidth, L2 bandwidth. WP p.37 says only "partitioned crossbar". The HTG does not describe partitioning.
- Shared-memory, L1 and TMA bandwidth per SM per clock. wgmma issue latency and pipeline depth. Throughput when the wgmma B operand comes from registers vs shared memory.
- How SMs are distributed across GPCs (66 TPCs over 8 GPCs is uneven). This determines how many clusters of size 8/16 fit at once.
- Kernel-launch latency on H100. The only NVIDIA graph-launch figures (~2.5 µs + ~1 ns/node repeat launch) come from an RTX 3060 + Xeon test (BLOG_G).
- H200 SM count, L2 size and clocks. Its page lists only throughput, memory, interconnect and TDP, all identical to H100 except memory (141 GB, 4.8 TB/s). It is marked "Preliminary specifications".
- The cuBLASLt heuristic and kernel catalogue. Only the logging interface is documented.

## Small inconsistencies to be aware of

- Maximum registers per thread: the docs give 255 (PG_CC Table 34, HTG). `cuda_occupancy.h` allows numRegs up to 256 for cc 9 (HDR:642-666). The port follows the header.
- WP H100 numbers are "preliminary": 1000/2000 TF dense FP16/FP8 and 3 TB/s. Shipping datasheet: 989.5/1979 TF and 3.35 TB/s. Use the datasheet.
- The whitepaper copy used is a university mirror, sha256 recorded in the YAML. NVIDIA's own download link is gated.
- `cuda_occupancy.h` is under the NVIDIA license. `occupancy.py` re-implements it with line citations rather than copying it. The header itself stays in `src-cudart/` and is not part of the deliverables.
