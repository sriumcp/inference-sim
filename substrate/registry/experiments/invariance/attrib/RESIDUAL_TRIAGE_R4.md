# Residual triage, round 4: lowering errors vs θ errors in the e2e dev residuals

Experiment-only. **Dev cells only.** The held-out models (PREREG3 §3: vLLM Gemma-4, Kimi-K2.5 and
Qwen3.5; SGLang GLM-5.2 and MiniMax-M2.5) are dropped before any run, and `joint.dev_only` refuses them
again. **No host fit was run.** PREREG3 amendment 6 was frozen in 065d4acf8, before this report. Its
precondition (rule 9) is evaluated in §0 (current, r4-int b7a0d34cb) and §7 (ec17844a2), and **does not hold**.

- Lowering: fork/exp/r4-int ec17844a2. It merges w4c, w4d (MiniMax busiest expert rank, the CUTLASS
  blockwise FP8 linear, DeepSeek-V4 DP8-EP) and gptoss (`MarlinStripes`, off by default).
- Branch: exp/r4-hostid at fee2d6a41. It also merges exp/r4-host, exp/r4-fit and exp/r4-w5; the w5 merge
  touches only `cmd/score*`.
- Two variants:
  - **off**: the default build, blis sha256 `becc3a50…`;
  - **on**: `-ldflags "-X …/substrate/kernel/layered/motif/moe.marlinStripesBuild=1"`, sha256 `0d1cc1de…`.
- θ: h200-r11a, with t_frame tied to t_pyop (V0). An overlay that states t_frame = t_pyop matches V0
  exactly (max |Δlog| 0).
- Commands:
  - `R4FIT_WORK=/tmp/hostid/fit-{off,on} venv/bin/python -I r4fit/triage.py --hardware-map <e2e/hardware_map.json> --skip-terms net_alpha,net_bw [--ldflags …]`;
  - `triage.py --summarize <json>` prints every table below.
  - Results: `r4fit/results/triage-r4-{off,on}.json.gz`.
- Cost per variant: 48 Go `blis score --sims-only` runs (±0.1 in log θ for 23 terms, plus the base). The
  two network terms were skipped: no row reaches them (J = 0 in an earlier full run).

## 0. Update at r4-int b7a0d34cb (merged into exp/r4-hostid as 8094b9cd0)

This merge adds three things: the Qwen3.5 lowering with the public host rows (`e2e/host_rows/`), SGLang
Kimi-K2.5 TP8 on the layered core (W5), and the fast-path coverage gate.

Both variants were re-run. Their results are `r4fit/results/triage-r4int-b7a0-{off,on}.json.gz`, with blis sha256
`cd7ad976…` (off) and `a944159e…` (on). §1–§8 below are the ec17844a2 record. Where this section differs from
them, this section is current.

**Precondition (amendment 6 rule 9): still does not hold, in either variant.**
- **Rule 9(a) fails.** DeepSeek-V4 is the only family with host-critical rows.
- **Rule 9(b) now passes in both variants:**
  - off: every set is within ±4.9%. The v0.21.0 TPOT set moves from +5.1% to +4.9% because Kimi joins the GPU
    consensus (memory direction -0.132 → -0.068). That margin is fragile.
  - on: every set is within ±4.4%.
- **Rule 6** still excludes the cw rows: 11 off and 13 on, median +38% / +35% vs +3.2% on dgxc.
- **Identifiability is unchanged:** κ 5.3 off and 4.1 on, all from one family.
- **No host fit was run.** It also waits for exp/r4-moe, which lands the Marlin stripes and the DeepSeek-V4
  overlap fix together (§4a).

### 0.1 SGLang Kimi-K2.5 TP8 (3 weekly dev cells, now layered)

| metric | median log resid off / on | host share | after the θ-consistent shift |
|---|---|---|---|
| TTFT (`last_ttft_s`) | +1.7 / -2.0% | 0.00 | +5.9 / +3.5% |
| latency (`latency_s`) | +2.3 / -3.0% | 0.00 | +5.4 / -1.7% |
| output throughput | -2.6 / +3.5% | 0.00 | -2.1 / +4.9% |

- Every Kimi row is GPU-critical (compute share 0.4–0.85). Kimi adds a fourth family to the GPU directions, which
  lowers the consensus shifts:
  - off: memory -0.068, latency -0.017, comm +0.031;
  - on: compute -0.046, memory +0.038.
- Kimi does not add a host family, and rule 6 keeps it out anyway: the SGLang host CPU is unknown.
- It does not test the vLLM Humming stand-in either. SGLang runs Kimi's experts on Marlin JIT, which is lowered
  from SGLang's own source. The Humming classification of §4a stands, and Kimi stays held out on vLLM.
- Not scoreable: the Kimi TP8+DP8 cells (attention DP not lowered), plus Nemotron-3, GLM-4.6 and LongCat.

### 0.2 MiniMax TP4 at c≤4: frames price vs frames over-count, using the public host rows

**How the rows were checked.**
- `triage.host_rows_check` (new) prices each usable host row from its L6 counts at r11a, in waves.go's eager form:
  launches·t_host + (ops+views)·t_pyop + frames·t_frame.
- This is a band check, not a fit row:
  - the counts are the Qwen3.5 agent's code-analysis walks, not blis's own plan (amendment 6 rule 3(a));
  - H2 is at vLLM v0.31.0 (-4948 commits) with no cited diff to the pin;
  - H3's CPU is unnamed (rule 3(b));
  - H4 is Zen 5, which is band only under rule 6.

| row | host CPU | measured ms | V0 err | t_frame that closes it | launch check |
|---|---|---|---|---|---|
| H2 decode B=1 | Xeon 8481C (Sapphire Rapids) | 60.5 | +26.7% | 1.23 µs | +0.2% |
| H2 decode B=32 | Xeon 8481C | 64.5 | +24.1% | 1.31 µs | -1.0% |
| H3 prefill 1k | unnamed, 96-core H200 NVL host | 85.0 | -0.4% | 2.98 µs | -2.8% |
| H4 prefill 1k at 3.0 / 2.0 / 1.2 GHz | Threadripper 9975WX (Zen 5) | 53.2 / 79.5 / 125.1 | +46.7 / +6.5 / -38.8% | 0.96 / 2.62 / 5.50 µs | none published |

**MiniMax TP4 through blis at overlays of t_frame** (ITL, log residual; ops, views and launches unchanged):

| cell | V0 (2.96) | 1.25 | 1.0 | 0.75 | 0.5 |
|---|---|---|---|---|---|
| v0.22.0 1k c2 | +60.9% | +21.0% | +13.5% | +5.5% | -3.3% |
| v0.22.0 8k c2 | +57.5% | +17.6% | +10.1% | +2.0% | -6.7% |
| v0.22.0 1k c4 | +56.7% | +17.1% | +9.7% | +1.8% | -6.9% |
| v0.21.0 8k c4 | +52.0% | +12.5% | +5.1% | -2.9% | -11.5% |
| v0.21.0 8k c8 / c16 | +36.2 / +21.4% | -2.6 / +9.3% | -7.5 / +9.3% (GPU-bound from here) | | |
| v0.22.0 8k c1 (anomalous measurement, §4b) | +15.5% | -24.6% | | | |
| c64 and above | unchanged | | | | |

**What separates a price error from a count error.**
1. **A MiniMax-specific frames over-count predicts that the other public rows are priced right at V0.** They
   are not. The H2 rows (Sapphire Rapids, the same core as the Xeon 8468, independently counted, launches
   checked to +0.2 / -1.0%) are over-predicted by +24–27% at V0.
2. **The frames-free contrast inside H2 puts that excess in the frames class.** B=1 and B=32 have equal frames.
   The measured Δ is 3.98 ms against a predicted Δ of 3.04 ms (ratio 1.31). So t_host and t_pyop are, if
   anything, under-priced on that host, not over-priced, and the V0 over-prediction has to come from frames.
3. **Bounds.**
   - With t_host and t_pyop held at r11a, H2 needs t_frame ≈ 1.2–1.3 µs.
   - Scaling t_host and t_pyop by the contrast (×1.22–1.31) lowers that to ≈ 0.25 µs or less.
   - H2 therefore bounds the frames price on Sapphire Rapids to about **0.25–1.3 µs**, far below V0's 2.96.
   - MiniMax's c2–c4 cells close at **t_frame ≈ 0.75–1.0 µs**, which lies inside that interval.
   - Conclusion: **one common frames price explains both**, and no MiniMax-specific over-count is needed.
4. **What stays open.**
   - Frames are never measured by any source; only launches are. So a method-wide frames over-count (one shared
     by every walk, e.g. frames per module call) is identical to t_frame by definition. That is harmless,
     because t_frame is the price per *counted* frame.
   - What the rows exclude is an over-count specific to MiniMax's PIECEWISE glue.
   - H3, on an unnamed CPU, fits V0. Under a ~0.9 µs frames price, its host would have to be ≈1.5× slower than
     a Sapphire Rapids part. That is plausible (HOST_SURVEY §3c) but cannot be bound to a CPU.
5. **The clock sweep (H4) does not separate count from price.** Both scale with 1/f, because a count error
   multiplies the cycles. What H4 confirms is cycles per step: ms × GHz = 159.6 / 159.0 / 150.1 M.

**Classification.** The MiniMax TP4 low-concurrency ITL excess is **a host θ error (t_frame), not a count
error**, at the evidence level of two families (MiniMax e2e plus the public H2 rows). V0's t_frame = t_pyop =
2.96 µs over-prices frames by about 3–4×.
- This is **not a fit.** t_frame waits for the precondition, and MiniMax TP4 is not like-for-like. Once it
  is, its c2–c4 rows supply the frames column that rule 9(a) lacks today.

### 0.3 DeepSeek-V4 on cw (Xeon 8562Y+). SUPERSEDED: the sign was read backwards; see the correction below and §0.6

**Published clocks (Intel ARK):**
- [Xeon Platinum 8468](https://ark.intel.com/content/www/us/en/ark/products/231735/intel-xeon-platinum-8468-processor-105m-cache-2-10-ghz.html):
  base 2.1 GHz, max turbo 3.8 GHz, SST-BF low-priority cores 1.9 GHz;
- [Xeon Platinum 8562Y+](https://ark.intel.com/content/www/us/en/ark/products/237558/intel-xeon-platinum-8562y-processor-60m-cache-2-80-ghz.html):
  base 2.8 GHz, max turbo 4.1 GHz, SST-BF low-priority 2.6 GHz.

**The 1/clock law's prediction.** The host time ratio cw / dgxc should be:
- base to base: 2.1/2.8 = **0.75**;
- turbo to turbo: 3.8/4.1 = **0.93**.

Emerald Rapids' core is, if anything, faster per clock. So the law predicts cw rows **7–25% faster**.

**What is observed.** cw host-critical rows run e^(0.38−0.03) ≈ **1.42× slower** (off) and 1.37× slower (on).
The sign is opposite to the law's.
- The only clock pairing that reaches 1.37–1.42 is a corner case: cw at or below its low-priority clock
  (≤ 2.6 GHz) while dgxc runs at single-core max turbo (3.8 GHz), a ratio of 1.46.
- Neither host recorded its effective clock. Choosing that corner to fit the rows would be fitting the clock.

**Other features of the excess:**
- It is present at c1 (DP8-EP 1k c1 TTFT +24% vs +0.7% for the dgxc 8k c1). Load contention therefore does not
  explain it.
- No DeepSeek-V4 cell was measured on both clusters, so cluster and cell are partly confounded.
- HARDWARE.md records 64 torch threads at TP8 on cw, so the post-04-27 shared-CPU allocation (TP2/TP4 only) does
  not apply.

**Result.**
- Cycle-scoped θ does not reinstate the cw rows. They stay excluded under rule 6.
- No second host scope comes from cw. Amendment 6 is unchanged on this point; no amendment is needed.

**Correction (exp/r4-cw): the sign above is inverted, and the 1/clock law holds.**
- The residual is r = log(sim/measured) (`triage.py`, the `"r"` of each row). A positive r means blis predicts
  *slower* than measured. So the cw host-critical rows run about 1.42× **faster** than predicted, not slower.
- **Host-share-adjusted ratio.** exp(-(r_cw − r̃_dgxc)/h) over the 13 cw DeepSeek-V4 host rows (h ≥ 0.5), with
  r̃_dgxc the median of the dgxc host rows: median **0.73** (off) / **0.72** (on). The base-to-base law
  predicts 0.75.
- **Blis-free check.** Same image, TP/EP/DPA, spec, ISL/OSL and concurrency on both clusters (InferenceX
  history API joined to `hardware_map.json` recorded runners): DeepSeek-V4 v0.20.1 DEP8-MTP, 4 pairs, cw/dgxc
  median TTFT 0.79, ITL 1.08. MiniMax-M2.5 v0.22.0 TP4, 8 pairs: TTFT 0.76, ITL 0.99. The eager prefill path is
  faster on cw; the CUDA-graph decode path is unchanged.
- **Like-for-like diff (dev cells, server logs and launchers at e5f395ef / 1ce6f5be).** Identical: image, vLLM
  version, non-default args, compilation config (mode NONE, FULL_DECODE_ONLY), MoE backend (Marlin MXFP4),
  linear kernel, NCCL 2.28.9, bench script (`dsv4_fp8_h200.sh`), client (`run_benchmark_serving` on localhost,
  in the server container), num_prompts = 10·conc, warm-up. Different but off the measured path: checkpoint FS
  (NFS vs VIRTIOFS), TileLang JIT cache (startup only), Slurm `--exclusive` (dgxc only; TP8 takes the node).
  Not recorded on either: driver on cw, GPU clocks and power limits, NVLink topology.
- **Classification: (b).** A host-CPU difference blis should model. Scope: the host terms (t_host, t_pyop,
  t_frame) under a per-host-CPU key (Xeon 8562Y+ bare metal vs Xeon 8468 VM), converted at published base
  clock. Not fitted. Rule 6's exclusion reason (sign opposite to the law) no longer holds.
- **Other families on cw.** gpt-oss-120b (44 rows, all GPU-critical): median r +0.111 vs +0.036 on dgxc
  (off), +0.016 vs 0.000 (on). MiniMax-M2.5 (8 GPU rows): −0.086 vs −0.026. Neither shows the host excess.

### 0.6 Sign audit (after the exp/r4-cw correction)

**Convention.** The residual is r = log(sim/measured), the `"r"` of each row in `triage.py`.
- For a time metric (TTFT, ITL, TPOT, latency): r > 0 means blis is slower than measured (it over-prices), and
  r < 0 means blis is faster (it under-prices).
- For a rate (throughput): r > 0 means blis predicts more throughput than measured, i.e. it under-prices time.
- The code is sign-consistent:
  - `diagnose` needs host scale exp(-e/h): below 1 when e > 0;
  - `need_t_frame` is t_pyop·exp(-e/s_frame);
  - `clock_law` takes exp(-(r - r̃_ref)/h);
  - `host_rows_check` takes err = log(pred/meas);
  - the rule-6 and rule-9 tests use |e|.
- Two errors were found. The first was prose: §0.3 read cw's r ≈ +0.38 as "slower". The second was code:
  `clock_adjust` and `clock_law` gave rate rows the wrong sign, fixed with `rate_sign` (§0.7).

Each conclusion, with its sign:

| conclusion | residual (sign) | meaning | holds? |
|---|---|---|---|
| gpt-oss IX ITL (Marlin) | r +0.16..+0.20 | blis too slow: Marlin over-priced | yes |
| DeepSeek-V4 low-c ITL (side-stream overlap) | r −0.17..−0.35 (stripes on) | blis too fast: overlap over-credited | yes |
| gpt-oss CI TTFT | r −0.65 | blis too fast: admission (tokenize) under-priced | yes (amendment 7) |
| MiniMax TP8-EP TTFT | r −0.28..−0.37 | blis too fast: eager-prefill host work missing | yes |
| H2 public rows at V0 | log(pred/meas) +0.24..+0.27 | blis too slow: frames over-priced at 2.96 µs | yes |
| H2 frames-free contrast | Δmeas 3.98 > Δpred 3.04 ms | t_host/t_pyop, if anything, under-priced on 8481C | yes |
| H3 public row | −0.004 at V0; < 0 at t_frame 0.9 | its unnamed host is slower than a Sapphire Rapids price | yes |
| DeepSeek-V4 cw host-critical rows | r +0.38 vs +0.03 on dgxc | **cw faster** than predicted, by 0.73 (law: 0.75) | **corrected**; §0.3 read it backwards |
| MiniMax TP4 c2–c4 ITL | r +0.44..+0.61 | blis too slow: its host stream is over-priced | sign yes; **classification revised below** |

**MiniMax TP4 c≤4, revised: two errors, one hidden behind the other.**
1. **The measurement says the real decode step is not host-bound.**
   - At v0.22.0 1k c2, the cw record has ITL 7.89 ms and the two dgxc records 7.90 ms, while that cell's TTFT
     is 72.9 vs ~107 ms.
   - The base-clock law gives cw a host 0.75× as long, yet the ITL is unchanged. The real c2 step is therefore
     not host-bound: its host sits below a CPU-invariant floor of ≈7.9 ms.
   - exp/r4-cw's blis-free pairs agree: MiniMax TP4 cw/dgxc ITL 0.99, TTFT 0.76.
2. **blis puts that floor too low.** Pricing every host term near zero (t_frame 0.05, or all three ×0.1)
   gives blis's non-host step:
   - c2: 6.1–6.4 ms against measured 7.9–8.2 (**r −0.21..−0.27**);
   - c4: 7.4–7.8 ms against 8.3–8.7 (**r −0.11..−0.12**).

   That is a small-M **GPU/device under-price**, hidden under the over-priced host. (Results:
   `r4fit/results/minimax-tp4-floor.json`.)
3. **The match in §0.2's sweep was a compensating error.** At t_frame 0.75–1.0 µs, a host-bound blis step met
   a GPU-bound measurement. That is exactly what amendment 6 forbids a fit to use.
4. **What MiniMax still says about frames** is an upper bound only: the host must fit under the ≈7.9 ms floor,
   so t_frame ≲ 0.6 µs if the counts are right (at 0.5 µs blis is still host-bound, at 7.65 ms).
   - This is consistent with H2's bound of 0.25–1.3 µs.
   - Whether the counts are right is still not separable from MiniMax alone. The host must shrink by ≥ 1.8×
     (14.5 → < 7.9 ms), either in price or in count.
5. **The GPU part is a new lowering suspect.** MiniMax TP4 decode at M ≤ 4 is under-priced by 12–26% on the
   device side. The coordinator's original hypothesis (tile or wave choice at small M) is back in play. Owner:
   exp/r4-w4d, the MiniMax TP4 lowering.

**Withdrawn:** §0.2's classification ("a host θ error (t_frame), not a count error"). The H2 evidence for a
frames price stands. MiniMax TP4 contributes only an upper bound, plus a GPU-side lowering suspect.

### 0.7 Precondition at r4-int b5306ae16 (r4-moe fixes; merged as 63404c72d), cw as a second key

**The run.**
- The r4-moe fixes are in: MarlinStripes is now the default, Humming is lowered, and two DeepSeek-V4 overlap
  credits are removed. About 1.3 ms of DeepSeek-V4 overlap is still open on exp/r4-dsv4b.
- One build, the default; blis sha256 `739f7950…`. It covers 93 cells and 324 rows, and SGLang Nemotron-3 is
  now layered.
- Results: `r4fit/results/triage-r4int-b530.json.gz`.
- The triage holds every `blis score` to the fast-path guard (a clean build of HEAD, `--expect-commit`).

**A further sign bug, found and fixed in the audit.** As first written, `clock_adjust` and `clock_law` moved a
rate row (throughput) the same way as a time row. A faster key *raises* throughput, so a rate's residual moves
by -h·log(f_ref/f_key). The fix is `rate_sign`, with a test that is mutation-checked.

The figures below are recomputed after that fix, from the same rows; they are pure functions of `rows_detail`.

| reading | 9(a) two families | 9(b) no set above 5% | holds |
|---|---|---|---|
| amendment 6 as written (cw excluded by rule 6, 13 rows) | **fails**: DeepSeek-V4 only | passes (all within ±4.0%) | **no** |
| amendment 8 (cw admitted by the clock law: ratio **0.72** vs 0.75, 14 rows) | **fails**: DeepSeek-V4 only | **fails**: v0.21.0 TTFT +6.2%, TPOT +5.4%; v0.25.1 ITL -6.2% | **no** |

**The open sets under amendment 8 come from single cw cells.** None of them has a dgxc twin. After clock
adjustment:
- v0.21.0 TP8 8k c32: TTFT +25.7%, TPOT +11.4%;
- v0.25.1 TP8 1k c256: ITL +20.3%, TPOT +21.0%;
- v0.25.1 DP8-EP 1k c16: ITL -36.1%.

The clock law holds for the key's median, but not for these high-concurrency cells. They are open suspects at
cell level, on decode and mixed steps. The DeepSeek-V4 overlap that is still open (exp/r4-dsv4b) touches exactly
these steps.

**Answers.**
- **9(a) still fails at this commit.** No second family has host-critical rows:
  - gpt-oss, Kimi (SGLang), Nemotron-3 (SGLang) and MiniMax TP8-EP all have host share 0 in every row;
  - MiniMax TP4 is not like-for-like.
- **A second key does not satisfy 9(a)** (amendment 8 rule 4). One family's counts are scaled by the same 1/f on
  both keys, so a count error and a θ error stay indistinguishable. The key adds rows and tests each row's host
  share; it does not add a family.

**The host fit may not run.** What must land first:
1. exp/r4-dsv4b (the remaining overlap credit);
2. a second step-host family. The candidates, in order:
   - MiniMax TP8-EP after exp/r4-hostlow's eager-prefill counts;
   - MiniMax TP4 made like-for-like (its device under-price at small M, §0.6, owned by exp/r4-w4d);
   - H2 counted by blis.
3. A re-run of this triage.

### 0.4 Amendment 7 (committed e6fa8a4c7, before any host fit)

- Amendment 7 adds the layered-only tokenize `HostCPU` term being introduced on exp/r4-hostlow, which follows
  ATTRIBUTION_R4 §9.
- **Scope:** (host-CPU key, tokenizer). Band 0.5–6 µs/token. Cycles are converted at the key's published base
  clock, and never moved across keys.
- **Fit rows:** only admission-bound rows. The price is identified on the vLLM CI one-worker rows (before vLLM
  #69041). The four-worker rows test the render-pool structure, and are excluded while they are open above
  X = 5%.
- **No tie** to the three step classes.
- **Effect on the step-term precondition:** none. Rule 9(a) still needs a second step-host family. The CI
  admission rows inform only the tokenize term.
- **MiniMax TP8-EP TTFT** (a constant 31–45 ms per eager prefill step above 512 tokens) is an open L6 suspect
  until exp/r4-hostlow's counts land. If its rows then turn host-critical and within X, MiniMax becomes the
  second family rule 9(a) needs.

### 0.5 What unblocks the step-host fit now

1. exp/r4-moe lands MarlinStripes together with the DeepSeek-V4 overlap fix.
2. A second step-host family. The candidates, in order:
   - MiniMax TP8-EP once exp/r4-hostlow's eager-prefill counts land;
   - MiniMax TP4 made like-for-like (fuse_minimax_qk_norm, SAFETENSORS_FAST_GPU);
   - H2 admitted through a blis count at v0.31.0 or a cited diff to the pin.
3. Re-run `triage.py` at that commit.

## 1. Verdict

**The precondition for the host fit does not hold, in either variant.**

| rule 9 | stripes off | stripes on |
|---|---|---|
| (a) at least two families with host-critical rows | **fails**: only DeepSeek-V4 (MiniMax's one host row is gone on r4-int) | **fails**: only DeepSeek-V4 |
| (b) no open host-critical cell set above X = 5% | **fails**: DeepSeek-V4 v0.21.0 TPOT +5.1% (n 3) | passes: every DeepSeek-V4 set within ±4.9% |
| rule 6 cluster exclusion | DeepSeek-V4 on h200-cw (Xeon 8562Y+), 11 rows, median +38% vs +3.3% on dgxc | 13 rows, +34% vs +3.2% |

**Blockers, in order:**
1. **One host-critical family.** gpt-oss (full CUDA graph decode, GPU-bound prefill) and MiniMax TP8-EP
   have host share 0 in every like-for-like row. With one family, a host θ shift cannot be told apart from a
   DeepSeek-V4 L6 host-count error, and DeepSeek-V4's eager counts are estimated (round-3 recipe).
2. **The public host rows** (`e2e/host_rows/`, exp/r4-qwen) have not landed.
3. **The family with the most host signal, MiniMax TP4** (§4b), is not like-for-like.
4. **A compensating pair in DeepSeek-V4** (§4a): stripes-off Marlin over-price × side-stream over-credit.
   Its host-critical rows are clean only because the errors cancel in decode. They must be fixed together
   before DeepSeek-V4 can carry a host fit.

## 2. Coverage

| source | family | cells | layered-scoreable | why not |
|---|---|---|---|---|
| InferenceX | gpt-oss-120b | 43 | 40 | 3 run.in_flight |
| InferenceX | deepseek-v4-pro | 21 | **21** (TP8 12 + DP8-EP 9, new on r4-int) | — |
| InferenceX | minimax-m2.5 | 18 | 6 (TP8-EP) + 12 TP4 as diagnostic rows | TP4: fuse_minimax_qk_norm, SAFETENSORS_FAST_GPU env |
| InferenceX | minimax-m3-mxfp8 | 24 | 0 | not lowered |
| vLLM CI | gpt-oss-120b | 5 | 5 | — |
| vLLM CI | glm-5.1, nemotron-3, qwen3.8, glm-5.3, dsv4, mm2.5, mm3 (r4) | 19 | 0 | MTP acceptance or DEEP_GEMM_WARMUP not expressible |
| SGLang nightly + weekly | nemotron-3, kimi-k2.5, glm-4.6, longcat | 18 | **0** | no layered L2 for SGLang |

Totals: 72 gated cells (288 rows) plus 12 diagnostic cells, 25 L1 terms. **SGLang cannot be triaged
against θ** until W5 lowers SGLang onto the layered core.

## 3. Sensitivities and regimes

**Method.**
- The time share of term k is s_k = sign_k · ∂log pred/∂log θ_k: +1 for a time per unit, -1 for a rate or
  efficiency, and the sign flips for throughput. It is a central difference at ±0.1 in log θ.
- The composer is a max-plus over streams with host prices linear in t_host, t_pyop and t_frame. By
  Euler's identity, Σ_host s_k is the share of the metric carried by the critical host stream. This is
  the composer's critical-stream report, read through the Jacobian.
- Regimes: host-critical ≥ 0.5, GPU-critical ≤ 0.1, mixed otherwise.

**Stripes off** (on differs only in DeepSeek-V4 and gpt-oss values, §4a):

| family / source / metric | rows | median host share | host-crit / mixed / GPU-crit | Σs | median log resid |
|---|---|---|---|---|---|
| deepseek-v4-pro / IX / TTFT | 21 | 0.980 | 21 / 0 / 0 | 1.01 | +5.3% |
| deepseek-v4-pro / IX / ITL | 21 | 0.000 | 3 / 0 / 18 | 1.17 | -2.7% |
| deepseek-v4-pro / IX / TPOT, tput | 21 each | 0.420 | 9 / 6-10 / 2-6 | 1.1 | -0.6 / -1.6% |
| gpt-oss-120b / IX / all four | 160 | 0.000 | 0 / 0 / 160 | 1.08-1.24 | ITL +15.7, TPOT +13.6, TTFT +0.9, tput -12.7% |
| gpt-oss-120b / CI / TTFT | 5 | 0.101 | 0 / 5 / 0 | **1.94** | -64.5% |
| gpt-oss-120b / CI / ITL, TPOT, tput | 15 | ≤ 0.01 | GPU | 1.21 | +6.0 / +5.0 / -3.5% |
| minimax-m2.5 TP8-EP / IX / TTFT | 6 | 0.000 (max .65) | 1 / 0 / 5 | 0.60 | -34.8% |
| minimax-m2.5 TP8-EP / IX / ITL, TPOT, tput | 18 | 0.000 | GPU | 1.00 | -7.0 / -11.4 / +11.5% |

- Median direction shares, as (t_host, t_pyop, t_frame | compute, memory, latency, comm):
  - DeepSeek-V4 TTFT: (.087, .887, .018 | .007, .003, .010, 0);
  - DeepSeek-V4 ITL: (0, 0, 0 | .56, .08, .35, .02);
  - gpt-oss ITL: (0, 0, 0 | .75, .10, .35, .01);
  - MiniMax TP8-EP ITL: (0, 0, 0 | .03, .43, .50, .03).
- **Kinks:** 555 (off) and 595 (on) of about 6,600 (row, term) pairs, mostly gpt-oss GPU terms. They come
  from medians of discrete step distributions and max-plus switches. The central difference is used.

## 4. Decomposition

**Method.**
1. The terms collapse onto seven directions. Each family is fitted alone: Huber 0.5, weights
   1/(σ_F² + 0.05²), ridge τ (host 0.5; compute, memory, latency 0.05; comm 0.2), over the directions it
   reaches (median |share| ≥ 0.02).
2. The **θ-consistent shift** is the median over the families that reach a direction. Two families must
   agree in sign; with fewer than two, the shift is 0 and the direction is not attributable to θ.
3. The rest is lowering, ranked by cell set.
4. The synthetic tests show the method separates a planted θ error, a planted lowering offset and a
   family-specific host-count error (`test_triage.py`, mutation-checked).

| direction | shift off / on (log) | families | DeepSeek-V4 off / on | gpt-oss off / on | MiniMax TP8-EP |
|---|---|---|---|---|---|
| t_host, t_pyop | 0 / 0 (not attributable) | 1 | -0.40 / -0.17, +0.14 / +0.13 | — | — |
| t_frame | 0 | 0 | — | — | — |
| compute | +0.001 / -0.069 | 3 | +0.00 / -0.14 | +0.03 / -0.02 | -0.07 |
| memory | -0.132 / +0.071 | 3 | -0.13 / +0.07 | -0.33 / -0.21 | +0.07 |
| latency | -0.024 / -0.024 | 3 | -0.04 / -0.06 | +0.13 / +0.07 | -0.02 |
| comm | 0 / 0 (signs disagree) | 2 | — | +0.14 / +0.42 | **-1.02** |

**Reading.**
- No host shift is attributable to θ.
- The GPU consensus shifts flip sign between the variants (memory -0.13 → +0.07). A real GPU θ error does
  not depend on a Marlin lowering switch, so these consensus values track the lowering, not θ.
- GPU θ stays at the kernel fit. The per-family departures are lowering signatures.

### 4a. The two named DeepSeek-V4 suspects, and MarlinStripes

The change in each family and metric when MarlinStripes is switched on (median log residual, and median
|resid|):

| family / metric | off | on | median abs off → on |
|---|---|---|---|
| gpt-oss IX ITL | +15.7% | **+5.1%** | 15.7 → 8.2% |
| gpt-oss IX TPOT / tput | +13.6 / -12.7% | +3.7 / -2.7% | 13.6 → 5.9 / 13.5 → 6.2% |
| gpt-oss IX TTFT | +0.9% | -2.5% | 7.4 → 7.2% |
| deepseek-v4-pro IX ITL | -2.7% | **-16.9%** | 11.9 → 17.8% |
| deepseek-v4-pro IX TPOT / tput | -0.6 / -1.6% | -10.0 / +10.4% | 7.6 → 12.3 / 8.8 → 12.3% |
| deepseek-v4-pro IX TTFT | +5.3% | +4.3% | 6.2 → 5.3% |
| gpt-oss CI, MiniMax | — | unchanged | — |

DeepSeek-V4 ITL at low concurrency (GPU-critical in every row: host share 0, latency direction 0.38–0.74):

| cell | off | on |
|---|---|---|
| v0.21.0 TP8 1k c1 / 8k c1 | -17.5 / -20.6% | -22.5 / -25.5% |
| v0.21.0 TP8 1k c4 | -4.5% | -17.4% |
| v0.21.0 TP8 1k c8 / 8k c8 | +9.6 / +7.7% | -11.4 / -13.1% |
| v0.25.1 TP8 1k c4 | +6.3% | -6.6% |
| v0.25.1 DP8-EP 1k c1 / 8k c1 | -0.6 / -1.0% | -17.8 / -18.2% |
| v0.25.1 DP8-EP 1k c8 (cw) | -17.6% | -34.8% |

**Suspect 1: DeepSeek-V4 side-stream overlap over-credited** (`forward_dsv4.go`: the input GEMMs on lanes
1–3 with `f.lane(…, dsv4GemmStreamMax)` and the joins around them; :118-123, :174-178, :263-278 at the
coordinator's line numbers).
- **Class: lowering (L6 stream structure, scored by the composer's Σ-of-max-over-lanes), not θ.**
- **Size:** the step is 17–25% too fast at c1 with stripes on (about 2.0–2.6 ms on a measured
  12.5–13 ms). The TP8 c1 rows are already -17.5 / -20.6% with stripes off. That matches the reported
  1.8–2.6 ms.
- **Why not θ:**
  - The rows are GPU-critical and latency-dominated. The θ that would close them is latency +25..+35% (or
    compute), and the same θ moves gpt-oss and MiniMax TP8-EP, whose latency shares are 0.35 and 0.50.
    gpt-oss is already over-predicted. The per-family fits disagree in sign, so the consensus cannot take
    the shift.
  - The error falls with concurrency (c1 -22% → c8 -12%, stripes on), which is the over-credit's shape:
    side lanes hide small latency-bound GEMMs at small M, and less at large M.
- **The compensating pair.** With stripes off, the Marlin MXFP4 experts are over-priced in both Marlin
  families. gpt-oss shows it (+15.7% ITL). In DeepSeek-V4 the over-price cancels the side-stream
  over-credit: DP8-EP c1 at -1% and TP8 c4–c8 within ±10%.
  - Switching stripes on removes the over-price in both families, which is the same lowering change in
    both, as a single θ error would not be family-split. gpt-oss improves, and DeepSeek-V4's hidden
    under-price shows across both layouts (DP8-EP c1 -1% → -18%).
  - Neither change is kept alone: stripes-on without the overlap fix worsens DeepSeek-V4, and the overlap
    fix without stripes worsens DeepSeek-V4 too (it is near zero today only through the cancellation).
  - DESIGN §2.3.3: fix both at their layers together. Owners: exp/r4-w4d (overlap) and exp/r4-gptoss
    (stripes).

**Suspect 2: Kimi-K2.5 Humming priced through the Marlin stand-in** (`vllm-engine/kernels/moe/facts.go`
`Facts`: the Humming row answers with Marlin's configuration and `marlinRegsEstimated` 201).
- **Class: lowering (L2 facts plus an L3/L4 stand-in), by construction.** No θ is involved: the kernel's
  own facts and tile rule are missing.
- **Not triaged on e2e data:** Kimi-K2.5 is held out on vLLM, and its SGLang dev cells have no layered
  core. Its size cannot be measured on dev without opening held-out values, and it was not.
- **What settles it:** Humming kernel rows (kernel level), or the compiled Humming cubin's facts (L2,
  DESIGN §2.6). It cannot contaminate the host fit, because it reaches no dev e2e row.

### 4b. MiniMax-M2.5 TP4 at low concurrency (diagnostic rows; identical with stripes off and on)

| cell (IX) | ITL err | ITL host share (t_host / t_pyop / t_frame) | GPU share | host scale needed |
|---|---|---|---|---|
| v0.22.0 1k c2 / 8k c2 | +83.9 / +77.7% | 1.00 (.15 / .28 / .57) | 0 | 0.54 / 0.56 |
| v0.21.0 8k c4 / v0.22.0 1k c4 | +68.2 / +76.2% | 1.00 | 0 | 0.59 / 0.57 |
| v0.21.0 8k c8 / c16 | +43.6 / +23.9% | 1.00 (.15 / .32 / .54) | 0 | 0.70 / 0.81 |
| v0.22.0 8k c1 | +16.8% | 1.00 | 0 | 0.86 |
| c64, c128, c256 | -4.3..+28% | 0.00 | eta_hbm .40-.70 | — |

**Classification: an over-priced host stream in the frames class. Not GPU lowering at small M; a uniform
host θ is refuted; t_frame vs a frames over-count is undecided.**
1. **GPU tile or wave at M ≤ 4: ruled out.** The simulated ITL at c ≤ 16 is host-bound: host share 1.00
   and every GPU direction 0, with a flat 14.5–15.4 ms step. A GPU error at small M cannot raise a
   host-bound step. The measured ITL rises with concurrency (about 7.9, 8.3–8.7, 10.4 and 12.4 ms at
   c2/4/8/16), the scaling of a GPU-bound step, so the real host is ≤ about 7.9 ms.
2. **Uniform host θ: refuted.**
   - Closing c2–c4 needs all host terms × 0.54–0.59.
   - DeepSeek-V4's host-critical rows on the same Xeon 8468 hosts sit at +3.3% at r11a. Its eager-prefill
     vs graph-decode contrast gives a host shift of +0.16 to +0.20 in log, not -0.6.
   - The same coefficient would have to be 0.55 in one family and about 1.0 in the other.
3. **Frames: θ and count indistinguishable.**
   - Frames carry 57% of MiniMax's host price (about 2,850 frames per step: 125 PIECEWISE pieces × 12 glue
     frames + 62 layers × 21 FA-pair frames). They carry 1.8% of DeepSeek-V4's.
   - With operations and launches unchanged, the c2–c4 cells need **t_frame ≈ 0.6–1.1 µs** (V0 ties it
     to t_pyop):
     - the tool's log-linear estimate, t_pyop · exp(-e / s_frame), gives 1.02–1.18 µs;
     - removing the excess from the linear frames part of a 14.5 ms step (0.57 of it), provided the host
       stays critical, gives ≈ 0.6 µs.
   - Either value is inside the band [0.05, 2] and near amendment 4's V1 (0.75 µs), and it leaves
     DeepSeek-V4 untouched. c8 / c16 need 1.5 / 2.0 µs: the GPU stream approaches the host stream there.
   - It is the one θ consistent with both families. But only one family reaches t_frame, so the same
     residual is equally a frames over-count in MiniMax's PIECEWISE L6: glue frames are 10–12 per piece in
     `host_counts_l6.json`, plus the FA-pair frames and the pieces fuse_minimax_qk_norm changes.
   - What decides it: a second frames-heavy host-critical family, the Qwen3.5 host rows, or a count of the
     PIECEWISE frames at the pin. Owner of the counts: exp/r4-w4d.
4. **Anomaly.** Measured c1 8k (≈12.4 ms) is slower than c2 8k (≈8.2 ms), with the same simulated
   host-bound step; its records split over cw (shared CPU) and dgxc. c1 is not used to price frames.

### Ranked lowering suspects (stripes off unless stated; significant at 2× floor and 2× SE)

| # | family / source / cell set | size | regime | layer and mechanism | owner |
|---|---|---|---|---|---|
| 1 | gpt-oss IX ITL / TPOT / tput, v0.20.2–v0.22.0 (40 cells) | ITL +18.3..19.7%, TPOT +14.9..15.5% (set means); **on: +11.4..12.2 / +8.7..9.8%** | GPU-critical | L3/L4 Marlin MXFP4 experts (A9). Identical across versions and clusters; rises with batch, falls with TP. MarlinStripes removes about two-thirds | exp/r4-gptoss |
| 2 | DeepSeek-V4 IX low-c ITL (TP8 c1–c8, DP8-EP c1–c8) | off -17..-21% at c1; **on -18..-35%** | GPU-critical | L6 side-stream overlap over-credit (§4a), compensated by #1 when stripes are off | exp/r4-w4d |
| 3 | gpt-oss CI TTFT (5) | -61.7% (on -60.6%) | mixed, Σs 1.94 | not step pricing: the c128 admission queue (A10); ITL +9.7% | coordinator (A10) |
| 4 | MiniMax TP8-EP TTFT (6) | -36.7% (v0.20.2), -27.8% (v0.21.0) | GPU-critical | EP prefill (comm direction -1.02): FlashInfer CUTLASS MoE, all-to-all | exp/r4-w4d |
| 4b | MiniMax TP8-EP tput / TPOT | +17.6..20.1% / -5..-7% | GPU-critical | EP decode, memory direction | exp/r4-w4d |
| 5 | DeepSeek-V4 IX TTFT v0.25.1 (12) and v0.21.0 (9) | +14.7% / +9.1% (all clusters); dgxc host-critical +2.1..4.2% | host-critical | Mostly the cw host-CPU scope (#7). On dgxc it is within X | — |
| 6 | MiniMax TP4 low-c ITL (diagnostic) | +68..84% | host-critical | frames class: t_frame ≈ 0.6–1.1 µs, or a frames over-count (§4b) | exp/r4-w4d (counts) |
| 7 | DeepSeek-V4 host-critical rows on h200-cw | +34..38% vs +3.2..3.3% on dgxc | host-critical | **HostCPU scope, not lowering** (§6); rule 6 excludes them | host-fit design |
| — | Kimi-K2.5 Humming via the Marlin stand-in | not measurable on dev | — | L2/L4 stand-in (§4a) | kernel rows |

## 5. Host-isolating contrasts

| contrast | result |
|---|---|
| (a) eager prefill (TTFT) vs CUDA-graph decode (ITL), same cell | DeepSeek-V4: Δhost share +0.96, Δresidual +7.6% (off) and +17.0% (on), implied host shift +0.16 / +0.20 in log (19 pairs). The decode side carries the GPU errors of §4a, so the contrast is not clean until #1 and #2 are fixed. gpt-oss and MiniMax: Δh = 0, no information |
| (b) plateau vs knee along concurrency | No like-for-like family has a host-bound ITL plateau: host share 0 at every concurrency for gpt-oss and MiniMax TP8-EP. MiniMax TP4 (diagnostic) has one: host-bound to c16, GPU-bound from c64 (§4b) |
| (c) versions | gpt-oss ITL agrees within about 1% across v0.20.2 / v0.21.0 / v0.22.0 on 13 configs, so #1 is not version-specific L6 |
| (d) vLLM vs SGLang | unavailable: no layered SGLang |
| (e) per-request host slope in ITL | Only DeepSeek-V4 reaches host-critical ITL, at c128–c256, so it is not separable from the cluster |
| (f) host CPU cluster | gpt-oss is a GPU-critical negative control (no cluster effect). DeepSeek-V4 host-critical TTFT: cw +37% vs dgxc +3.4%. MiniMax TP4: the over-predicted c2–c4 cells ran on dgxc and nb (8468), so the cluster does not explain §4b |

## 6. Identifiability and host-CPU scope

| row set | n | κ (column-normalized) | corr t_host/t_pyop, t_host/t_frame, t_pyop/t_frame | VIF |
|---|---|---|---|---|
| host-critical, off | 43 | 5.3 | -0.12, 0.54, -0.52 | 1.5 / 1.4 / 2.0 |
| host-critical, on | 44 | 4.1 | -0.01, 0.14, -0.39 | 1.0 / 1.2 / 1.2 |
| all rows, off | 288 | 3.2 | 0.75, 0.41, 0.22 | 2.7 / 2.3 / 1.2 |
| all rows, on | 288 | 3.8 | 0.45, -0.68, 0.11 | 3.7 / 2.1 / 3.0 |
| (37c904c21, before DP8-EP was lowered) host-critical | 27 | 129 | -0.47, 0.95, -0.71 | 352 / 65 / 555 |

- With DP8-EP lowered, DeepSeek-V4's host-critical rows span two layouts. The three classes become
  numerically separable (κ ≤ 30, VIF ≤ 10, so no rule-5 tie is needed).
- **But every column comes from one family**, and t_frame carries only 1.8% of it. Numerical
  separability inside one family is not θ identification (rule 9(a)).
- The public host rows have not landed (`e2e/host_rows/` absent).

**Host CPU per source:**
- InferenceX dgxc and nb: Xeon 8468, 128-vCPU VM (recorded per record).
- InferenceX cw: Xeon 8562Y+ (recorded runner, spec CPU; shared CPU at TP2/TP4 after 2026-04-27).
- vLLM CI: Nebius Xeon 8468 (inferred).
- SGLang: **unknown**, out of scope.

**Clock law.** The 1/clock law holds within one microarchitecture (HOST_SURVEY §3b, Zen 5). The serving
hosts' effective clocks are unrecorded. The cw / dgxc host-critical gap is about e^0.34–0.38 ≈ 1.4–1.5×,
larger than the spec-sheet clock ratios (base 2.8/2.1 = 1.33; turbo 4.1/3.8 = 1.08). So host θ is scoped
per key in µs (rule 6), and cycles/clock is a band only.

## 7. Precondition (amendment 6 rule 9, X = 5%)

| set (DeepSeek-V4, IX, dgxc host-critical rows) | n off / on | size off | size on |
|---|---|---|---|
| v0.21.0 TTFT | 8 / 8 | +4.2% | +3.8% |
| v0.21.0 TPOT | 3 / 3 | **+5.1% (open)** | +2.3% |
| v0.21.0 tput / ITL | 3 / 1 | -3.6 / +3.1% | -0.5 / +3.1% |
| v0.25.1 TTFT | 7 / 6 | +0.2% | +2.1% |
| v0.25.1 TPOT / tput / ITL | 3 / 3 / 1 (on: 4 / 3 / 1) | +0.1 / +2.0 / -2.7% | -2.5 / +4.9 / -2.7% |

**Status:** off fails (a) and (b); on fails (a). **The host fit stays blocked.**

The TPOT and tput rows are mixed prefill/decode, so the decode-side errors of §4a leak into them. Passing
(b) with stripes on is therefore not evidence that host θ is right.

**What unblocks it:**
1. Fix §4a's pair together: the DeepSeek-V4 overlap credit (exp/r4-w4d) and MarlinStripes as default
   (exp/r4-gptoss).
2. A second host-critical family:
   - the Qwen3.5 public host rows (exp/r4-qwen), counted by the layered core; or
   - MiniMax TP4 made like-for-like (state fuse_minimax_qk_norm and SAFETENSORS_FAST_GPU), which would also
     test t_frame against a frames count at the pin.
3. Re-run `triage.py` at the new commit. Amendment 6 is not edited.

## 8. Files

- `r4fit/triage.py`: the tool. Options: `--ldflags`, `--skip-terms`, `--summarize`.
- `r4fit/test_triage.py`: synthetic recovery, regime, identifiability, precondition and diagnostic laws.
  Each is mutation-checked.
- `r4fit/results/triage-r4-off.json.gz` and `triage-r4-on.json.gz`: per-row residual, elasticities, regime and
  cluster; diagnostic rows; decomposition; identifiability; precondition; coverage; binary sha256.
- `e2e/PREREG3.md` amendment 6.
