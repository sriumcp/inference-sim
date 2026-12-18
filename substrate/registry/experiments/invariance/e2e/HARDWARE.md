# Serving hardware behind the e2e sources (host CPU, DRAM, NIC, driver), metadata only

Surveyed 2026-12-18. This survey read hardware and environment metadata only; it read no benchmark metric value (latency or throughput). Log searches printed only the matched line, and the script suppressed any line containing a metric word.

- Machine-readable map: `e2e/hardware_map.json`. It holds the cluster specs, the runner pools by date, a cluster distribution for each of 340 runs, and 713 points whose cluster is recorded or inferred.
- Downloads: `~/.cache/blis-invariance/e2e/hw/`, with subdirectories `gh/`, `infx-api/`, `web/`, `ci-infra/` and `fpm/`.
- Scripts: `~/.cache/blis-invariance/e2e/scripts/hw/`.

## 1. InferenceX

### Sources that exist and sources that do not

- **GitHub job metadata** (`runner_name` per job, read unauthenticated) exists for runs from about May 2026 onward.
  - Runs from 2025 to Feb 2026 return 404, because they were deleted.
  - Job logs and artifacts need authentication (403).
  - 25 runs were fetched; the rate limit allowed no more.
- **InferenceX API server logs** (`/api/v1/server-log*`) exist for 1,808 of the 14,911 H200 result ids, all from 2026-02-25 on.
  - From 2026-08 on, the srt launcher saves `fingerprint_<role>_w<N>.json`. It records the CPU model, logical and affinity CPUs, the Slurm CPU count, the driver, the GPUs and the OS. 422 fingerprints were found.
  - Older vLLM logs record only `Reducing Torch parallelism from N threads`, which is the torch default and close to the number of physical cores visible. This line was harvested for 1,064 vLLM points.
- **Not recorded anywhere public:** BIOS, PCIe topology, NUMA layout, GPU power limits and application clocks. DCGM samples only actual SM and memory clock and power draw.

### Runner labels mapped to providers and nodes

**`h200-dgxc-slurm`** (runners `_00`..`_13`, nodes `worker-0`..`13`)
- Provider: NVIDIA DGX Cloud (recorded: commit b6596a104 calls `launch_h200-dgxc-slurm.sh` "the H200 DGX Cloud launcher"), hosted on **Nebius** (Soperator Slurm). The Nebius part is inferred: the fingerprints carry `/opt/soperator-outputs` paths, and the CPU SKU and 128 vCPUs match the Nebius `gpu-h200-sxm` preset.
- CPU: Xeon Platinum 8468, 128 logical CPUs (torch default threads: 64). Recorded.
- DRAM: 1,471,356 MiB allocatable per node.
- NIC: 8x CX-7 400G IB, Quantum-2. Recorded in collectivex.
- Driver: 570.195.03, then 580.173.02 from Sep 2026. Recorded.
- Confidence: high for the hardware, medium for the provider.

**`h200-nb`** (retired 2026-08-26, commit c58d246c1)
- Provider: Nebius. Recorded in the commit message.
- CPU: Xeon 8468 and 128 vCPU, from the Nebius spec. Torch threads 64.
- DRAM: 1,472,512 MiB allocatable.
- NIC: 8x CX-7 400G IB, BlueField-3 200G, from the spec.
- Driver: not recorded.
- Confidence: medium.

**`h200-cw`** (retired 2026-10-15)
- Provider: CoreWeave, node type `gd-8xh200ib-i128`. Inferred.
- CPU: Xeon Platinum 8562Y+ and 128 vCPU, from the spec. Torch threads 64 at TP8, and **20 at TP2 and 40 at TP4 from 2026-04-27**, when the launcher dropped `--exclusive` (commit a2e296d5e).
- DRAM: 2,048 GB; 1,998,848 MiB allocatable.
- NIC: 8x CX-7 400G NDR, 100GbE.
- Driver: not recorded.
- Confidence: medium.

**`h200-nv`** (removed 2026-03-24, commit 7fe61c48a)
- Provider: an NVIDIA-provided cluster, DGX H200 (partition `dgx-h200`, `/raid`). The provider is recorded; the node type is inferred.
- CPU: 2x Xeon 8480C, 112 cores. Torch threads 112 were recorded on 6 points in March 2026.
- DRAM: 2 TB.
- NIC: 8x CX-7 400G plus 2x dual-port CX-7, PCIe Gen5, GPUs 0-3 on CPU0.
- Driver: not recorded.
- Confidence: medium.

Evidence:
- InferenceX `f64d8a1c40e7` `inferencex-e2e/configs/runners.yaml`, `collectivex/configs/platform_config.json`, and the launcher history in `runners/launch_h200-*.sh`.
- https://docs.nebius.com/compute/virtual-machines/types.md (sha256 b8543a7e…6bb1)
- https://docs.coreweave.com/platform/instances/gpu/gd-8xh200ib-i128
- https://docs.nvidia.com/dgx/dgxh100-user-guide/introduction-to-dgxh100.html

### Pools by date

The pooled `h200` label dispatches each job (one config point) to any free runner.

| Period | Clusters in the pool |
|---|---|
| until 2026-02-25 | cw, nb, nv |
| 2026-02-25 to 03-24 | adds dgxc |
| 2026-03-24 to 08-26 | cw, nb, dgxc |
| 2026-08-26 to 10-15 | cw, dgxc |
| from 2026-10-15 | dgxc only |

### The cells in use

- **vLLM v0.10.2 epoch (2025-09-29..10-28):** the runner is **unrecoverable**. The runs were deleted and no logs exist. The pool was 2 cw, 4 nb and 4 nv runners: three different CPU SKUs, all exclusive at the time.
- **MiniMax-M2.5 TP4, v0.22.0 (3 runs):** recorded per point. Each run mixes clusters: about 14-15 dgxc, 2-3 cw and 1 nb points per run. 9 of the 18 cells sit on more than one cluster across their 3 repeats, so a cross-repeat noise floor includes a hardware change.
- **DSV4 DEP8, v0.20.1 (3 runs):** recorded. Mixed dgxc, nb and cw.
- **DSR1 SGLang v0.5.22, and agentic v0.35.0 / v1.0.0:** recorded. All on dgxc.

### The declared cells (`cells_dev.yaml`, `cells_heldout.yaml`), re-derived with authenticated gh on 2026-12-18

Scope: 180 cells, which hold 207 (cell, repeat) records from 16 runs (May to Jul 2026). Only fit and anchor roles were included; no sealed cell was listed or read.

**Every repeat now has a recorded runner.** Each of the 207 records matches exactly one successful job, at the latest attempt no later than the record's attempt. The mapping is in `hardware_map.json`, under `inferencex.cells.pairs`.

| Before | Count | After |
|---|---|---|
| pool only | 119 | recorded |
| inferred | 46 | recorded |
| already recorded | 42 | recorded |

- **Recorded runners:**
  - dgxc: 132 records (dev 91, held-out 41).
  - cw: 57 records (dev 31, held-out 26).
  - nb: 18 records (dev 13, held-out 5).
- **Repeats on more than one cluster:** 5 cells.
- **Check of the earlier inferences:** all 46 agree with the recorded runner.
- **Torch thread counts match every recorded cluster:**
  - cw: 20 at TP2, 40 at TP4 and 64 at TP8.
  - dgxc and nb: 64 at every TP.
  - TP1 has no thread line in its logs.
- **No host-level record exists for these runs:**
  - The job logs return HTTP 410 Gone.
  - The artifact count is 0 for all 16 runs, because of the 90-day retention.
  - The InferenceX server logs of all 207 records contain no NUMA, PCIe, clock, power-limit, driver, hostname or lscpu line.
  - The host behind each runner therefore stays at cluster level: recorded for dgxc from the Aug-Dec 2026 fingerprints, and taken from the provider spec for cw and nb. No per-host record exists for May to Jul.
  - GPU clocks and power limits, NUMA layout and PCIe topology appear nowhere in the public data.

## 2. vLLM CI perf (ci.vllm.ai, perf-eval `a685abb5`)

- **Queue:** `H200`, set in `lib/gpu_profiles.yaml` and unchanged since 2026-05-06.
- **Provider:** vllm-project/ci-infra `c43eb6a3` `buildkite/pipeline_generator/plugin/k8s_plugin.py` maps the H200 device to `nebius_h200_plugin_template`, with nodeSelector `instance-type: gpu-h200-sxm`. So the queue is **Nebius `gpu-h200-sxm`**: Xeon 8468, 128 vCPU, 1600 GiB, 8x CX-7 400G IB.
- **Confidence:** that queue is recorded for CI test steps. That perf-eval steps (plain docker steps) run on those same nodes is inferred.
- **Not available:** `/api/perf` rows have no host or driver field, and Buildkite job pages need authentication.

## 3. AISimulate FPM (`nvidia/aisimulate-fpm-dataset@dbfcdd9e`)

- **MiniMax-M2.7 H200 vLLM 0.25.1 dep4:** driver 595.58.03, kernel 6.11.0-1016-nvidia, pod-style hostname, `numa_bind` false.
- **GLM-5.3-Flash and DSV4.1 H200:** only Slurm job ids are recorded.
- **Not recorded:** host CPU and provider. The `systems.h200_sxm.yaml` file in the dataset is a model of the system, not an inventory of the hosts.

## Implication for host-CPU keys

The near-pin dgxc data and the vLLM CI H200 data run on the same Nebius node class: Xeon 8468 (Sapphire Rapids, 2.1 GHz) in a 128-vCPU VM. One `h200 / Xeon-8468-VM` key therefore covers both, which is recorded for dgxc and inferred for vLLM CI. Mid-2026 InferenceX points need a key per point: the 8562Y+ on cw versus the 8468 elsewhere, plus the shared-CPU allocation on cw after 2026-04-27. The v0.10.2 epoch cannot be keyed.
