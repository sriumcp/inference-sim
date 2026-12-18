# COEFFICIENTS.md: the register of theta (GATES amendment 8)

One entry per coefficient of `breadth/launch.py` (24 today), then the redundancy audit in two separate lists:
**physical** redundancy (one hardware quantity appearing twice, or expressible through others), which is
removed by a reparametrisation; and **statistical** redundancy (physically distinct quantities the current
data cannot separate), which is kept and paired with the data that would separate it. The proposals change
neither `launch.py` nor any lowering; they are tested by reparametrising outside the evaluator
(`breadth/coef_audit.py`, results in `breadth/results/coef-audit-*.json`).

Fitted values: `r2` = `breadth-h200_sxm-r2-light.json`; `warm` = `bounds-r3-warm.json` (the better basin,
BOUNDS_R3.md section 1); `r3a` = `breadth-h200_sxm-r3a.json` (section 4). All on the H200 SXM rows of AISimulate.

## Sources (keys used below)

| key | source |
|---|---|
| DS | NVIDIA H200 product page, specifications table: https://www.nvidia.com/en-us/data-center/h200/ (dense = sparse / 2) |
| HF | `lowering/hopper_facts.yaml` / `.md` (per-SM per-clock tensor rates; the datasheet tensor peaks imply 1830 MHz, the FP32 peak ~1980 MHz) |
| LUO | Luo et al., "Benchmarking and Dissecting the Nvidia Hopper GPU Architecture", arXiv:2402.13499, https://arxiv.org/html/2402.13499v1 (H800: Tables IV, V, VII, VIII) |
| FA3 | Shah et al., FlashAttention-3, arXiv:2407.08608, https://arxiv.org/html/2407.08608v2 (H100 SXM5 "989 TFLOPS of FP16 matmul but only 3.9 TFLOPS of special functions", footnote 16 ops/SM/clk x 132 x 1830 MHz; FA3 740 TF = 75% bf16; FA2 35%) |
| PG | CUDA C++ Programming Guide, arithmetic instruction throughput (cc 9.0: 16 results/clk/SM for MUFU rcp/rsqrt/lg2/ex2/sin/cos): https://docs.nvidia.com/cuda/cuda-c-programming-guide/index.html#arithmetic-instructions |
| NCCL | NVIDIA/nccl-tests issue #212 (maintainer): 8xH100 ring all-reduce busbw 365-370 GB/s "what a 450 GB/s line rate gives you"; NVLS peak busbw ~480, algbw ~275 GB/s: https://github.com/NVIDIA/nccl-tests/issues/212 |
| NCB | waynehacking8/nccl-collectives-bench (8xH100: small-message floor ~23 us eager, 12-15 us CUDA graph): https://github.com/waynehacking8/nccl-collectives-bench |
| BLOG_G | https://developer.nvidia.com/blog/constant-time-launch-for-straight-line-cuda-graphs-and-other-performance-enhancements (~2.5 us + ~1 ns/node graph launch, RTX 3060 + Xeon; no H100 figure) |
| NVB | NVIDIA/nvbandwidth (CE/SM copy and latency tests; the tool NVIDIA names for link bandwidth), https://github.com/NVIDIA/nvbandwidth |

LUO is an H800 (114 SMs, power-capped); its per-clock and per-SM figures carry to the same GH100 SM; its
whole-chip figures are scaled by SM count and clock where used. Clock for H200 latencies: 1.98 GHz (HF).

## 1. Register

Columns: what it is (one hardware quantity) | units | enters the evaluator as | keyed to | physical range (source)
| bounds in launch.py | fitted r2 / warm / r3a | identified by (Fisher share, section 4).

### Tensor core (GPU SKU)

**eps_bf16, eps_fp8, eps_tf32** — sustained tensor-core rate / datasheet dense peak, per input dtype. Dimensionless.
Enters `tc = u_tc_<dt> / (peak_<dt> * eps_<dt>)`, `peak` = 989.5 / 1979 / 494.7 TF (DS). Physical range: the
peaks assume 1830 MHz (HF), boost is 1980 MHz, so <= 1.082; LUO wgmma m64n256 reaches 0.96 (fp16), 0.98 (tf32),
0.96 (fp8) of peak with zero data and 0.88 / 0.96 / 0.94 with random data (power cap): the three dtypes sit at
the same fraction within 5%. Bounds (0.3/0.3/0.2, 1.1): upper matches, lower is ~3x below any measured value.
r2 1.10 (bound) / 0.97 / 1.10 (bound); warm 0.77 / 0.92 / 0.24 (eps_tf32 outside any physical range: 6 mis-lowered
mhc rows, BOUNDS_R3 item 1).

**eps_mma2** — mma.sync (MMAv2) issue rate / wgmma rate, same dtype. Dimensionless. Enters `tc *= 1 + mma_v2 (1/eps_mma2 - 1)`.
Keyed to the SM (silicon issue path). Range: LUO Table VII vs VIII, dense fp16 494.4/729.3 = 0.68, tf32 246.4/364.4 = 0.68
(no fp8 mma.sync exists: an fp8 launch with mma_v2 > 0 must be lowered as an fp16 MMA after an up-convert).
FA2 (mma.sync) 35% vs FA3 75% (FA3) is consistent. Bounds (0.1, 1.0): too wide; physical (0.6, 0.75). Fitted 1.0
(bound) in r2 and warm: not physical; the push comes from Triton extend-attention (BOUNDS_R3 item 5).

### CUDA cores and SFU (GPU SKU)

**eps_cc** — achieved / datasheet FP32 rate (67 TF = 132 x 128 x 2 x 1.98 GHz). Enters `cc = u_cc / (fp32 * eps_cc)`.
Physical range of a clock ratio: 0.8-1.0 (base 1590 / boost 1980, HF third-party). Fitted 0.46 / 0.53: outside it.
The gap is instruction mix (index arithmetic, conversions, shuffles, predication counted as FP32 FLOPs or not counted):
an analysis gap in phi, not a hardware rate (fails amendment 8.1 as currently defined).

**sfu_rate** — MUFU results per second, whole chip. Enters `sf = u_sfu / sfu_rate`. Range: 16/clk/SM (PG; FA3 footnote)
x 132 x 1.83-1.98 GHz = 3.9-4.2e12/s. **The prior 1.67e13 (comment "16/SM/clk x 4 sub-cores") is 4x too high**: PG's 16 is
per SM, not per sub-partition. Bounds (3.1e11, 9.1e14) do not bound it. Fitted 4.37e12 (r2, physical) / 2.65e12 (warm, 0.65x).

### Memory hierarchy (GPU SKU)

**eta_hbm** — achieved / datasheet HBM bandwidth (4.8 TB/s, DS). Enters `bw = min(hbm * eta_hbm, active * bw_sm)`.
Range 0.85-0.93 (LUO global 91% on H800; CUDA Best Practices effective-bandwidth method, HF). Bounds (0.5, 1.0): ok, wide.
Fitted 0.918 / 0.889: inside.

**bw_sm** — achievable DRAM bandwidth of one SM (Little's law: bytes in flight / latency). B/s. Enters the `active * bw_sm` cap.
Upper limit: the SM's L1/LSU port, LUO 124-128 B/clk/SM = 0.25 TB/s at 1.98 GHz; a useful cap is ~25-100 GB/s
(36 GB/s per SM is the HBM share at 132 SMs). Bounds (7.3e8, 2.2e12): the upper bound is 9x above the L1 port.
Fitted 1.93e12 (r2, 0.88 of its upper bound) / 9.3e11: physically impossible, i.e. the cap never binds; with the
current lowerings bw_sm is inactive (posterior sd 0.23 log, 30x the next-weakest free coefficient).

**l2bw** — L2 -> SM bandwidth, whole chip. B/s. Enters `t_l2 = l2_bytes / min(l2bw, active * 2 l2bw / S)` (the per-SM
factor 2 is a model-form constant without a source). Range: LUO 4472 B/clk (H800, 114 SMs) -> ~8.9 TB/s at 1.98 GHz
on 132 SMs (scaled by clock; partition count is unpublished, HF). Bounds (1.8e11, 5.5e14): unbounding. Fitted
1.45e13 / 1.32e13: 1.5-1.6x above the measured value (l2_bytes under-counted, or the term is a stand-in for something else).

**lat** — one dependent global-memory round trip (load-to-use). s. Enters `dep * lat` per launch and `u_gdep * lat`
per unit. Range: LUO L2 hit 263 clk, DRAM 478.8 clk -> 133 ns (L2) to 242 ns (DRAM) at 1.98 GHz (273 ns at the H800's clock).
Prior 700 ns is 3x too high; bounds (12.8 ns, 38 us) unbounding. Fitted 204 / 213 ns: inside.

**t_chain** — one dependent on-chip step (shared-memory round trip + barrier / reduction round). s. Enters `u_chain * t_chain`.
Range: LUO smem 29 clk = 15 ns; a round with `__syncthreads` / named barrier ~30-60 ns (no published Hopper figure:
range is an estimate, mark third-party). Bounds (0.55 ns, 1.6 us). Fitted 112 / 121 ns: 2-7x above the smem range and
close to an L2 hit (133 ns): the counted steps likely include L2 round trips (an analysis gap).

### SM scheduling and launch (GPU SKU + driver)

**c_cta** — per wave of CTAs: CTA dispatch plus per-CTA prologue/epilogue. s. Enters `waves * c_cta`. No NVIDIA figure;
CTA dispatch is O(100 ns); prologue (first TMA load) and epilogue (store drain) are each ~one `lat`. So 0.3-1 us is the
physical envelope. Bounds (18 ns, 55 us). Fitted 1.12 / 1.13 us: at the top of it (absorbs pipeline fill).

**t_launch** — GPU-side cost of one kernel in a replayed graph (front end, launch latency, grid drain). s. Enters every launch.
BLOG_G: ~1 ns/node host, "up to 60 ns/node" device gain; NCB: graph-replayed small all-reduce floor 12-15 us total.
No H100/H200 per-kernel figure is published (HF); measured graph back-to-back kernel gaps are ~1-3 us in common
practice (third-party). Bounds (55 ns, 164 us). Fitted 1.88 / 1.84 us.

**t_host** — extra host cost of one eager launch (framework dispatch + cudaLaunchKernel). s. Enters `(1 - graph) * t_host`.
Keyed to the host CPU + driver. Range: ~5-20 us per eager PyTorch op incl. launch (third-party; BLOG_G gives only ~2.5 us
host graph launch). Fitted 21.9 / 21.5 us. **Only 17 families use graph=0**, among them rows with a synchronous D2H
copy (`lower_linear.py:1060`, `lower_comm_misc.py:669-684`): part of t_host is sync/D2H time, not launch cost.

**t_pyop** — host cost of one framework (Python/ATen) op in an eager region beyond its launch. s. Enters `host_ops * t_pyop`.
Keyed to the host CPU. Range 2-15 us per ATen op (third-party). Fitted 1.62 / 1.48 us: below the range and 14x below
t_host, the inverse of the physical order (an eager launch includes one framework op).

### Fabric (NVLink port / NVSwitch / NIC / PCIe)

**link_bw** — NVLink bytes/s per GPU, busiest direction, via NVSwitch. Enters `link_bytes / cap(link_bw)`. Range: 450 GB/s line
rate (DS 900 bidirectional); NCCL: ring all-reduce busbw 365-370 GB/s = 0.81 of line rate. Bounds (20e9, 480e9): ok.
Fitted 391 / 384 GB/s: inside.

**link_alpha** — one dependent NVLink round trip (flag write + poll across the switch). s. Enters `link_steps * link_alpha`.
Range ~0.7-2 us per step (NVB latency test is the instrument; NCB 12-15 us floor over ~14 ring steps ~1 us/step).
Fitted 1.05 us: inside.

**nvls_bw** — NVSwitch multicast / in-switch reduction bytes/s per GPU. Enters `nvls_bytes / cap(nvls_bw)`. The NVLS bytes leave
and enter the GPU over the same 18 NVLink ports, so the per-port ceiling is the same 450 GB/s; NCCL: NVLS all-reduce
algbw ~275 GB/s (each GPU sends S and receives S: 275 GB/s per direction = 0.61 of line). Bounds (7.3e9, 2.2e13).
Fitted 807 / 802 GB/s: **1.8x the port line rate, physically impossible** (nvls_bytes counts less than the busiest
direction's wire bytes). See P4.

**net_bw** — scale-out NIC bytes/s per GPU (RDMA, rail-optimised). Catalog `networks/ib-400g`: 400 Gb/s = 50 GB/s.
Enters `net_bytes / net_bw`. Fitted 49.6 GB/s: at the nominal line rate (typical achieved 0.9-0.95; fit sits just above).
**net_alpha** — one dependent inter-node round trip. RDMA RTT 2-5 us on IB HDR/NDR (third-party), plus the NCCL/DeepEP proxy
poll. Fitted 10.2 us: above the wire RTT (proxy and CPU-side polling; keyed to NIC + host CPU).

**pcie_bw, pcie_alpha** — PCIe Gen5 x16 per GPU (DS: 64 GB/s per direction, ~0.8-0.9 achievable via NVB) and its round trip
(~1-2 us). **No launch in the sample has pcie_bytes or pcie_steps** (zero rows): posterior = prior exactly (sd 0.5/0.7).
Fails amendment 8.4 (not identified).

**comm_bw_sm** — injection rate of one SM driving remote NVLink stores/loads (NCCL channel, DeepEP SM, custom all-reduce block).
B/s. Enters `cap(bw) = min(bw, comm_sms * comm_bw_sm)`. Range: 450 GB/s needs 16-24 NCCL channels on H100 -> ~20-30 GB/s
per SM (third-party; NVB SM-copy tests measure it). Fitted 27.5 / 27.1 GB/s: inside.

### Model form

**p** — smooth-max sharpness, `smax(a, b) = (a^p + b^p)^(1/p)`, used on (compute, HBM) and (that, L2) in every form.
Dimensionless. No hardware quantity: it encodes how much two pipes' times overlap, which differs per kernel (a
warp-specialised TMA pipeline overlaps almost fully; a non-pipelined kernel adds). Bounds (2, 60). Fitted 2.19 / 3.60.
**Fails amendment 8.1.** See P6.

## 2. Physical redundancy (removed by reparametrisation)

Each is one hardware quantity that theta carries twice, or one that is fixed by others plus documented constants.
The light refit (section 3) confirms nothing breaks; it does not decide.

- **P1. eps_bf16 = eps_fp8 = eps_tf32 -> one `f_tc` (sustained tensor clock / 1830 MHz).** The three dtypes run on the same
  tensor pipe at the same clock; their per-clock rates (4096/8192/2048 FLOP/clk/SM, HF) are already in the datasheet peaks.
  LUO shows the three reach the same fraction of peak (0.94-0.98) when issue is not the limit. A per-dtype efficiency would
  be a per-dtype *clock*, which does not exist; what differs between fp8 and bf16 kernels (scale promotion, fp32
  accumulation passes, up-converts) is work the lowering must count. Reparametrisation: `peak_dt * f_tc`. Bounds (0.8, 1.082).
- **P2. sfu_rate -> 16 x SMs x 1830 MHz x f_tc** (MUFU on the same SM clock; PG, FA3). Removes one coefficient; also fixes the
  4x-wrong prior. Variant `clock` = P1 + P2.
- **P3. t_host -> t_pyop + t_drv.** An eager launch is one framework op plus one driver launch. The evaluator's eager surcharge
  becomes `(1 - graph)(t_pyop + t_drv) + host_ops * t_pyop + t_launch`; `t_drv` (host CPU + driver cost of `cudaLaunchKernel`,
  ~2-5 us) replaces `t_host`, so t_pyop appears once. Coefficient count unchanged; the overlap of meaning is removed and the
  order t_host >= t_pyop becomes structural. The synchronous D2H rows (graph=0) must get a `dep`/sync term in the lowering
  instead of loading t_host (lowering item, not proposed here as a coefficient).
- **P4. nvls_bw -> link_bw.** Same NVLink ports, same per-direction line rate. NVLS's advantage is fewer wire bytes and
  fewer steps, which the topology rule (SCHEMA.md) already says to lower into bytes/steps. The lowering must count NVLS
  wire bytes in the busiest direction per phase. Today `lower_comm_misc.py:170-172, 228-233, 436, 447, 461` charges
  (n+1)/n S for a two-shot multicast all-reduce and (n-1)/n S for RS/AG. The multimem.ld_reduce phase (egress
  (n-1)/n S) and the multimem.st phase (ingress (n-1)/n S) use different directions, so the per-phase busiest-direction
  sum is 2(n-1)/n S, not (n+1)/n S, unless the code pipelines them (check NCCL `src/device/all_reduce.h` NVLS path and the
  FlashInfer MNNVL kernel). NCCL's measured NVLS algbw (~275 GB/s, NCCL) is below the port line rate, never above it.
  Note also that `cap()` takes min(nvls_bw, comm_sms x comm_bw_sm): for NCCL's 16 NVLS CTAs that is 440 GB/s, so nvls_bw
  is set only by the custom/FlashInfer all-reduce rows with 132 SMs.
- **P5. pcie_bw, pcie_alpha: removed from fitted theta.** Not redundant with another coefficient, but carry no data;
  they become catalog constants (DS 64 GB/s x NVB-measured efficiency, 1-2 us) until a lowering emits PCIe traffic.
- **P6. p -> structure.** p has no hardware meaning (8.1). It is replaced by the overlap the code declares: each launch gets
  its body as `max` of the pipes it pipelines (warp-specialised producer/consumer with S stages: the descriptors in
  `lowering/descriptors/` state consumer mode, stages and waits) plus a fill/drain term (`stages` x tile load = `lat` +
  bytes / bandwidth, already priced by lat, bw and c_cta), and as a **sum** of the phases that the code serialises
  (`wait<0>` before promotion, fp8 KV dequant before the MMA, BOUNDS_R3 item 6). That is the cycle evaluator over
  the descriptors; until it covers a launch, the launch needs an explicit `serial` flag in phi, not a global p.
  (`row_time` also hard-codes a smooth max with exponent 30 over CUDA streams: the same model-form issue; streams that
  the code runs concurrently share SMs, which is again structure, not a coefficient.)
- **P7 (structure, not yet testable). bw_sm -> bytes in flight per SM / lat** (Little's law). bw_sm is the same latency
  `lat` seen through the SM's in-flight capacity, which the code fixes (stages x stage bytes for TMA kernels from the
  descriptors; occupancy x loads in flight for plain kernels). Needs a new phi field `inflight_bytes`, so not refittable
  without a lowering change; it would also remove the out-of-range value (1.9e12).
- **Not physically redundant (kept):** eps_mma2 vs eps_tc (a different issue path, LUO 0.68; it multiplies f_tc);
  lat vs t_chain (DRAM/L2 round trip vs shared-memory round: 133-242 ns vs 15-60 ns, LUO); c_cta vs t_launch (per wave vs
  per kernel); link_alpha / net_alpha (different links; pcie_alpha see P5); link_bw vs comm_bw_sm (port vs one SM's
  injection; comm_bw_sm is a Little's-law cap like bw_sm and would take P7's form with the remote latency); eta_hbm vs
  bw_sm vs l2bw (chip HBM, one SM's share, L2 level); eps_cc vs sfu_rate (FMA pipe vs MUFU pipe; with P2 both follow the
  SM clock, and eps_cc's remaining 0.46-0.53 is instruction mix, an analysis gap).

After P1-P6 theta has 17 fitted coefficients, each one hardware quantity:
f_tc, eps_mma2, eps_cc (flagged: analysis gap), eta_hbm, bw_sm (P7 pending), l2bw, lat, t_chain, c_cta, t_launch,
t_drv, t_pyop, link_bw, link_alpha, net_bw, net_alpha, comm_bw_sm; plus pcie_* as catalog constants.

## 3. Light refit of the physical merges

Method (`coef_audit.py merge`): the variant is a linear map in log space (tie = same coordinate plus a documented
log offset, fixed = removed), except P3 (`t_host_eval = t_pyop + t_drv`). Waves form, one start warm from the reference
theta projected onto the variant, Adam 150 + L-BFGS 150 (as Fitter.fit), the r3a sample (34,964 rows, 179 families,
537,881 launches; rebuilt by `bounds_r3.build`, identical to run_breadth's loading). In-sample and S2 (3 family folds,
run_breadth's fold assignment), loss = data + prior. Variants: `base`, `eps_tc` (P1), `clock` (P1+P2), `host` (P3),
`nvls_link` (P4), `physical` (P1-P5 together), and, for P6 only as a bracket, `p_hard` (p = 60) and `p_sum` (p = 1).
P5 needs no refit: no launch has PCIe traffic, so the data loss is unchanged exactly and only the prior term changes.

STATUS: not run yet. r3a died twice without output (memory); per the coordinator no fit runs until
`breadth/results/breadth-h200_sxm-r3a.json` exists. Command once it does:
`OMP_NUM_THREADS=4 python breadth/coef_audit.py merge base eps_tc clock host nvls_link physical p_hard p_sum`
(results: `breadth/results/coef-audit-merge.json`).

## 4. Statistical redundancy (kept; data named to separate it)

STATUS: waits for the r3a theta. `coef_audit.py hess` computes, at that theta: the exact Hessian of the total loss,
the posterior covariance/correlation on the free coordinates, the eigen-decomposition, the weak directions of the
prior-whitened data Hessian (eigenvalue < 1: the data say less than the prior), each direction's information by family,
the expected gain from loading every AISimulate row of the same families (3,876,604 rows in the full tables against
34,964 sampled; raw 1/sigma^2 weights, J of the sampled rows extrapolated by row count), and the shrinkage that
published microbenchmarks would give as priors (LUO latencies, mma.sync ratio, L2 bandwidth; FA3/PG MUFU; NCCL link).
Known before the fit (sample structure, `results/coef-audit-sample.pkl`):

| coefficient(s) | rows / families in the sample that exercise it | consequence |
|---|---|---|
| pcie_bw, pcie_alpha | 0 / 0 | unidentified (P5) |
| eps_tf32 | 665 rows / 10 families, all mhc | identified by one kernel class only |
| nvls_bw | 201 rows / 5 families | weak; with the comm_sms cap, only the 132-SM all-reduce rows |
| net_bw, net_alpha | 456 rows / 4 DeepEP families | one library carries both |
| t_host (graph=0) | 2,875 rows / 17 families | includes sync/D2H rows (P3) |
| t_pyop (host_ops) | 2,000 rows / 12 families | disjoint from the t_host families |
| eps_mma2 | 1,785 rows / 21 families | Triton attention + Marlin |
| bw_sm | inactive at the fitted value (cap never binds) | flat direction |

## 5. Recommendation per coefficient

Physical decisions (section 2) are final in substance; section 3 only checks that nothing breaks. Proposed changes
to `launch.py` (not made): THETA, BOUNDS and the evaluator lines named.

| coefficient | decision | reparametrisation / action | proposed bounds (source) |
|---|---|---|---|
| eps_bf16 | **merge -> f_tc** | `tc = sum_dt u_tc_dt / (peak_dt * f_tc)` | 0.8-1.082 (HF clocks, LUO) |
| eps_fp8 | **merge -> f_tc** | as above; fp8-specific work (promotion, scales) counted in phi | - |
| eps_tf32 | **merge -> f_tc** | as above; fix the mhc per-unit FLOPs (BOUNDS_R3 item 1) | - |
| eps_mma2 | keep | silicon issue path; fix the Triton/Marlin MMA-version lowering that pins it at 1.0 | 0.6-0.75 (LUO 0.68) |
| eps_cc | keep, flagged | not a hardware rate as fitted (0.46-0.53 = instruction mix); count issue slots in phi, then bound as a clock ratio | 0.8-1.0 |
| sfu_rate | **merge -> f_tc** | `16 * SMs * 1.83e9 * f_tc`; the prior 1.67e13 is 4x wrong | (derived) 3.9-4.2e12 (PG, FA3) |
| eta_hbm | keep | - | 0.85-0.95 (LUO 0.91) |
| bw_sm | keep for now; **replace by structure** (P7) | `inflight_bytes / lat`, new phi field from descriptors/occupancy | until then <= 0.25 TB/s (LUO L1 port) |
| l2bw | keep | fitted 1.5x above measurement: audit l2_bytes; source the per-SM factor 2 or drop it | 6-10 TB/s (LUO, clock-scaled) |
| lat | keep | prior 700 ns -> 240 ns | 130-300 ns (LUO) |
| t_chain | keep | fitted 112 ns is L2-like: audit u_chain counts (L2 round trips belong to u_gdep/lat) | 10-60 ns (LUO smem 29 clk + barrier) |
| c_cta | keep | move prologue/epilogue latency into dep x lat in the lowering, leaving CTA dispatch | 0.1-1 us |
| t_launch | keep | - | 0.5-4 us (third-party; no NVIDIA figure) |
| t_host | **reparametrise -> t_drv** (P3) | eager surcharge = t_pyop + t_drv; sync/D2H rows get dep in the lowering | t_drv 1-6 us |
| t_pyop | keep | appears once (P3) | 2-20 us (third-party) |
| link_bw | keep | absorbs nvls_bw | 0.3-0.45 TB/s (DS, NCCL) |
| link_alpha | keep | - | 0.5-2 us (NVB, NCB) |
| nvls_bw | **merge -> link_bw** (P4) | `nvls_bytes / cap(link_bw)`; recount NVLS wire bytes per phase | - |
| net_bw | keep | - | 40-50 GB/s (catalog ib-400g) |
| net_alpha | keep | keyed to NIC + host (proxy poll) | 2-15 us |
| pcie_bw | **drop from fitted theta** (P5) | catalog constant 64 GB/s x NVB efficiency | - |
| pcie_alpha | **drop from fitted theta** (P5) | catalog constant ~1.5 us | - |
| comm_bw_sm | keep | candidate for P7's Little's-law form with the remote latency | 15-35 GB/s |
| p | **replace by structure** (P6) | per-launch overlap from the descriptors (max of pipelined pipes + fill; sum of serialised phases) | - |

Also found: `run_breadth.py --init` reads a runner result's `forms.waves.theta` as natural units and takes `np.log`
(line 161), but those values are already log: the r2-light warm start in r3a is NaN (the RuntimeWarning in r3a.log) and is
silently discarded; only `bounds-r3-warm.json` (a bounds_r3 result, read correctly) warm-starts r3a.
