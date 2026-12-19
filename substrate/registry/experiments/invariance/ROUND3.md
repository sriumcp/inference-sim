# Invariant coefficients: round 3 (H200), summary for review

Branch exp/invariant-coefficients. Round 3 closed 2026-12-19. Candidate frozen at `bb0465505`, theta of record
**r11a physical-safe** (`breadth/results/breadth-h200_sxm-r11a-physical-safe.json`, sha256 `33551f31…5343`).
Gates: GATES.md amendments 7 and 8. Detail: ITERATIONS.md (rounds 3b-11), LEVERAGE.md, COEFFICIENTS.md,
e2e/PREREG2.md, e2e/results/score-dev-r11a.md, e2e/results/score-heldout-r11a.md.

**Bottom line.** Step-time accuracy is about 2x better than BLIS today (FPM pooled median |err| 8.9% vs 21.2%).
End to end it is not yet better than BLIS on the primary source: ITL matches or beats BLIS, but TTFT, TPOT and
throughput are worse, because steps that carry prefill are priced too cheap under load. Held-out confirms it:
on InferenceX BLIS today wins every metric (TTFT 11.0% vs 39.4%); on vLLM CI the candidate wins ITL, TPOT and
throughput. Of the round-3 gates only K3 passed; E1 fails on both sources.

## 1. Gates and outcomes (each against BLIS today)

| gate | target | candidate (r11a) | BLIS today | outcome |
|---|---|---|---|---|
| K1 kernel median \|err\| (179 families) | <= 8% | in-sample 14.6%, S1 15.4%, S2 (unseen family) 15.7% | no kernel-level counterpart | FAIL |
| K2 families within 2x floor | >= 40 | 14 / 179 | - | FAIL |
| K3 no coefficient at a bound | none | none at a bound | - | PASS |

Step level, FPM development (MiniMax-M2.7, vLLM 0.25.1, uniform-random routing, async; median \|err\| / signed bias):

| mode | decode r11a | decode BLIS | prefill r11a | prefill BLIS |
|---|---|---|---|---|
| pure-tp2 | 6.3% / -3% | 9.5% / -6% | - | - |
| pure-tp4 | 5.6% / -5% | 16.4% / -16% | 11.1% / -9% | 19.5% / -19% |
| tep2 | 10.9% / -11% | 18.1% / -18% | 8.5% / -1% | 17.3% / -15% |
| tep4 | 7.3% / -7% | 16.5% / -17% | 8.8% / -8% | 21.0% / -21% |
| dep2 | 9.9% / -10% | 22.9% / -23% | 10.1% / +1% | 24.5% / -24% |
| dep4 | 8.3% / -8% | 23.4% / -23% | 8.1% / -2% | 31.7% / -32% |
| pooled | 8.9% / -5% (53k rows) | 21.2% / -21% | | |

S1 (decode <= 5% in every mode): FAIL, best pure-tp4 5.6%. S2 (prefill <= 8%): FAIL, best dep4 8.1%.
Better than BLIS in every mode. The sealed FPM cells (GLM-5.3-Flash, DeepSeek-V4.1-Flash, SGLang) were not opened.

E2E (PREREG2; median \|err\| baseline -> candidate, on cells both run): see sections 5 and 6. E1 (held-out median
<= 10% for TTFT, ITL, throughput, per source): **FAIL** on both sources (section 6); BLIS today would fail it too.

## 2. Coefficient set (theta r11a)

20 fitted hardware coefficients, one set for all 179 families and every engine; l2bw (10.27 TB/s published),
nvls_bw (= link_bw) and the PCIe pair are fixed or tied. Fitted on 34,964 rows, 3 folds, physical-safe map chosen by
S2; none at a bound; tau 0.29.

| role | coefficients (fitted value) |
|---|---|
| SM compute efficiency | eps_bf16 .906, eps_fp8 .819, eps_tf32 .296, eps_mma2 .383, eps_cc .789, sfu_rate 1.92e12/s |
| memory | eta_hbm .897, bw_sm 789 GB/s per SM, lat 197 ns, p 6.55 (overlap sharpness) |
| launch / host | t_launch 2.15 us, c_cta .97 us, t_chain 131 ns, t_drv 3.86 us, t_pyop 2.96 us (t_host derived) |
| interconnect | link_bw 336 GB/s, link_alpha .33 us, comm_bw_sm 306 GB/s, net_bw 49.8 GB/s, net_alpha 11.6 us |

Rejected under amendment 8:
- **t_frame** (one CPython frame): fitted to 1 ns, the grid floor (physical floor 40 ns), corr -0.95 with t_pyop;
  the miss is t_host-priced graph replays and C++ below the binding, not frames (tests 3, 4).
- **per-SM L2 rate (l2sm)**: ran to its upper bound (the L1 port) and dragged bw_sm unphysical; S2 worse; no family
  is per-SM-L2-bound, the swap-GEMM shortfall was a stale sample (tests 3, 4, 5). Closed.
- **t_rt** (non-launch runtime/driver call): identified at 1.29 us, inside range, NCCL S2 .353 -> .227, but overall
  S2 .1571 -> .1647 (43 families worse) (test 4).
The r11ab MoE change (C_PERSIST, C_DG_SLOTS) was not kept: kernel S2 .1614 vs .1571, FPM unchanged.

## 3. Mechanisms found this round

- **t_pyop unit unification**: the harness counted one t_pyop per eager module forward, the step model one per binding
  call; 12 fine units per launch takes t_pyop from 18.5 to 2.96 us.
- **DP dummy forward**: with DP > 1 idle ranks run `execute_dummy_batch`; the measured step queues behind the last
  in-flight dummy forward. Priced as GPU time.
- **Triton/FlashInfer MoE from compiled cubins**: occupancy from real register counts, the compiled k-loop, lockstep
  warpgroups (wgmma drained per k-step), and the token-tile step at 64.
- **Withdrawn r7a**: its EP-decode gain (tep2 .117 -> .033) came from FlashInfer over-prediction offsetting an
  unrelated in-step deficit; it vanished when the kernel was fixed (r8a). Lesson: a step-level gain needs a
  kernel-level check of every family it moves.
- **NCCL selection ported**: algorithm/protocol choice of NCCL 2.28.9/2.29.2 from source, then chunk loops, Simple
  slice rounds and per-slice sync (rounds 10-11); ring Simple bias -.051 -> -.015.
- **Async-off config fix**: the FPM pure-tp4 cell ran `--no-async-scheduling` (resolved config); it had been priced
  with the async window. Now serial; bounds the serial host at about 0.5 ms per step.
- **FlashInfer expected_m**: the block-scale MoE runner chooses tile and swapAB from expected_m = the call's rows,
  not the per-expert count.

## 4. Speed

- Pure-Go step pricer (`--exp-step-ir`): byte-identical to the Python reference, pipe hook removed, no Python at run
  time.
- Core sim x1.48 median against main (range 1.07-2.59), byte-identical (delta-contract RFC steps 1-5,
  exp/sim-speed, merged here); 19% faster on the experiment cells.
- IR build 5-21x faster cold, about 14 s warm (lowering cache).
- One-command dev rescore: `e2e/rescore.sh THETA TAG`. This round's full dev rescore finished every IR build
  (r8a left 7 cells unbuilt).

## 5. E2E development (final rescore, r11a; 119 cells by both, 11 dp>1 baseline-only, 12 MTP not scoreable)

| source | metric | BLIS today | candidate | floor (F1) |
|---|---|---|---|---|
| InferenceX (n=102) | TTFT | 13.9% (-10%) | 34.1% (-34%) | 0.4% |
| | ITL | 9.8% (+2%) | **9.6%** (0%) | 0.1% |
| | TPOT | 7.3% (-2%) | 13.6% (-11%) | 0.2% |
| | tput/GPU | 6.8% (+2%) | 16.0% (+14%) | 0.2% |
| vLLM CI (n=17) | TTFT | 45.3% (-45%) | 50.5% (-51%) | proxy 0.4% |
| | ITL | 22.3% (+22%) | **15.3%** (+3%) | 0.1% |
| | TPOT | 20.2% (+20%) | **9.9%** (+4%) | 0.2% |
| | tput/GPU | 16.1% (-16%) | 40.5% (+40%) | 0.2% |

Median \|err\| (signed bias). **Finding**: steps carrying prefill are priced too cheap under load (TTFT -34%, TPOT -11%
and throughput +14% on InferenceX), while decode-only ITL matches or beats BLIS. BLIS-today's coefficients were fit on
ledger fit units, so dev flatters it (PREREG2 section 5).

## 6. E2E held-out (scored once)

Frozen before any measured value was read: HEAD `bb0465505`, theta sha256 `33551f31…5343`, cells sha256
`c8e13ddd…` (e2e/results/freeze-heldout-r11a.json, committed in dc6eaf9cb). Scored once by e2e/score_heldout.py.
84 held-out cells: 60 scored by both, 20 dp>1 baseline-only (the step model refuses dp > 1; not run, no code changed),
4 GLM-5.3 MTP cells not scoreable by either (acceptance unknown). Source B ran the 3-repetition prefix-cache procedure.

| source | metric | BLIS today | candidate | floor (F1, post-hoc) |
|---|---|---|---|---|
| InferenceX (n=52) | TTFT | **11.0%** (-7%) | 39.4% (-39%) | 0.4% |
| | ITL | **6.7%** (+2%) | 10.8% (0%) | 0.2% |
| | TPOT | **7.6%** (+2%) | 11.9% (-10%) | 0.2% |
| | tput/GPU | **7.2%** (0%) | 14.7% (+14%) | 0.2% |
| vLLM CI (n=8) | TTFT | 41.1% (-41%) | 41.1% (-41%) | 0.5% |
| | ITL | 44.4% (+44%) | **20.8%** (+16%) | 0.0% |
| | TPOT | 32.5% (+32%) | **19.6%** (+15%) | 0.8% |
| | tput/GPU | 11.9% (-12%) | **4.3%** (+1%) | 0.4% |

E1 (candidate, primary metrics): InferenceX 39.4 / 10.8 / 14.7% FAIL; vLLM CI 41.1 / 20.8 / 4.3% FAIL.
E2: on InferenceX BLIS today is better on every metric; on vLLM CI the candidate is better on ITL, TPOT and throughput
and equal on TTFT. The same prefill signature as dev: TTFT -39%, TPOT -10%, throughput +14%. Worst models:
DeepSeek-V4-Pro v0.25.1 TP8 (TTFT -53%, TPOT -37%, throughput +58%) and MiniMax-M3 (TTFT -49% on InferenceX; on vLLM CI
TTFT -76% and ITL +47% for both models). MiniMax-M2.5 on vLLM CI is within 6% on every metric (BLIS: 6-21%).
Baseline-only dp>1 cells, BLIS today: InferenceX TTFT 4.7%, ITL 12.8%, tput 13.9% (n=15); vLLM CI 35.9 / 31.0 / 4.9% (n=5).

## 7. Round 4, ranked

1. Prefill-carrying and mixed-step pricing plus inter-step host gaps: the e2e driver (TTFT, TPOT, throughput).
2. dp > 1 in the step model (11 dev and 20 held-out cells are baseline-only).
3. Lazy, memoized, factorized Go lowering, so no Python build step: price what the sim meets, memo by (op, T),
   attention by request shape.
4. Prompt-canonicalization skip and a cheap hash in sim/llmd (about 16% of runtime when no prefix plugin is on).
5. Lazy router metrics.
6. Remaining kernel drivers: NCCL ~12 us fixed cost, EP decode deficit at B > 64, pure-tp4 prefill, Marlin, Mamba2.
7. Move theta out of the IR.
