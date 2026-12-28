# COEFFICIENTS.md: the register of theta (GATES amendment 8)

One entry per coefficient of `breadth/launch.py` (24 today), then the redundancy audit in two separate lists:
**physical** redundancy (one hardware quantity appearing twice, or expressible through others), which is
removed by a reparametrisation; and **statistical** redundancy (physically distinct quantities the current
data cannot separate), which is kept and paired with the data that would separate it. The proposals change
neither `launch.py` nor any lowering; they are tested by reparametrising outside the evaluator
(`breadth/coef_audit.py`, results in `breadth/results/coef-audit-*.json`).

Fitted values in section 1: `r2` = `breadth-h200_sxm-r2-light.json`; `warm` = `bounds-r3-warm.json` (the better basin,
BOUNDS_R3.md section 1). The round-3 fits r3b (24 coefficients) and r3p (physical map) are in section 3. All on the
H200 SXM rows of AISimulate.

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
- **P8 (adopted 2026-12-18). l2bw is fixed at the published whole-chip L2 throughput.** It is not redundant with
  another coefficient: it is a hardware spec, so it should not be fitted. The source is LUO (arXiv:2402.13499, H800,
  114 SMs): 4472 B/clk. Scaled to H200 per SM, on the assumption that GH100 L2 slices scale with SM count (the slice
  count is unpublished, HF), and by clock:
  4472 / 114 = 39.2 B/clk/SM; x 132 SMs = 5178 B/clk; x 1.983 GHz = **10.27 TB/s**.
  **One clock.** The collectors record no GPU clock: the FPM `collector.clock` field is a host wall clock, and no
  dataset carries an nvidia-smi or SM-clock field. Every spec-derived constant therefore uses the H200 SXM boost clock
  that NVIDIA's own FP32 peak implies: 67 TFLOPS / (132 SMs x 128 FMA x 2) = 1.983 GHz (DS; HF). This clock is in
  code as `clk_boost`, from `Chip.fp32`. P2's 1830 MHz is not a second assumed clock. It is the unit of f_tc
  (the datasheet bf16 peak / (132 x 4096)), so 16 x SMs x 1830 MHz x f_tc is MUFU at the fitted running clock;
  P2 needs no change.
  The fit agrees with it: l2bw was fitted at 9.88 TB/s at r4b. Fixing it leaves S2 unchanged (0.1836 vs 0.1837,
  section 7). It is applied in both maps, physical and physical-safe (`ThetaMap.fixed["l2bw"]`), and is the default
  for the next refit. The running r3x refit predates it.
- **Not physically redundant (kept):** eps_mma2 vs eps_tc (a different issue path, LUO 0.68; it multiplies f_tc);
  lat vs t_chain (DRAM/L2 round trip vs shared-memory round: 133-242 ns vs 15-60 ns, LUO); c_cta vs t_launch (per wave vs
  per kernel); link_alpha / net_alpha (different links; pcie_alpha see P5); link_bw vs comm_bw_sm (port vs one SM's
  injection; comm_bw_sm is a Little's-law cap like bw_sm and would take P7's form with the remote latency); eta_hbm vs
  bw_sm vs l2bw (chip HBM, one SM's share, L2 level); eps_cc vs sfu_rate (FMA pipe vs MUFU pipe; with P2 both follow the
  SM clock, and eps_cc's remaining 0.46-0.53 is instruction mix, an analysis gap).

After P1-P6 theta has 17 fitted coefficients, each one hardware quantity:
f_tc, eps_mma2, eps_cc (flagged: analysis gap), eta_hbm, bw_sm (P7 pending), l2bw, lat, t_chain, c_cta, t_launch,
t_drv, t_pyop, link_bw, link_alpha, net_bw, net_alpha, comm_bw_sm; plus pcie_* as catalog constants.

## 3. The physical merges: light refits and the real fit (r3p)

**Applied.** P1-P5 are now the parametrisation behind `run_breadth.py --theta-map physical` (class `ThetaMap`): the fitter
optimises 18 reduced coefficients (f_tc, eps_cc, eta_hbm, bw_sm, l2bw, lat, c_cta, t_launch, t_drv, link_bw, link_alpha,
net_bw, net_alpha, comm_bw_sm, eps_mma2, t_pyop, t_chain, p); `LaunchModel` expands them to the 24 names `launch.py`
reads, so every consumer is unchanged. The result stores `theta` (24 names, log) and `theta_sd` (delta method) as before,
plus `theta_reduced`, `theta_reduced_sd` (Laplace) and `theta_map`. `launch.py` is untouched. Without the flag the
runner is unchanged (the fingerprint only gains a key when the flag is set).

**Light refits** (`coef_audit.py merge`, waves, 1 start warm from r3a projected, the r3a sample, S2 = 3 family folds;
family medians of |rel. err|; loss = data + prior):

| variant | free | loss | in | S2 | S2 p90 |
|---|---|---|---|---|---|
| base (24) | 24 | 299,076 | 0.166 | 0.176 | 0.476 |
| eps_tc (P1) | 22 | 300,786 | 0.170 | 0.179 | 0.473 |
| clock (P1+P2) | 21 | 304,428 | 0.172 | 0.188 | 0.450 |
| host (P3) | 24 | 299,078 | 0.166 | 0.176 | 0.476 |
| nvls_link (P4) | 23 | 299,124 | 0.166 | 0.176 | 0.476 |
| physical (P1-P5) | 18 | 304,476 | 0.176 | 0.187 | 0.451 |
| p = 20 (near-max) | 23 | 299,357 | 0.169 | 0.174 | 0.466 |
| p = 1 (sum) | 23 | 318,494 | 0.194 | 0.198 | 0.476 |

P3, P4, P5 are free (loss change < 0.02%). P1 costs 0.6% of the loss, P2 another 1.2%: the data want MUFU at 1.8e12/s,
0.47x the documented 16/clk/SM, and fp8 / tf32 at their own efficiencies. Both are lowering gaps, not hardware: u_sfu
undercounts (exp = ex2 + FMUL, softmax rescale) or SFU work is serial with the MMA; eps_tf32 = 0.22 is the mhc per-unit
FLOP bug (BOUNDS_R3 item 1). p = 20 loses nothing out of sample (S2 0.174): p's value is not what the data need, the
per-launch overlap is (P6). p = 60 gives NaN gradients in `smax`, so 20 stands for the hard max.

**Real fit r3p** (`run_breadth.py --per-family 300 --forms waves --folds 3 --starts 3 --jobs 3 --theta-map physical
--init r3b --tag r3p`; 251 s) against r3b (same sample, 24 coefficients). Family medians; tau = spread of the
per-family offsets.

| | in | S1 | S2 | tau | families <= 2x floor (S1 / in) | at bound |
|---|---|---|---|---|---|---|
| r3b | 0.166 | 0.174 | 0.178 | 0.316 | 12 / 14 of 179 | none |
| r3p | 0.177 | 0.187 | 0.188 | 0.308 | 12 / 12 of 179 | none |

| group (in / S1 / S2) | r3b | r3p |
|---|---|---|
| attention | 0.237 / 0.241 / 0.266 | 0.239 / 0.237 / 0.251 |
| comm_misc | 0.213 / 0.244 / 0.214 | 0.213 / 0.248 / 0.219 |
| gemm | 0.130 / 0.131 / 0.141 | 0.131 / 0.122 / 0.129 |
| linear | 0.171 / 0.188 / 0.208 | 0.165 / 0.177 / 0.184 |
| mla | 0.152 / 0.160 / 0.165 | 0.166 / 0.175 / 0.180 |
| moe | 0.165 / 0.186 / 0.179 | 0.170 / 0.178 / 0.177 |
| sparse | 0.217 / 0.220 / 0.214 | 0.199 / 0.206 / 0.208 |

S2 improves in attention, gemm, linear, sparse and moe; it worsens in mla and comm_misc. Families that got worse are
those whose miss a per-dtype or per-pipe coefficient used to absorb: Marlin MoE x5 (0.07-0.09 -> 0.16-0.31, now
under-predicted; eps_mma2 rose to 0.51, and Marlin is mma.sync fp16, so its residual is in its lowering), mhc
`dg_splitk` (0.06 -> 0.24: the tf32 FLOP over-count is now visible), `context_attention/fa3/fp8` (0.16 -> 0.24), and
`generation_mla/flash_attention` (0.08 -> 0.23). Better: DSV4 paged MQA logits (0.72 -> 0.08, 0.64 -> 0.12), Marlin
int4, Triton attention, DSV4 top-k. 33 families got worse by > 2 points, 22 better.

Values that moved (r3p vs r3b, natural units): eps_tf32 0.22 -> 0.90 (= f_tc), eps_fp8 0.83 -> 0.90, eps_bf16
0.93 -> 0.90; sfu_rate 1.8e12 -> 3.5e12 (inside its documented range); eps_cc 0.99 -> 0.42 (absorbs the SFU and
mix gap: flagged); eps_mma2 0.36 -> 0.51 (LUO 0.68); lat 124 -> 150 ns (LUO: 133-242); nvls_bw 455 -> 389 GB/s (= link_bw);
t_drv 20.2 us (eager surcharge 21.8 us with t_pyop 1.6 us); p 5.7 -> 5.0. Still outside their physical ranges at r3p:
bw_sm 532 GB/s (> 253 GB/s L1 port), l2bw 11.1 TB/s (> ~8.9), t_chain 118 ns (> 60), t_pyop 1.6 us (< 2), eps_cc.

**Default map and second P1+P2 test (lowering as of 13:05, with other agents' in-progress edits).** `--theta-map`
now defaults to `physical-safe` (P3-P5, 21 coefficients); `physical` adds P1+P2 (18); `none` restores the 24.
Both refits use the same current sample (34,964 rows, 756,378 launches), so their difference is P1+P2 alone:

| | in | S1 | S2 | tau | <= 2x floor (S1) |
|---|---|---|---|---|---|
| r3b (24, older lowering) | 0.166 | 0.174 | 0.178 | 0.316 | 12 |
| r3ps (physical-safe) | 0.170 | 0.168 | 0.179 | 0.284 | 13 |
| r3q (physical) | 0.181 | 0.181 | 0.187 | 0.293 | 13 |

P1+P2 improves S2 for attention (0.256 -> 0.238), linear (0.187 -> 0.160) and gemm (0.142 -> 0.132), and worsens it for
mla, moe and sparse. comm_misc S1 rose 0.24 -> 0.30 between r3b and r3ps: that comes from the concurrent comm lowering
edits, not from the map. Under P1+P2, eps_cc again drops to 0.39. The families that pull it down are the ones that want a
slower SFU: FA3 encoder/context (`lower_attention.py`) and the causal_conv1d kernels (`lower_linear.py`). The mla losers
have no miscount of their own: all of generation_mla's shift is in `kv_pool_cast_fp8_bf16` (a torch dynamic-cast kernel
whose u_cc is an issue count calibrated at eps_cc ~ 1), and it doubles when eps_cc halves. The fix belongs in the SFU-
and issue-heavy lowerings that pull eps_cc down, not in lower_mla.

**Stratified sample** (`--stratify regimes`): each (family, collection) quota is drawn from a lowered 4x seed-0 pool,
with up to a third from rows whose main launches (>= 10% of the row's DRAM bytes) have fewer CTAs than SMs (bw_sm) and a
third from rows whose main launches are all single-wave (lat). Family-normalised weights are unchanged. Effect on
moe: few-CTA rows 16% -> 35%, single-wave 11% -> 30%; gemm few-CTA 27% -> 32%. Not yet fitted.

## 4. Statistical redundancy (kept; data named to separate it)

`coef_audit.py hess` at r3b (24) and r3p (18). Two covariances: Laplace (inverse Hessian, trusts the model) and the
family-cluster sandwich H^-1 (sum_f g_f g_f^T) H^-1 (what redrawing the families would do; includes misfit). The Laplace
sds are 0.002-0.05 log for everything with data, so only the sandwich is informative. Results:
`breadth/results/coef-audit-hess.json` (r3b), `coef-audit-hess-physical.json` (r3p).

**At r3b (24 coefficients)**, sandwich |corr| > 0.8: p-bw_sm -0.99, p-eps_fp8 -0.96, bw_sm-eps_fp8 0.95,
t_chain-t_launch -0.92, t_chain-bw_sm -0.83, t_launch-bw_sm 0.82, p-t_chain 0.82 (Laplace: only p-eps_fp8 -0.83).
Sloppiest robust directions (sd in log): comm_bw_sm 1.75; p - bw_sm + comm_bw_sm 0.85; t_pyop - t_host 0.40;
lat - eps_cc 0.36; eps_cc 0.25; t_host + t_pyop 0.21. Unidentified: pcie_bw, pcie_alpha (no rows).

**At r3p (18)** the merges removed the big cluster (it ran through eps_fp8): sandwich sd of p 0.74 -> 0.10, bw_sm
0.70 -> 0.17. Remaining, all physically distinct, so kept:

| rank | weak direction (r3p, robust sd log) | carried today by | data that separate it (public) | expected gain |
|---|---|---|---|---|
| 1 | comm_bw_sm (7.3; inactive: fitted = link_bw, the SM cap never binds) | vLLM custom AR graph (88% of info) | SM-limited transfers: NCCL with NCCL_MIN/MAX_NCHANNELS swept, DeepEP `num_sms` sweeps, nvbandwidth SM-copy tests with few SMs (NVB); AISimulate comm rows beyond the sample | all AISimulate rows: 3.9x info; an NVB-style prior (sd 0.3) -> sd 0.30 |
| 2 | lat (0.37), with bw_sm, l2bw, t_launch | FA4 decode (24%), Triton fp8_block GEMM | latency-bound single-wave launches at small M / short KV (u_gdep, dep > 0, units < SMs): AISimulate decode attention + small GEMM rows not sampled; LUO pointer chase (478.8 clk) as a prior | all rows: 50x; LUO prior (sd 0.15) -> sd 0.14 |
| 3 | t_drv vs t_pyop (0.22 / 0.17; corr -0.51 Laplace) | disjoint families: eager graph=0 (sglang DSA indexer, MSA decode) vs host_ops (wideep context MLA) | rows with both an eager launch and a counted framework op; the same op timed eager and graph-replayed (AISimulate custom-AR `_graph` vs eager collections; vLLM CI eager-mode benchmarks); a host microbenchmark of cudaLaunchKernel and of an empty ATen op on the Xeon 8480C host | all rows: 21x (t_pyop), 48x (t_drv) |
| 4 | bw_sm (0.17), corr 0.69 with l2bw and t_launch | CUTLASS fp8_scaled_mm (27%), Triton decode attention | memory-bound launches with few CTAs (grid < 132): small-batch decode, split-K off; AISimulate gemm small-M rows (n_full/n_sample ~550 for gemm) | all rows: 172x |
| 5 | l2bw - t_launch (corr 0.87) | mhc FMA, MSA Triton | large-reuse launches (l2_bytes >> hbm_bytes) at sizes where launch cost is negligible, against tiny launches; LUO L2 throughput (4472 B/clk) as a prior | prior (sd 0.2): sd 0.11 -> 0.09 |
| 6 | net_alpha - net_bw (DeepEP only, 4 families) | DeepEP normal/LL | a second inter-node library (NCCL internode in AISimulate, if collected; nccl-tests multi-node results) | all rows: 1.4x (data are already all sampled) |
| 7 | link_alpha - link_bw | custom AR / TRT-LLM AR, NCCL | NCCL message-size sweeps from 8 B to 8 GB (latency floor vs plateau, NCB, NCCL); ring vs NVLS at the same sizes | all rows: 14x |
| 8 | eps_cc (0.03 robust, but 35% from one family) | glm5 fast_topk (35%), generation_mla flash_attention | CUDA-core-bound kernels from other libraries (Triton norms, sampling, quant kernels) after counting issue slots | all rows: 72x |

"all rows" = expected information along that direction if every AISimulate row of the same families (3,876,604 against
34,964 sampled) were used, with raw 1/sigma^2 weights; with the family-normalised weights the runner uses, more rows of
an existing family add no weight, so the gain needs either per-row weights or new families. FPM development cells constrain
the step-level terms (t_launch, t_drv, t_pyop via host-bound decode steps) and are not used here (amendment 6).

## 5. Recommendation per coefficient

Physical decisions (section 2) are final in substance; section 3 only checks that nothing breaks. P1-P5 are applied
through `--theta-map physical` (section 3); P6 (p) waits for the cycle evaluator now being added to `launch.py`; P7
needs a new phi field. The proposed bounds are not applied yet (the map keeps launch.py's bounds).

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

Also found (fixed since by another agent): `run_breadth.py --init` read a runner result's theta as natural units and
took `np.log`, so the r2-light warm start in the first r3a attempts was NaN and silently discarded.

## 5b. One unit for t_pyop (r3u, 2026-12-18)

**Mechanism.** Under P3 (t_host = t_pyop + t_drv) the kernel harness priced an eager launch inside a module or layer
forward as t_drv + 1 x t_pyop. Graph-replay rows pin t_drv near 3.9 us; eager SGLang module rows cost about 22 us a
launch. So r3x fitted t_pyop = 18.5 us, meaning "the whole Python issue path of one launch", while the step model
prices t_pyop per binding call or library frame (C2). Same symbol, two units.

**Counting fix (no new coefficient).** `timing_protocols.json.gz` gives the 35 module/layer-forward eager entries
`py_issue = 12` fine units per Python-issued launch. The count is from sglang@v0.5.21 RowParallelLinear.forward ->
Fp8LinearMethod.apply: about 17 frames + 7 binding calls for 2 launches. It is GUESSED for non-linear launches.
`launch.protocol_fields` applies it; `_launch`, `launch_time` and the SMEM constants are unchanged.

**Refit r3u** (snapshot 56a1b0c09, 189 families, waves, P8; S2 chooses physical-safe):

| map | in | S1 | S2 | t_pyop | t_drv | t_launch + c_cta | at bound |
|---|---|---|---|---|---|---|---|
| r3x physical-safe | .158 | .159 | .166 | 18.5 us | 3.86 us | 2.09 + 1.12 = 3.21 us | none |
| r3u physical-safe | .155 | .170 | .169 | 2.96 us | 3.95 us | 2.08 + 0.97 = 3.05 us | none |
| r3u physical | .162 | .173 | .169 | 2.96 us | 3.79 us | 2.06 + 0.97 = 3.03 us | none |

**FPM dev** (uniform_random async, fake giant-KV rows apart, sealed cells closed): median |err| / bias.

| theta | decode | prefill | pooled |
|---|---|---|---|
| BLIS today | .171 | .216 | .212 / -.208 |
| r3b | .101 | .114 | .111 |
| r3x | - | - | .522 / +.517 |
| r3u physical-safe | .104 / -.098 | .102 / -.085 | .103 / -.088 |

Every declared gate (commit 56a1b0c09) passes. t_pyop now lands in the fine-unit range: 2.96 us, not at a bound.
t_pyop is still identified only through the 12-unit count. A per-family glue count in the module-forward
lowerings would replace that GUESSED transfer.

## 6. Candidate t_frame (amendment-8 case, declared 2026-12-18 before the fit; verdict: NOT ADOPTED)

**Meaning and units.** t_frame is the host-CPU cost of one CPython call frame in library code: one call to a
Python function in vllm, flashinfer, deep_gemm or the triton runtime, with the plain statements of its body, and no
crossing into C++. Units are ns per frame on the host CPU. t_pyop stays the cost of one crossing of a torch/pybind
binding that launches nothing: a dispatcher entry, an allocation, a view, or a size/stride query. The two are
different work on the same core. One is bytecode interpretation; the other is argument unpacking, dispatch-key
selection and C++ execution.

**Range.** From public overhead figures:
- Pure-Python arithmetic runs at about 32 M ops/s, about 31 ns per primitive. The same source gives 280 K
  tiny-tensor torch ops/s, about 3.5 us per op (https://horace.io/brrr_intro.html).
- A 1-element CPU torch add costs about 0.54 us per call (https://huggingface.co/blog/akhalilli/the-map-pytorch-01).

A counted frame is about 1 to 20 primitives, so the range is 30 ns to 1 us. A Xeon 8468 or 8480C runs at
2.0-3.8 GHz, below the desktop clocks behind those figures, so the range widens by x1.3-1.8, to **40 ns - 1.5 us**.

**Hardware key.** t_frame depends on the host CPU SKU and its clock, and on the CPython build (3.12 in the image).
It does not depend on kernel, engine or model. The counts per op come from code, in `step/compose.py` `_EB`, with
citations at vllm v0.25.1 (752a3a50), torch 2.11.0, triton 3.6.0, flashinfer 0.6.13 and DeepGEMM a6b593d.

**Identifying data, named in advance.**
- The 1-token prefill floor: P=1 rows, every mode.
- The 2049-token floors per mode: P=2049 rows with KV <= 16k.
- The decode CPU chain: decode rows must stay GPU-bound.

**Fit.** The fit ran on development rows only (244 identifying rows), from a frozen snapshot of step/ and breadth/,
with log-squared loss. Every other coefficient was held at the r3b theta. The script is
`/tmp/fitdir/fit_frame.py`; it is not committed.
- With t_pyop alone, and frames priced at t_pyop: 1.59 us (r3b value 1.57).
- Jointly: t_pyop = 3.78 us and t_frame = 1 ns. That value is the grid's lower bound. Its standard error is
  unbounded, and its correlation with t_pyop is -0.95.

**Prefill S2, median |rel err| per mode.**

| mode | t_pyop only | with t_frame |
|---|---|---|
| dep2 | .217 | .214 |
| dep4 | .284 | .281 |
| pure-tp4 | .141 | .138 |
| tep2 | .149 | .146 |
| tep4 | .139 | .132 |

With each mode held out in turn, the prefill error with t_frame is at or below the error without it in every mode.

**Verdict.** Test 4 fails. The coefficient is not identified, and its value falls below the physical range (1 ns,
against a floor of 40 ns). Test 3 fails too: the miss is not a frame cost.
- With frames priced at 0, the 1-token floor is still predicted at 12.8 ms, against 6.6-10.0 ms measured. That
  floor is made of t_host-priced items: 125 piecewise graph replays and 3 eager attention launches per layer.
- The tep4 2049-token floor is predicted at 98 ms, against 132 ms measured. It sits in C++ below the binding,
  which none of these units covers.

The data point instead at t_host. It prices a graph replay and a C++-issued launch at the same 22 us as an ATen
eager launch. Splitting it would need its own amendment-8 case. t_frame stays out of theta, and frames remain
priced at t_pyop per the C2 convention.

## 7. Candidate l2sm, per-SM L2 -> SM load rate (amendment-8 case, 2026-12-18; verdict: NOT ADOPTED, closed)

**Meaning and units.** l2sm is the rate at which one SM can pull L2-resident bytes through its crossbar port, in
B/s (B/clk/SM x SM clock). Today the evaluator has no such coefficient. The per-SM cap is `2 l2bw / S`, a model-form
constant with no source (section 1, l2bw). At the r4b theta that cap is 150 GB/s, or 76 B/clk at 1.98 GHz. The case
is to replace it with l2sm and keep l2bw as the whole-chip cap:
`t_l2 = l2_bytes / min(l2bw, active l2sm)` (waves), and `r_l2 = min(l2sm, l2bw / active)` (cycle).

**Range.**
- Lower end, about 39 B/clk/SM: the whole-chip L2 throughput shared by every SM. LUO Table VII gives 4472 B/clk on
  114 SMs. Chips and Cheese measured an H100 PCIe (114 SMs) at over 5.5 TB/s from the near L2 half and about
  3.8 TB/s across the whole 50 MB, with far-half latency about twice the near-half figure
  (https://chipsandcheese.com/p/nvidias-h100-funny-l2-and-tons-of-bandwidth,
  https://old.chipsandcheese.com/2023/07/02/nvidias-h100-funny-l2-and-tons-of-bandwidth).
- Upper end, 128 B/clk/SM: the L1/shared-memory port (LUO: 124-128 B/clk/SM).
- The figure that would pin it, the rate of one SM with few SMs active, is not published for Hopper. 64 B/clk is
  a common figure, but it has no Hopper citation. l2sm is therefore a fitted coefficient, not a hardware spec,
  with bounds [39, 128] B/clk x 1.98 GHz = [77, 253] GB/s.

**Relation to l2bw and bw_sm.** The three are physically distinct.
- l2bw is the L2 slices' aggregate. The fit agrees with a published value: fitted 9.88 TB/s, against the LUO
  figure scaled by SM count and clock, 4472/114 x 132 x 1.98 GHz = 10.25 TB/s. Fixing l2bw at that published
  value costs nothing: S2 0.1836 against 0.1837 (below). The aggregate L2 cap the comm agent is adding is this
  same quantity, so it should be the published constant, not a second coefficient.
- l2sm is the one-SM port.
- bw_sm is the one-SM DRAM concurrency limit (Little's law).
- `l2bw/132` is a share, not a cap: it applies only when all SMs load at once.

**Identifying data.** Elasticity of the row time to 1/rate at the r4b theta, averaged per family:
- Per-SM-bound launches need few CTAs and an L2-resident working set. No family qualifies: the largest mean is
  0.12, for a DSA indexer. gemm/flashinfer.fp8_block, cublas.bf16 and the custom all-reduces sit at 0.07-0.08, and
  **gemm/cutlass.fp8_block at 0.014 (waves) and 0.009 (cycle)**. 191 rows exceed 0.3.
- Aggregate-bound families are MSA and MLA context, Triton/CUTLASS MoE and DSV4 HCA context, at 0.25-0.45. 3080
  rows exceed 0.3.
- Fisher sum: l2sm 84, l2bw 973.

The swap GEMM's residual is not the L2 port on this sample. With l2sm effectively infinite (1000 B/clk), cutlass
fp8_block is still over-predicted, bias +0.12 (waves) and +0.17 (cycle). The model is already too slow there, and a
slower port makes it worse. A 1.37-1.61x shortfall at `l2bw/132` must therefore come from a lowering newer than this
snapshot, or from pricing at the all-SM share, which the evaluator does not do.

**Tests.** Frozen snapshot: the r4b sample (waves, physical map, 34,964 rows), with the evaluator copy patched under
`/tmp/coef_snap/breadth`. The light refit is one warm start plus the prior mean, Adam 150 + L-BFGS 150, S2 over 3
family folds. Base is the current model: l2sm tied to 2 l2bw/S. Its fixed-theta prediction reproduces r4b in-0
exactly (0.17558).

| variant | in | S2 | attention | comm_misc | gemm | linear | mla | moe | sparse | l2sm (B/clk) |
|---|---|---|---|---|---|---|---|---|---|---|
| base, refit (S2 per group) | .1756 | .1837 | .2328 | .2259 | .1210 | .1517 | .1807 | .1673 | .1847 | 76 (tied) |
| fixed theta, l2sm = 64 B/clk (in per group) | .1774 | - | .2166 | .2207 | .1238 | .1474 | .1730 | .1568 | .1846 | 64 |
| refit, l2sm = 64 B/clk | .1763 | .1862 | .2359 | .2238 | .1306 | .1491 | .1885 | .1673 | .1889 | 64 |
| refit, l2sm free | .1739 | .1845 | .2346 | .2274 | .1190 | .1521 | .1865 | .1683 | .1851 | 128 (bound) |
| refit, l2sm free, l2bw = 10.25 TB/s (published) | .1739 | .1836 | .2301 | .2267 | .1158 | .1503 | .1859 | .1681 | .1847 | 128 (bound) |

The fixed-theta row compares with the base in-sample figures: .1756 overall, gemm .1195, comm_misc .2187.

**Verdict.** Not adopted.
- Test 4 fails: free, l2sm runs to its physical upper bound (the L1 port). It does so in both refits, and drags
  bw_sm to 0.9-1.0 TB/s, which is unphysical.
- Test 5 fails: at 64 B/clk, S2 worsens overall (.1862 against .1837) and in gemm, mla and sparse. Free, S2 worsens
  in mla, moe and comm_misc.
- Test 3 fails: no family is per-SM-L2-bound, so the coefficient would be a patch.

**Decision.** The case is closed: the swap-GEMM shortfall came from a stale sample.
- Keep the factor-2 form.
- l2bw is fixed at the published 10.27 TB/s (LUO, scaled at the boost clock): this is merge P8, section 2.
- Reopen l2sm only with a single-SM L2 bandwidth sweep, 1-132 active SMs on an L2-resident buffer, run as a hardware
  spec measurement. It also needs swap-GEMM rows from the current lower_linear, rebuilt in a fresh sample.

## 8. Candidate t_rt, one non-launch CUDA runtime/driver call (amendment-8 case, 2026-12-18; verdict: NOT ADOPTED at round 11)

**Meaning and units.** t_rt is the host CPU plus driver time of one CUDA runtime or driver API call that launches no
work: cudaEventRecord, cudaStreamWaitEvent, an event query, cudaGetFuncBySymbol, cuTensorMapEncodeTiled. It is
measured in s on the host. It sits between two neighbours:
- t_drv (fitted 3.6 us at lp) prices one launch call, cudaLaunchKernel/cuLaunchKernelEx or cudaGraphLaunch, which
  writes a pushbuffer entry and doorbell.
- t_pyop (1.6 us at r3b, 19 us at lp/r3g) prices one framework/binding crossing.
- t_rt prices a call that enters the runtime/driver but submits no kernel. It is a different unit from both.

**Range.** Few public microbenchmarks exist.
- harrism/cuda_event_benchmark reports a timing-enabled cudaEventRecord at about 400 K/s, i.e. 2.5 us, and 10x
  faster with cudaEventDisableTiming, i.e. about 0.25 us. That was a Ryzen 7 3700 with CUDA 10.2
  (https://github.com/NVIDIA/NVTX/issues/3, https://github.com/harrism/cuda_event_benchmark).
- A PyTorch issue cites about 1-5 us typical for cudaEventQuery, but the figure is unsourced
  (https://github.com/pytorch/pytorch/issues/203022).
- I found no Xeon / recent-driver figure. The range taken is **0.25-2.5 us**, with prior median 0.7 us and log
  sd 0.7.
- NCCL creates its scratch/launch events with cudaEventDisableTiming (nccl@v2.26.2-1 src/init.cc:390-391), so the
  low end applies there.

**Counts from code.**

(a) NCCL, nccl-tests eager collective, one stream, not captured, LAUNCH_ORDER_IMPLICIT=0 (the default):
- ncclLaunchPrepare: ncclStreamWaitStream = cudaEventRecord + cudaStreamWaitEvent (src/enqueue.cc:1419,
  misc/strongstream.cc:325-329).
- ncclLaunchFinish: cudaEventRecord + cudaStreamWaitEvent (enqueue.cc:1592,1595).
- That gives 4 calls, plus cudaGetFuncBySymbol (enqueue.cc:1499) and cudaGetDevice/cudaSetDevice to the current
  device (group.cc:207,239,249,580-582).
- 2.29.2 drops the finish wait (enqueue.cc, ncclStreamAdvanceToEvent instead), leaving 3. 2.23.4 records
  conditionally.
- I used 4 for all versions: exact at 2.26.2, guessed elsewhere.
- The plan build (ncclPrepareTasks, scheduling, tuning) is C++ host work, not a runtime call. It is not covered.

(b) FPM: the count of 27 runtime/driver calls per FlashInfer CUTLASS MoE call is the FPM agent's, cited at
step/shared.py:293-295 (binding.cu:255,816-878; fp8_blockscale_gemm_kernel.cuh; deep_gemm compiler.cuh;
tma_utils.cuh). My spot check of binding.cu:816-878 at v0.6.13 finds one cudaGetDevice. The rest lie in the
callees; I did not recount them. The 27 mix event/stream calls with cuTensorMapEncodeTiled, which is host-only
encoding. They are one unit only if their costs are alike.

**Identifying data.** Host-bound NCCL rows: nccl-tests, measured time under 15 us, nccl/NCCL/{int8,half}, 295 rows.
At the lp theta their bias is -0.43 / -0.20 / -0.16 (2.23 / 2.26.2 / 2.29.2). With 4 x 0.55 us it becomes
-0.27 / -0.08 / -0.05. Rows from 15-200 us stay at -0.2 to -0.4 (GPU side: link_alpha/lat, not host). In the FPM
data, the tep prefill floors identify it, at 2049 tokens and above where MoE runs eager.

**Tests.** Frozen snapshot: the lp sample (34,964 rows; its code digest equals the working tree's at the freeze),
evaluator copy `/tmp/trt_snap/breadth`, `host += rt_calls x t_rt`, rt_calls = 4 on the nccl-tests launches.
- Fixed theta (lp): comm_misc in-sample .2404 -> .2271 (0.55 us), and .2345 at 1.5 us. Other groups unchanged.
- Light refit (as in section 7): t_rt = **0.99 us**, inside the range and not at a bound. t_drv 3.59 -> 3.56 us,
  link_alpha 0.94 -> 0.85 us.

| | in | S2 | attention | comm_misc | gemm | linear | mla | moe | sparse |
|---|---|---|---|---|---|---|---|---|---|
| base refit (S2) | .1802 | .1893 | .2012 | .2617 | .1311 | .1669 | .1727 | .1804 | .1947 |
| t_rt refit (S2) | .1788 | .1866 | **.2085** | .2349 | .1307 | .1628 | .1709 | .1769 | .1943 |

NCCL S2 by version: .312/.289/.239 -> .157/.194/.171. Across families, 32 improve and 13 worsen by more than .005.
The worst are the torch_flow and triton context-attention families (+.02 to +.04). They change through the shared
theta in their held-out fold.

FPM tep prefill floor (estimate; the FPM agent rescores). Repricing the 27 calls from t_pyop to t_rt changes an
eager MiniMax-M2.7 step by -62 x 27 x (t_pyop - t_rt):
- at r3b, -0.97 ms: tep4 2049-token floor 98 -> 97 ms, against 132 ms measured, so it moves away;
- at lp/r3g (t_pyop 19 us), -30 ms;
- the 1-token floor (over-predicted) improves.

**Verdict.** Tests 1-4 pass: meaning, range, hardware key, counts from code for NCCL, identified. Test 5 fails in
two places:
- attention S2 worsens by .007;
- the FPM tep 2049-token floor moves away from the measurement.

Not adopted yet. If adopted, these code paths would switch to rt_calls:
- lower_comm_misc nccl(): 4 per collective;
- the eager torch.distributed NCCL rows: 4;
- step/shared.py moe_fi: 27 moved from binding-equivalents to rt_calls;
- ar_nccl and dp (pynccl): 4 per collective;
- launch.py `_harness`/`over`, which add `rt_calls x t_rt`.

**Status: pending.** Re-test after the FPM unification lands in step/shared.py, with the step model's own t_pyop.
At r3u (section 5b) the data still identify it: nccl-tests NCCL half/int8 bias -0.33 (600 rows, py_ops 0, host =
t_drv only), torch.distributed NCCL -0.85. This is the next amendment-8 test; it adds a coefficient, so `_launch`
changes and the Go evaluator digest gate must be re-issued.

**Round 11 re-test (2026-12-18).** On top of the round-11 NCCL slice lowering, rt_calls = 4 per NCCL collective,
host += rt_calls x t_rt (snapshot; results breadth-h200_sxm-r11b-*). Fitted t_rt 1.29 us (physical-safe) / 1.32 us
(physical): in range, not at a bound. NCCL nccl-tests bias -.345 -> -.109, S2 .353 -> .227. Overall S2 median
physical-safe .1571 -> .1647, physical .1596 -> .1579; best map to best map .1571 -> .1579. Test 4 (S2 not worse)
fails: not adopted; `_launch` and the Go evaluator digest unchanged.


## 9. No number of a kernel's own (2026-12-28)

Every kernel's work is counted from its source or, where the license permits, its compiled code. What is left is held in one
place each:

- **Exceptions** (`substrate/kernel/layered/motif/exceptions`): three measured counts, all of cuBLAS products, each with its
  reason, library version, tested sizes and the error elsewhere. A price outside those sizes is marked extrapolated. The
  package also lists the public kernels whose count is still owed (`Open`).
- **Speeds of an SM** (`motif/trtform/speeds.go`): published throughputs, and four that NVIDIA does not publish, read from
  timings of a kernel whose work was counted first and used for every kernel.
- **θ** (`coefficients/layered/*.yaml`): new since section 5 are `t_remote`, `t_local`, `t_barrier` and `t_fence` (the waits of
  an all-reduce), `t_fork` (a second device stream), `t_fetch` and `tensor_rate` (Blackwell: the depth step of a product fed
  from memory, and the rate held within the power limit), and `t_unrecorded` on every GPU (the host's time per operation in a
  pass that replays no recorded graph, read from start-up logs). `theta/complete_test.go` refuses a set that lacks a cost
  without a written reason.

`internal/repocheck` refuses any other numeric constant on the pricing path. The per-release launch factors of SGLang
(`sglang-builds.yaml`), fitted to whole runs, are gone.
