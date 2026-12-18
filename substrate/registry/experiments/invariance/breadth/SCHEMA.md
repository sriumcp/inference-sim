# Breadth pass: the launch schema (one format for every op type)

A lowering turns each measured row (one timed call in AISimulate) into the list of GPU kernel
launches that call runs, each described only in hardware terms. The evaluator (launch.py) prices
launches with ONE coefficient set per chip. Kernel or engine identity never reaches the evaluator.

lower_<group>.py exports TABLES = {(dir, table): fn}; fn(df) -> pandas DataFrame of launches,
df being common.load(sku, dir, table) after reset_index(drop=True). Build rows with
launch.frame(...), which fills defaults. Columns:

  row          int   positional index of the measured row in df
  alt          int   alternative id (default 0). Launches with the same (row, alt) run in
                     series and their times add; the row's time is the MIN over its alts.
                     Use alts only where code shows a runtime choice we cannot resolve
                     (autotuner, heuristic library); otherwise one alt.
  name         str   short label (kernel name), for reports only
  grid         float CTAs launched
  occ          float CTAs resident per SM (from smem/registers/threads; hopper_facts + occupancy.py)
  persistent   0/1   persistent kernel: grid = min(work units, SMs*occ) and per-CTA fields are
                     per WORK UNIT; set units = number of work units
  units        float work units (tiles, blocks, heads x splits...); default = grid
  u_tc_bf16    float tensor-core FLOPs per unit at bf16/fp16 rate (count 2 per MAC)
  u_tc_fp8     float tensor-core FLOPs per unit at fp8 rate
  u_tc_tf32    float tensor-core FLOPs per unit at tf32 rate (half bf16)
  u_cc         float CUDA-core FP32 ops per unit (FMA = 2) on the critical path of the unit
  u_sfu        float special-function ops per unit (exp, rsqrt...)
  skew         float busiest unit's work / mean unit's work (>= 1; default 1)
  hbm_bytes    float compulsory DRAM bytes of the launch (reads + writes, unique)
  l2_bytes     float L2->SM traffic of the launch, including re-reads (>= hbm_bytes)
  dep          float serial dependent global-memory round trips on one unit's critical path
                     that are NOT hidden by pipelining (e.g. a grid-wide reduction, a
                     split-KV combine, a non-pipelined pointer chase). 0 if fully pipelined.
  graph        0/1   1 if the timed region replays a CUDA graph (no host cost per launch);
                     0 if launched eagerly from the host (host overhead per launch)
  Topology: every byte is charged to the hardware tier it crosses; software choices (NCCL
  algorithm ring/tree/NVLS/CollNet, protocol LL/LL128/Simple, DeepEP normal/LL, one-shot vs
  two-shot) are LOWERED into these fields, never given their own coefficient. Protocol overhead
  goes into bytes (LL: 2x, LL128: 128/120), protocol handshakes into steps (round trips).
  link_bytes   float bytes the busiest GPU sends over NVLink (via NVSwitch) in this launch
  link_steps   float dependent NVLink round trips on the critical path (ring 2(n-1), one-shot 1...)
  link_gpus    float GPUs in the collective
  nvls_bytes   float bytes the busiest GPU moves through NVSwitch multicast/in-switch reduction (NVLS)
  net_bytes    float bytes the busiest NIC sends inter-node (RDMA/IB/RoCE; rail-optimised: per rail)
  net_steps    float dependent inter-node round trips on the critical path
  pcie_bytes   float bytes over PCIe (host staging, non-NVLink peers); pcie_steps likewise
  comm_sms     float SMs driving the transfer (NCCL channels, DeepEP num_sms, custom AR blocks);
                     0 = copy engine / not SM-limited
  mma_v2       float fraction of the launch's tensor FLOPs issued as warp-level mma.sync (MMAv2)
                     instead of wgmma (Triton without MMAv3, Ampere-style kernels); from the
                     compiler's lowering rule, cited
  ilp          float independent MMA issue streams per unit sharing the tensor pipe (descriptor:
                     DeepGEMM math WGs that drift = #WGs; lockstep/cooperative = 1; set occ for
                     resident CTAs separately): per-unit time = max(tc, (tc + cc + sfu) / ilp)
  host_ops     float framework (Python/ATen) ops on the host critical path of an eager-timed region,
                     beyond the launch itself (graph=1 regions: 0)
  u_chain      float serial dependent on-chip steps per unit that cannot overlap (reduction rounds,
                     a triangular solve's row steps, a chunk recurrence): count per unit
  u_gdep       float dependent global-memory round trips per unit that the kernel does not pipeline
                     (a synchronous load whose result the same iteration needs), hidden only by
                     other streams/CTAs (ilp, occ)
  Pipeline fields (optional; read by form "cycle" only, launch.cycle_comp). A launch with n_iter > 0
  is priced as an explicit software pipeline of one CTA; n_iter = 0 (default) falls back to the
  waves form with hard maxes. Fill them from the kernel's descriptor (lowering/descriptors/) at the
  commit that ran; per-unit work fields above stay the unit's totals (the evaluator divides by n_iter).
  n_iter       float steady-state loop iterations per unit (GEMM k-blocks, attention KV blocks; mean)
  st_bytes     float bytes one stage loads into the CTA per iteration (TMA/cp.async; multicast share)
  stages       float loads in flight (CUTLASS/DeepGEMM stage count; Triton num_stages - 1; FA3 kStages)
  pro_bytes    float bytes loaded once per unit before the loop (Q tile); the fill also pays one lat
                     and one stage
  epi_bytes    float bytes stored once per unit after the loop (output tile, split partials)
  epi_cc       float CUDA-core ops per unit in the epilogue (scaling, normalisation)
  pro_hidden   0/1   the producer prefetches the next unit's stages during this unit's epilogue
                     (persistent warp-specialised kernels); the first fill is paid once per launch
  epi_hidden   0/1   the epilogue runs under another consumer's mainloop (ping-pong WGs, deferred
                     TMA-store wait); the last epilogue is paid once per launch
  u_prod       float producer-warpgroup on-chip work per unit between a stage landing and its
                     consumer (FA3 fp8 V transpose), FP32-op equivalents at the CUDA-core rate
  spill_bytes  float register-spill local-memory bytes per unit (stores + reloads), from the shipped
                     binary's frame (lowering/cubin_facts.yaml) and the source's live-register count;
                     also add them to l2_bytes (they cross L2)
                     per iteration: max(b, w, q, (lat + a + q + w) / stages), q = u_prod / n_iter, w = (tc+cc+sfu)/ilp + chain
                     (one consumer stream's path), a = stage load
                     at this SM's DRAM/L2 share with all active SMs contending, b = work at SM rates;
                     per SM round: max(occ * memory work, occ * compute work, one CTA's path);
                     launch also bounded by aggregate eta_hbm*HBM and l2bw (all hard maxes)
  stream       int   CUDA stream: launches on stream 0 run in series; a launch on stream k>0 runs
                     concurrently with stream 0 (row time = max over streams). Only where the
                     code launches on a side stream, cited.
  guessed      0/1   1 if any structural field is a default rather than read from code
  cite         str   repo@ref:file:line for the structural choice (dispatch, grid, tile)

Rules: every structural choice cites source (the clones in the scratchpad, pinned to the
engine versions of each collection); FLOPs/bytes follow from shapes. When the timed call's
kernel set cannot be determined, emit your best structure with guessed=1, never drop rows.
