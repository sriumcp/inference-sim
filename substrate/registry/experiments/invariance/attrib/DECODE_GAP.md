# Why the layered core over-predicts decode ITL (gpt-oss, MiniMax-M2.5 TP4)

Experiment-only, dev cells only, θ r11a. No pricing changed; BLIS today untouched (R10).
Scripts: `attrib/decode_gap.py <score.json>` (joins cells with step prices, regressions, counterfactuals) over
`TestDecodeGapReport` (`engines/vllm/core/kernelmodel/decode_gap_report_test.go`, skipped unless
`BLIS_DG_REPORT=<file>`): both cores price identical uniform decode batches (B 1-256, context = 0.9 ISL + 0.9 OSL/2)
with the cells' engine (gpt-oss: Marlin, FLASH_ATTN, block 16; MiniMax: FLASHINFER, PIECEWISE, fp8 KV, block 16, Triton MoE).
Score input: `w4/score-dev-gptoss-mm25-layered.json` (session 3; untracked).

## 1. Referee: measured median ITL is the decode step

- The sim's median ITL equals the step price at B = c (gpt-oss TP1 1k c4: sim 7.20 ms, step 7.15; TP1 8k c64: 32.6 vs 32.3),
  and measured ITL ≈ TPOT at c ≤ 4 (6.25 vs 6.39 ms), so one token per chunk: **(d) client ITL definition is ruled out**
  (stream_interval default 1 at the pin, `config/scheduler.py:313`).
- Step price vs measured (mean signed / mean |err|):

| group | n | layered | today |
|---|---|---|---|
| gpt-oss all | 43 | +18.4% / 20.3% | -2.6% / 12.5% |
| MiniMax TP4 | 12 | +35.1% / 36.2% | +5.3% / 13.2% |
| gpt-oss TP1 | 12 | +31.7% / 31.7% | +12.8% / 14.2% |
| gpt-oss TP2 | 11 | +22.1% / 22.1% | +2.2% / 6.5% |
| gpt-oss TP4 | 14 | +9.7% / 15.2% | -12.2% / 12.6% |
| gpt-oss TP8 | 6 | +5.5% / 6.0% | -20.1% / 20.1% |
| gpt-oss c<=8 | 21 | +9.3% / 10.5% | -10.3% / 11.1% |
| gpt-oss c>=16 | 22 | +27.1% / 29.6% | +4.7% / 14.0% |
| MiniMax c<=4 | 5 | +64.1% / 64.1% | -1.5% / 13.0% |
| MiniMax c>=64 | 5 | +6.9% / 9.6% | +7.9% / 12.3% |

## 2. Where the two cores differ (same batches; full tables from the script)

gpt-oss (full graph, device-bound in the layered core; host 0.4-5.3 ms overlaps):

| TP, B (ctx 1383) | layered experts | today grouped_moe | HBM bound of the active experts | layered attention | today attention |
|---|---|---|---|---|---|
| 1, 4 | 4846 | 3005 | 1510 | 547 | 793 |
| 1, 64 | 24802 | 17855 | 11001 | 1934 | 862 |
| 4, 4 | 2300 | 784 | 377 | 495 | 698 |
| 8, 4 | 1870 | 392 | 189 | 495 | 682 |

Today's core charges host serially (NoOverlap; 1.28 ms TP1, 1.52 TP4) but prices MoE 30-80% cheaper; the layered core
overlaps host and prices Marlin at 2.2-3.5x the HBM bound at B ≥ 16 (today 1.6-1.7x). Everything else is close.

MiniMax TP4 PIECEWISE: the layered step is **host-bound**: host 14.5-15.6 ms (≈ 4250 units x t_pyop 2.96 us: piece glue
125 x 13, eager attention pair 62 x 41, chain) against device 6-9 ms. Measured ITL is 7.9-8.7 ms at c 2-4 and flat in
batch and context (1k vs 8k: 7.90 vs 8.17 ms), the host-bound signature, so H ≈ 8 ms. A host channel of 14.5 ms is
impossible under any overlap (H ≤ ITL in steady state). Today prices the same step at 8.3-9.2 ms (host 3.6 ms serial).

## 3. Regressions (relative least squares; diagnosis, not a θ fit)

| data, core: model | coefficients (const in us) | mean abs res | max |
|---|---|---|---|
| gpt-oss c<=64, layered: device | device 0.83 | 10.0% | 40.2% |
| gpt-oss c<=64, layered: experts+attn+linear+coll+other | experts 0.656, attn 0.624, linear 0.861, coll 0.849, other 4.68 | 3.6% | 37.9% |
| gpt-oss c<=64, today: moe+gemm+attn+coll+host | moe 1.03, gemm 0.369, attn 0.313, coll 1.32, host 1.72 | 4.8% | 39.1% |
| gpt-oss c<=64, layered: experts+attn+const | experts 0.73, attn 0.41, const 2.17e+03 | 4.3% | 37.6% |
| gpt-oss c<=64, today: moe+attn+const | moe 1.06, attn -0.396, const 3.58e+03 | 4.6% | 40.1% |
| MiniMax TP4 c<=128, layered: device | device 1.08 | 20.0% | 49.1% |
| MiniMax TP4 c<=128, layered: experts+attn+linear+coll+other | experts -1.22, attn 0.619, linear 99.9, coll -14.2, other -192 | 7.3% | 24.1% |
| MiniMax TP4 c<=128, today: moe+gemm+attn+coll+host | moe -0.144, gemm -102, attn 2.59, coll 39.2, host 8.75 | 5.6% | 27.4% |
| MiniMax TP4 c<=128, layered: experts+attn+const | experts 0.705, attn 0.86, const 5.94e+03 | 8.4% | 32.9% |
| MiniMax TP4 c<=128, today: moe+attn+const | moe 0.967, attn 3, const 969 | 11.6% | 32.3% |

gpt-oss: the layered device needs x0.83 overall; by component, experts x0.66-0.73 carries it (linear and collectives
x0.85; attention x0.4-0.6 is collinear with B and the noisier term). MiniMax: the layered device alone needs x1.08 (the
host, not the device, is over-priced); per-component fits on 12 MiniMax cells are ill-conditioned (meaningless signs).

## 4. Hypotheses

- **(a) rows in isolation vs served steady state.** L2: weights cannot be reused across layers or steps (active
  experts 50-1400 MB a layer at TP1 vs 50 MB L2); `l2bw` is an assumed prior no row informs. Launch overlap: within a full
  graph the layered core already charges the graph's chain once. Clocks: no evidence. What remains is shape transfer:
  the Marlin rows (E 384/896, K 7168/3584) validate the lowering, but the gpt-oss shape (E 128, K 2880) is outside them
  (§8.2a). Not settled without rows at that shape.
- **(b) host serial vs async.** The layered composer requires async (misc.go host: refuses a synchronous scheduler)
  and charges max(device, host, update); async is on by default at the pin (`config/vllm.py:1891`). Not the cause for
  gpt-oss (device-bound). For MiniMax overlap cannot help: the host channel alone exceeds the measured ITL.
- **(c) fixed costs counted twice.** gpt-oss: sampler, logits gather, prepare-inputs device sum < 0.1 ms; no double count.
  MiniMax: the eager attention ops' launch (t_host 6.8 us, fitted on eagerly launched torch ops, so it includes the op's
  own dispatch) and the EagerAttention count (20 ops) can both cover the two split-op calls: at most 2 x 62 x 2.96 =
  0.37 ms, 2.5% of the 6.5 ms excess. Minor.
- **(d) ITL definition.** Ruled out (section 1).

## 5. Ranked causes (counterfactual step error vs measured, script section "Counterfactual")

| family | as priced | counterfactual | after |
|---|---|---|---|
| gpt-oss (43) | +18.4% / 20.3% | experts x0.8 | +2.1% / 8.6% |
| gpt-oss (43) | +18.4% / 20.3% | experts x0.67 | -8.6% / 10.4% |
| MiniMax TP4 (11, c1 excluded) | +36.8% / 38.0% | t_frame 2.0 us | +21.8% / 22.6% |
| MiniMax TP4 (11, c1 excluded) | +36.8% / 38.0% | t_frame 1.25 us | +10.3% / 11.8% |
| MiniMax TP4 (11, c1 excluded) | +36.8% / 38.0% | t_frame 0.5 us | -0.3% / 8.2% |
| # | cause | cells | explained | layer | fix the rules allow |
|---|---|---|---|---|---|
| 1 | MiniMax PIECEWISE host: Python frames (2802 of ~4250 units a step) priced at t_pyop 2.96 us, an op's price. Measured H ≈ 8 ms implies t_frame ≈ 1.25 us (0.42 t_pyop) with ops at 2.96 | 12 MiniMax TP4 (c ≤ 16 most) | +37% -> +10% (|err| 38 -> 12%) at t_frame 1.25 | θ HostCPU (classes already carried in plan.HostCount) | a separate t_frame term, identified on the serving CPU class by a frame-chain microbenchmark (ATTRIBUTION §7); not from e2e (that would be a secondary fit needing the invariance test) |
| 2 | gpt-oss Marlin MXFP4 experts at 1.5x what the served step implies, TP-proportional, grows with B | 43 gpt-oss | +18% -> +2% (|err| 20 -> 9%) at experts x0.8; x0.67 overshoots to -9% (attention/linear also absorb some) | L3/L4 Marlin (shape transfer) or L1 eps_mma2 | Marlin MXFP4 kernel rows at E 128, K 2880, M ≤ 128 into the kernel-row fit; or a code-level reason the exec config or dequant/MMA overlap (ILP) differs at K 2880. Block-8 MMA count fix already rejected at kernel level (§8.2a) |
| 3 | gpt-oss attention at large B (layered 2-4x today's at B ≥ 64) | c ≥ 32 TP1/TP2 | regression x0.4-0.6, collinear | L4 FA3 decode (split/combine) | FA3 decode rows at B 64-128, ctx 1-8k (gpt-oss head 64, sinks, window 128) |
| 4 | eager attention launch vs EagerAttention ops overlap | MiniMax | ≤ 0.4 ms of 6.5 | L6 counts | settle with the host trace (ATTRIBUTION §5) |

Open: MiniMax 8k c1 measures 12.4 ms ITL against 7.9-8.7 at c 2-4 (an A6-like run artifact; excluded from the
counterfactual). Today's PerClass sum differs from its step at long context (TP1 B 64: 21.4 vs 22.6 ms): reporting only.

**No fix implemented**: neither cause is a lowering or like-for-like bug. Cause 1 is a θ term not identifiable from
kernel rows; cause 2 needs kernel rows at the served shape (counts at the pin were already verified, §8.2).

## 6. t_frame: declared secondary HostCPU fit (PREREG3 amendment 2). Declaration, written before any rescoring

- **Term.** `t_frame` (θ HostCPU, scope h200 / x86 host): one Python call frame of library code. The layered core
  prices host operations and views at `t_pyop` and frames (plan.HostCount.Frames: piece glue 12 per piece, eager
  attention pair 21 per layer) at `t_frame`. Nothing else changes; BLIS today is untouched.
- **Fit set (one family, one version).** MiniMax-M2.5 v0.22.0 TP4 PIECEWISE, c ≤ 4 excluding c1 (8k c1 is the
  run artifact of §5): `1024x1024-c2`, `1024x1024-c4`, `8192x1024-c2`. Objective: mean |log(sim median ITL / measured)|
  over a grid of t_frame, layered core, sims from `blis score --sims-only` at this branch.
- **Held out, no refit.** H1 MiniMax-M2.5 v0.21.0 TP4 (4 cells, other version); H2 MiniMax-M2.5 v0.22.0 TP4 cells not in
  the fit set (c1, c64, c128, c256); H3 gpt-oss-120b, 43 cells, v0.20.2/v0.21.0/v0.22.0 (other family; frames enter its
  non-graph steps). Metrics: TTFT, ITL, TPOT, output tput/GPU.
- **Pass rule.** For every held-out group and every metric, the layered mean |err| after is at most the mean |err|
  before + 0.5 pp; and t_frame lies in [0.05, 2.0] us and below t_pyop (plausibility, section 6 result cites the
  reference figures). Fail on any one: revert, record why.
- **Limbs that cannot be tested.** DSV4 v0.21 eager prefill (the ATTRIBUTION_R4 counter-check) and every SGLang cell are
  not lowered by the layered core (Layer 6 refuses them), so t_frame cannot move them; the "both engines" limb of the
  invariance test is therefore not available and is reported as untested, not passed.

### 6.1 Result: FAILS the declared rule; reverted

Implementation `71191be4e` (θ term `t_frame`, `motif.Shape.HostFrames`, frames priced apart in `waves.hostOps`; at
t_frame = t_pyop every layered test is unchanged), reverted by the next commit. Script `attrib/tframe_fit.py`
(needs `71191be4e` checked out; rebuilds blis per grid value because `--registry-overlay` does not reach the layered
sets in `blis score`: a tooling gap), output `attrib/tframe_fit_out.md`.

- Fit: t_frame = **0.75 us** on the grid (fit-set mean |log ITL ratio| 0.58 -> 0.03). Plausibility: inside [0.05, 2.0]
  and 0.25 t_pyop. Reference: a bare CPython 3.9 call costs 24-55 ns on this Mac (empty / 3-arg / kw-only + attribute,
  `timeit`), so 0.75 us is a library frame of ~15-30 bare calls' work; no public serving-CPU figure was retrieved.
- Held out: H1 (other version) ITL 35.0 -> 6.4%, TPOT 34.7 -> 12.2%, tput 23.7 -> 12.2%, but **TTFT 28.0 -> 29.3% (+1.4 pp:
  fail)**. H2 **ITL 12.1 -> 15.4, TPOT 10.8 -> 18.6, tput 12.7 -> 16.0% (fail)**. H3 gpt-oss unchanged to 0.1 pp (frames
  only enter its non-graph steps, which are device-bound): not informative.
- Why it fails: (1) H2's whole degradation is one cell, 8k c1 (measured 12.4 ms, the artifact of §5; ITL 14.5 -> 8.3);
  the c ≥ 64 cells are device-bound and unchanged. (2) TTFT, already low by 28-29% in both pricers (A8: eager-prefill host
  under-counted), drops a further 6-12 ms because the prefill steps' frames get cheaper. Both are other errors that the
  old frame price was partly hiding (H2) or that a cheaper frame exposes (TTFT), which DESIGN §2.3 rule 3 treats as a
  compensating error, not a pass. Excluding the c1 cell now would be post hoc.
- To retry: re-declare once the eager-prefill host counts (A3/A8, `host_counts_l6.json`) are in the recipe, with the
  c1 artifact excluded a priori; the SGLang limb stays untestable until SGLang is lowered.

## 7. Did gpt-oss decode run Marlin? Yes (like-for-like holds)

- Server logs (`~/.cache/blis-invariance/e2e/inferencex/serverlogs_dev`, every gpt-oss dev run): `Using 'MARLIN' Mxfp4
  MoE backend.` at v0.20.2, v0.21.0 and v0.22.0 (logs that do not print it carry the `VLLM_MXFP4_USE_MARLIN` env warning
  and are truncated multi-worker logs).
- Code at the cells' versions (`vllm/model_executor/layers/fused_moe/oracle/mxfp4.py`: v0.20.2:385, v0.21.0:422,
  v0.22.0:526): `select_mxfp4_moe_backend` returns `MARLIN` once at layer construction when the env is set; the
  experts class is `MarlinExperts` (v0.21.0:163-167). No branch on M, phase or graph mode; inside Marlin only
  block_size_m varies with M, which the lowering already follows (§8.2 of ATTRIBUTION_R4).
- OperatorX artifacts (`r4traces/operatorx-gh`, 159 zips) are operator microbenchmarks, not served traces: the gpt-oss
  rows there are dense GEMMs only (1056 H200 rows, `gemm_gpt_oss`); no MoE row at K 2880. They cannot show the decode
  kernel, and they do not supply the missing Marlin rows at the gpt-oss shape.
- So round 3's better ITL (9.1%) on Triton MXFP4 priced a kernel the runs did not use; it was a compensating error. The
  gpt-oss ITL gap stays cause 2 of §5 (Marlin at an unmeasured shape). No lowering change; nothing to rescore.

## 8. Eager-prefill host counts and t_frame retry. Declaration, written before rescoring

- **Counts (L6, by code analysis at 3b3ffc977c; `attrib/host_counts_l6.json` eager_prefill.custom_ops_*).** A step whose
  padded tokens exceed the capture ceiling runs the split graph without CUDA graphs under VLLM_COMPILE: each compiled
  piece runs its Inductor wrapper (one launch each, already priced by t_host) and each opaque custom op runs its Python
  body, which no plan counted. Per decoder layer, net of one frame per launch: MiniMax-M2.5 (TP4, Triton fp8 MoE,
  FlashInfer) 279 frames, 19 ops, 155 views; gpt-oss (TP1, Marlin) 169 frames, 8 ops, 70 views. No GPU-CPU sync per
  layer in either path. Lowered as `plan.HostActions.EagerLayer` x `Layers`, paid only in eager steps
  (`misc.host`, step channel). Compile-off (mode NONE) module frames stay open (no lowered family runs it).
- **Pricing.** Ops at t_pyop; frames **and views** at t_frame (a view/metadata call is a C-implemented method, a
  Python-level cost; no plan had views before, so this moves nothing else).
- **Fit and rule: unchanged from §6.** Fit on MiniMax v0.22.0 TP4 1k c2, 1k c4, 8k c2 (c1 stays in H2). Held out H1, H2,
  H3, all four metrics; pass iff no held-out group's mean |err| rises more than 0.5 pp on any metric, and t_frame in
  [0.05, 2.0] us below t_pyop. Baseline: the layered core before §8 (`/tmp/dg/baseline-layered.jsonl`, the §6 t_pyop run).

### 8.1 Result: FAILS again; pricing reverted (counts kept in host_counts_l6.json)

Experiment `e14e302cc` (EagerLayer lowered, t_frame term, views at t_frame), reverted by the next commit. Output
`attrib/tframe_fit_out2.md` (columns: today, layered before, layered after; mean |err|):

| group | TTFT today / before / after | ITL | TPOT | tput |
|---|---|---|---|---|
| FIT (v0.22 c2/c4) | 32.4 / 29.0 / 32.0 | 6.9 / 79.3 / 3.2 | 5.7 / 76.3 / 2.1 | 3.5 / 42.0 / 1.6 |
| H1 MiniMax v0.21 | 27.7 / 28.0 / **29.3** | 10.5 / 35.0 / 6.4 | 10.8 / 34.7 / 12.2 | 8.8 / 23.7 / 12.2 |
| H2 MiniMax v0.22 rest | 27.6 / 29.0 / 25.6 | 18.7 / 12.1 / **15.4** | 19.9 / 10.8 / **16.8** | 18.1 / 12.7 / **14.1** |
| H3 gpt-oss (43) | 16.7 / 15.3 / 15.3 | 12.1 / 21.1 / 21.1 | 10.1 / 16.2 / 16.2 | 15.9 / 15.4 / 15.4 |

- t_frame refits to 0.75 us (the eager counts do not move the fit cells' ITL). Plausible: a bare CPython call is
  ~30-60 ns ([pythonspeed](https://pythonspeed.com/articles/python-extension-performance/), [gregros.dev](https://gregros.dev/runtimes/every-language-is-fast);
  24-55 ns on this Mac), a PyTorch Python-to-C++ op dispatch 1-5 us ([zeroentropy](https://zeroentropy.dev/concepts/pytorch-internals/), consistent with t_pyop 2.96 us);
  0.75 us sits between: a library frame with a body.
- The eager counts help TTFT where the step is host-bound (H2 TTFT 29.0 -> 25.6%; fit 8k c2 +) but cannot close A8:
  MiniMax 8k prefill is device-bound (170 ms device vs ~45 ms host after the counts); the 8k TTFT gap (~100 ms) is
  device or scheduling, not host. gpt-oss is unchanged (its eager steps are device-bound).
- Fails on: H1 TTFT +1.4 pp (1k-equivalent v0.21 8k cells: cheaper decode steps shorten the time-to-first-token wait less
  than the cheaper frames cut it), and H2 ITL/TPOT/tput, driven by the 8k c1 cell (measured 12.4 ms ITL; priced 8.3
  after) kept in as declared, plus c>=64 TPOT (mixed steps now cheaper). Same mechanism as §6.1: the t_pyop frame price was
  hiding other residuals.
- Kept: the counts (`host_counts_l6.json` eager_prefill.custom_ops_minimax_m2, _gpt_oss) and the report test
  `TestPrefillHostReport`. Not kept: any pricing change. Open: gpt-oss Marlin experts (kernel rows vs e2e; no public
  rows at E 128, K 2880), unchanged and not tuned around.

## 9. PREREG3 amendment 4: V0 default, V1 selectable for the vLLM freeze

- **V0** (default, embedded): θ `h200-r11a` alone; frames priced at t_pyop. sha256 of
  `coefficients/layered/h200-r11a.yaml`: `64735f8e35385231525bfb85e0d81164b842f1af3c714fea7a36947bdaf5b488` (unchanged).
- **V1**: `--registry-overlay substrate/registry/experiments/invariance/theta/v1-tframe` (on `blis run`, `replay`
  and `score`, which forwards it to every cell). It adds the set `h200-tframe` (t_frame 0.75 us), so frames are priced
  at t_frame, operations and views at t_pyop; t_frame is an optional θ term (absent: V0's expression, bit for bit).
  The Result records the overlay (`data.registry.overlays` with its hash) and the kernel provenance names t_frame.
- **Refit at this branch** through the overlay (`attrib/tframe_fit_v1.py`, the §6 procedure and fit set): minimum
  0.75 us (objective 0.584 -> 0.031), as in §6.1 and §8.1.
- **Host counts are V0's.** §8's eager-layer counts (`EagerLayer`) are not lowered in either variant: they change
  V0's eager-step prices, so adopting them is a lowering change that needs its own declaration (open question).

## 10. A9b: why the two vLLM sources disagree on gpt-oss, and Marlin's schedule

Scripts: `a9b_roles.py` (roles, regression), `a9b_rescore.py` (e2e), `a9b_kernel_rows.py` (kernel rows); report rows
`gpt-oss-120b-oai` added to `TestDecodeGapReport`. Dev cells only; BLIS today untouched.

**Like-for-like across sources (the whole source split).** Same attention backend (FLASH_ATTN), FULL_AND_PIECEWISE,
async scheduling, stream_interval 1 on both. The difference is the MoE backend: every InferenceX gpt-oss cell sets
`VLLM_MXFP4_USE_MARLIN=1` (server.log `Using 'MARLIN' Mxfp4 MoE backend`). The vLLM CI cell sets nothing, so the pin's
gpt-oss priority list picks TRITON (OAI triton_kernels) on SM90 (`oracle/mxfp4.py:460-498@3b3ffc97`; triton_kernels ships in
the wheel, `CMakeLists.txt:1420-1422`, `setup.py:426-431`). Today's core prices both backends with one weight-format ramp. It
lands on Marlin's speed, so it is close on InferenceX and +22% on CI. The layered core prices OAI 25-35% below Marlin. It is
+6% on CI (OAI) and +18% on InferenceX (Marlin).

**Roles (both sources, joint regression; IX c<=64 + CI).** Layered: 0.66 experts(Marlin) + 0.96 experts(OAI) +
0.63 attention + 0.95 rest + const, mean |res| 3.5%. Only the Marlin experts role splits the sources. Attention x0.63 is
common to both sources (FA3 at large B is still open; at TP1 B64 ctx 7.8k the bf16-KV HBM bound is 3.9 ms against 5.6 ms
priced, and today's 1.7 ms is below that bound).

**Cause (code analysis, Layer 3).** `moe.Marlin` (a port of round 3's `lower_marlin`/`gemm(persistent=1)`) splits K into
whole parts until the work fills the grid, then prices launch waves (`ceil(units / (SMs x occ))`). The Marlin MoE kernel
launches its grid once: data-parallel whole tiles, then stream-K stripes of `ceil(kt*part2/grid)` k-tiles per CTA
(`csrc/moe/marlin_moe_wna16/marlin_template.h:344-365@3b3ffc97`, "DP + two-tile SK"). It is balanced to one k-tile and has no
waves. Example, TP4 decode B=4: 180 tiles over 264 CTAs is priced as 2 waves of half-K, which is one full tile per slot. The
kernel runs 33 of 48 k-tiles, so the price is 1.47x. Fix: `marlinStripes`, behind `moe.MarlinStripes` (build switch). Test
`TestA9bMarlinStripesBalanceTheKTiles` is behavioural: 7 mutants, 6 killed; the 7th (two-tile threshold) is equivalent for
the busiest CTA.

| group (median abs err %) | n | core | TTFT | ITL | TPOT | tput |
|---|---|---|---|---|---|---|
| gpt-oss InferenceX (Marlin) | 40 | today / layered / layered+stripes | 7.0 / 7.5 / 7.2 | 7.6 / 17.0 / **8.3** | 7.5 / 14.6 / **5.9** | 7.6 / 12.6 / **6.2** |
| gpt-oss vLLM CI (OAI) | 1 | today / layered / +stripes | 32.9 / 47.6 / 47.6 | 22.7 / 6.1 / 6.1 | 21.4 / 5.2 / 5.2 | 16.4 / 3.5 / 3.5 |
| DeepSeek-V4 InferenceX (Marlin) | 12 | today / layered / +stripes | 9.1 / 65.4 / 67.9 | 11.2 / 13.1 / **15.3** | 10.4 / 33.0 / **40.0** | 12.1 / 51.0 / **66.1** |

Kernel rows at r11a (vLLM Marlin, moe table): mxfp4 median log(pred/meas) +0.001 -> -0.071 (|e| 0.069 -> 0.115); int4
+0.019/+0.042 -> -0.069/-0.048. r11a was fitted with the wave schedule, so these rows now read ~7% low.

**Not adopted (default off).** The rule "no other family may worsen" fails on DeepSeek-V4. Its TPOT is already −12..−66%
(too fast) with waves, and stripes make it faster. That is a compensating error inside the DSV4 lowering, which another
agent owns, and is not tuned here. Large-B gpt-oss stays +20..+40% (TP1/TP2 c>=32): Marlin compute (tensor + dequant summed,
ILP 1) and attention, both open. Adopting stripes needs: (1) a kernel-row refit of r11a with stripes, since a θ refit on the
kernel rows is not e2e tuning; (2) DSV4's TPOT residual located by its owner.

## 11. A9b after the DeepSeek-V4 lowering fix (merged fork/exp/r4-w4c 37c904c21)

`attrib/a9b_rescore_all.py`, every dev cell, median |err| TTFT / ITL / TPOT / tput; "moved" = cells whose layered sims change:

| source | family | n | today | layered (waves) | layered (stripes) | moved |
|---|---|---|---|---|---|---|
| inferencex | deepseek-v4-pro | 12 | 9.1 / 11.2 / 10.4 / 12.1 | 5.7 / 9.0 / 10.4 / 8.9 | 4.8 / 14.4 / 12.6 / 12.1 | 12 |
| inferencex | gpt-oss-120b | 40 | 7.0 / 7.6 / 7.5 / 7.6 | 7.5 / 17.0 / 14.6 / 12.6 | 7.2 / 8.3 / 5.9 / 6.2 | 40 |
| inferencex | minimax-m2.5 | 6 | 23.4 / 8.3 / 2.9 / 2.8 | 29.5 / 11.3 / 15.7 / 18.7 | unchanged | 0 |
| vllm-ci-perf | gemma-4-31b | 5 | 46.1 / 87.4 / 21.5 / 15.5 | 44.0 / 24.7 / 21.4 / 28.4 | unchanged | 0 |
| vllm-ci-perf | gpt-oss-120b | 5 | 32.9 / 22.7 / 21.3 / 16.3 | 47.6 / 6.1 / 5.1 / 3.5 | unchanged | 0 |
| vllm-ci-perf | kimi-k2.5 | 4 | 11.7 / 3.2 / 15.5 / 3.8 | 20.4 / 0.4 / 8.2 / 2.0 | 24.0 / 12.2 / 0.8 / 11.1 | 4 |

**DeepSeek-V4 runs Marlin** at every dev config (server.log `Using 'MARLIN' Mxfp4 MoE backend`, `MarlinExperts`, v0.21.0 and
v0.25.1 TP8). The change touches only its experts role (`TestRoleReportOfScenario` on the c1 cell: experts 2671 -> 2163 us at
B=1, 9496 -> 6114 at B=8; every other role unchanged). Against measured ITL (1k, v0.21.0):

| c | measured | waves (err) | stripes (err) |
|---|---|---|---|
| 1 | 12492 | 10438 (-2054) | 9931 (-2561) |
| 4 | 14183 | 13514 (-669) | 11875 (-2308) |
| 8 | 16227 | 17811 (+1584) | 14429 (-1798) |
| 64 | 32535 | 41659 (+9124) | 37079 (+4544) |

The worsening is a second error that the fix exposes. With stripes, the step is short by a near-constant 1.8-2.6 ms at c1-c8,
and the measured slope from c1 to c8 is 534 us/token against 643 with stripes and 1053 with waves. At c1 the step was already
2.1 ms short with waves. At c4-c8 the waves over-price of Marlin cancelled that shortfall.

The shortfall does not depend on batch, and it is the size of the aux-stream overlap credit. At B=1 the roles sum to
13.7 ms and the step is 9.9 ms, so 3.7 ms of role time is credited as concurrent; the measured ITL allows about 1.4 ms. The
candidate ops are the aux-stream lanes of `engines/vllm/core/lowering/forward_dsv4.go:118-123` (compressor and indexer input
GEMMs on aux 1-3 at <= 1024 tokens) and `:174-178` (shared expert on aux 1 at <= 256 tokens), with the per-step stream count at
`:263-278`. That lowering belongs to exp/r4-w4d and is not touched here.

**Kimi-K2.5 CI** moves because its experts run Humming, which is priced through the Marlin motif as a stand-in
(`engines/vllm/kernels/moe/facts.go:23-26`). Marlin's stripes have no code basis for Humming.

**Joint fit with stripes** (`r4fit/run_variant.py`; kernel checkpoint `attrib/a9b_stripes_ckpt.py`: 524 of 525 vLLM Marlin rows
re-lowered, the 1 row with an ambiguous key kept; amendment-5 rules and bands unchanged). Results are in `r4fit/results/fit-r4-joint-a9b-{base,stripes}.json`:

| | waves | stripes |
|---|---|---|
| kept terms (both: none; joint θ = r11a) | [] | [] |
| kernel S2 median (r11a) | 0.1571 | 0.1571 |
| kernel S2, moe group | 0.1464 | 0.1505 |
| e2e CV, LOFO = LOVO mean4 at r11a | 0.1253 | 0.0772 |
| dev mean4: gpt-oss IX / DSV4 / MiniMax / gpt-oss CI | 0.129 / 0.085 / 0.188 / 0.156 | 0.069 / 0.110 / 0.188 / 0.156 |

The default stayed off here: DeepSeek-V4 and Kimi worsen. §12 lowers both and turns it on.

## 12. DeepSeek-V4 streams, Humming's own schedule, and A9b on by default

The base is fork/exp/r4-int at 8494a1a0a (SGLang W5 merged). Every number below is a dev cell, scored like-for-like with
`blis score` on both cells files. Each cell shows median |err| in percent: TTFT / ITL / TPOT / output tput for vLLM, and
TTFT / latency / output tput / input tput for SGLang.

**DeepSeek-V4 stream structure** (`engines/vllm/core/lowering/forward_dsv4.go`, vLLM@3b3ffc97). Two side-stream credits had
no basis in the pinned source:

- The sparse indexer's scoring was on aux 1, alongside the compressors. At the pin, `indexer_op` runs after the join, on the
  default stream, ahead of FlashMLA (`_sparse_indexer_and_attn`, `attention.py:699-723`). `execute_in_parallel` has already
  waited on every aux done event (`multi_stream_utils.py:138-139`). The indexer's aux forward returns only q, its scale and
  weights (`attention.py:1069-1130`). At v0.21.0, scoring ran inside that aux forward, so the change is a version difference
  rather than a lowering error for the 1k cells. The lowering follows the pin.
- The routed experts shared a region with the shared expert. Marlin's grid is SMs × blocks_per_sm, and each CTA takes
  max_shared_mem/bps − 1024 of the opt-in maximum (`ops.cu:286-288,328-330,365-369`). It therefore holds every SM's shared
  memory, and no kernel on another stream that uses shared memory can run beside it. The shared expert, launched before the
  gate (`moe_runner.py:984-1003`, `shared_experts.py:142-161`), now overlaps only the router GEMM.

`TestDSV4MarlinAndIndexerScoringOverlapNoSideStream` checks both the structure and the bounds round 3 ≤ new ≤ serial. All 3
of its mutants are killed. The credit at B=1 falls from 3.75 ms to 2.67 ms; the measurement allows about 1.4 ms. I tested
whether one shared HBM explains the rest: a floor making each concurrent region last at least the HBM seconds of all its
lanes, from θ. It never binds on any dev cell, because at TP8 these side-stream GEMMs are latency-bound, not
bandwidth-bound. I removed it. The remaining 1.3 ms has no basis in the pinned stream code (FULL decode graphs capture
`execute_in_parallel`'s streams). It is still open, and it is a Layer 5/6 composition question: concurrent launches in
graph replay are not modelled.

**Humming** (`engines/vllm/kernels/moe/humming.go`, `substrate/kernel/layered/motif/moe/humming.go`). vLLM 0.35.0 pins
humming-kernels 0.1.20 (`requirements/cuda.txt:33`; sdist sha256 40c1fc66…5f838b). The wheel compiles no GEMM (NVRTC JIT),
so it has no L2 facts, and residency is the launch bound (`humming.cuh:32`).

- Layer 4 ports the sm_90 selection for the indexed bf16 × int4-g32 GEMM: `get_overlap_config`, `select_moe_a16`, the
  small-M schedule, `fit_sm90_tile`, the compact config and the smem estimator. It uses expectations in place of the 16
  seeded routing draws.
- Layer 3 prices with the kernel's Scheduler (`scheduler.cuh:99-144`): the stream-K merge at ≤ 1/10 of the grid,
  kMinSliceIters, and stage alignment.
- The port matches an independent Python transcription on all 27 points tested: Kimi TP8 w13 and w2, plus other widths.
  Of 16 mutants, 13 are killed. The 3 that survive change nothing on any shape tested: a third resident CTA never fits in
  227 KiB for these tiles, and the downstream small-M schedule overrides both the wide-tile threshold and the 64-wide
  residency seed.
- `HummingAsMarlin` (ldflag) restores round 3's stand-in, and the round-3 parity tests pin it.

**SGLang Kimi TP8.** SGLang 1.0.0 (c4af57ff, and the measured 291fbfcc / f157ba0e) runs Marlin, not Triton:
`CompressedTensorsWNA16MoE` → `fused_marlin_moe`, JIT `moe_wna16_marlin`, on sm90 with moe_runner_backend auto
(`compressed_tensors.py:1079-1080`; Triton only when the backend is triton or on SM100). Its kernel is plain stream-K
(`marlin_template.h:480-494`), which is algebraically the same partition as vLLM's DP + two-tile stripes. Stripes close
bs16: output tput goes from −9.1% to +3.3%. bs1 and bs8 overshoot slightly (−1.1 → +3.6% and −2.6 → +5.6%).

**Rescore, A9b off vs on** (on = this branch's default):

| source | family | n | base 8494a1a0a, off | base, on | this branch, off | this branch, on |
|---|---|---|---|---|---|---|
| inferencex | deepseek-v4-pro | 21 | 6.4 / 11.2 / 7.4 / 9.2 | 5.5 / 16.3 / 11.6 / 13.0 | 6.4 / 10.4 / 8.0 / 8.5 | 5.6 / 14.4 / 10.6 / 12.3 |
| inferencex | gpt-oss-120b | 40 | 7.5 / 17.0 / 14.6 / 12.6 | 7.2 / 8.3 / 5.9 / 6.2 | 7.5 / 17.0 / 14.6 / 12.6 | 7.2 / 8.3 / 5.9 / 6.2 |
| inferencex | minimax-m2.5 | 6 | 29.4 / 6.8 / 10.8 / 12.2 | same | same | same |
| sglang-weekly | kimi-k2.5 | 3 | 1.8 / 2.3 / 2.6 / 1.7 | 2.6 / 2.9 / 3.6 / 2.7 | 1.8 / 2.3 / 2.6 / 1.7 | 2.6 / 2.9 / 3.6 / 2.7 |
| vllm-ci-perf | kimi-k2.5 | 4 | 20.4 / 0.4 / 8.2 / 2.0 | 24.0 / 12.2 / 0.8 / 11.1 | 45.3 / 19.6 / 18.9 / 36.0 | 45.3 / 19.6 / 18.9 / 36.0 |
| vllm-ci-perf | gpt-oss-120b, gemma-4 | 5, 5 | unchanged | unchanged | unchanged | unchanged |

**What worsens, and at which layer.** The noise floors are F1 0.3–1.2% (IX) and F2 0.3–5.6% (CI).

- **DeepSeek-V4** (ITL 11.2 → 14.4) worsens at Layer 5/6, through the side-stream credit described above. The Marlin waves
  over-price had been cancelling it.
- **Kimi CI** (ITL 0.4 → 19.6, too fast at every cell) worsens at Layer 3/4. With Humming's own schedule, the experts sit at
  the HBM floor: 17.5 ms per step at B=128, against 21.4 ms for the Marlin stand-in with stripes and more with waves. The
  rest of the step is short too: TTFT is already −20% at base, in every variant. Round 3's over-priced stand-in hid a
  shortfall outside the experts role. The roles that change are the experts alone.
- **SGLang Kimi** bs1/bs8 overshoot by about 1 point beyond base after stripes.

**Joint fit, this branch with A9b on.** I ran `r4fit/run_variant.py` with the stripes kernel checkpoint (`a9b_stripes_ckpt.py`:
524 of 525 rows; Humming has no kernel rows). The amendment-5 rules are unchanged. Results:
`r4fit/results/fit-r4-joint-moe-full.json`.

- No terms are kept, so the joint θ is r11a.
- Kernel S2 median is 0.1571; the moe group is 0.1505.
- e2e CV is 0.0859, with LOFO equal to LOVO at r11a.
- Dev mean4 is 0.069 for gpt-oss IX, 0.107 for DSV4, 0.148 for MiniMax and 0.156 for gpt-oss CI.

The scoreable set is larger than in §11: DSV4 has 21 cells, up from 12, because its v0.25.1 cells now replay. So 0.0859 is
not directly comparable to §11's 0.0772.

## 13. DeepSeek-V4 side streams at the pin: every aux launch, and whether it can overlap (exp/r4-dsv4b)

Base: fork/exp/r4-int 0c71141a4 (r4-moe merged). Source: vLLM@3b3ffc97 (`models/deepseek_v4/`), FlashInfer f0f9df2bc.
Dev cells only. No price changes in this section: the analysis finds no code or resource basis for a further credit cut.

**Graph mode.** Uniform decode replays a FULL graph captured with `torch.cuda.graph` (`v1/worker/gpu/cudagraph_utils.py:520-529`),
not under `BreakableCUDAGraphCapture`, which wraps PIECEWISE only (`:619-623`). So `maybe_execute_in_parallel` keeps its aux
stream (`utils/multi_stream_utils.py:46-50` disables it only under a breakable capture), `execute_in_parallel` always forks when
enabled (`:112-139`), and the indexer's short-context return is skipped during capture (`attention.py:1085-1088`).

**Every aux-stream launch in a decode step** (B = padded tokens; order is capture order, which the graph keeps):

| fork | site | aux work (launches) | default work beside it | join | capture order | B=1 credit (C128 / C4) |
|---|---|---|---|---|---|---|
| input GEMMs, B <= 1024 | `attention.py:646-695`, streams `nvidia/model.py:880-884` | C128: compressor `fused_wkv_wgate` (cuBLAS bf16). C4: also indexer `weights_proj`, indexer compressor `fused_wkv_wgate` (cuBLAS, + split-K reduce) | `fused_wqa_wkv`: FlashInfer `scale_1x128` quant + swap-AB fp8 GEMM | `:138-139` before the q/kv norm | aux first (`default_first` unset) | 10.0 / 29.3 us |
| attention_impl, C4 | `attention.py:575-596` | aux0: indexer wq_b (quant + swap-AB GEMM) and q rope/quant; inner fork on aux2 (`:1113-1123`, `:310-315`): indexer compressor (2 Triton); aux1: MLA compressor (2 Triton) | wq_b (quant + GEMM), fused q-norm/RoPE/KV insert | before `_sparse_indexer_and_attn` | aux first; inner fork default (aux0) first | - / 25.4 us |
| attention_impl, C128 | `attention.py:598-606` | MLA compressor (2 Triton) | wq_b, insert | `:59` | default first (`:53-57`) | 6.5 / - |
| shared expert, B <= 256 | `runner/moe_runner.py:988-1003`, `runner/shared_experts.py:130-161`, `torch_utils.py:853-862` | gate_up (quant + GEMM), act_and_mul, down (quant + GEMM) | router GEMM (+ reduce) | before the Marlin launch (§12) | aux first | 8.5 / 8.5 us |

Per step at B=1: 31 C128 x 25.0 + 30 C4 x 63.1 = 2.67 ms, as §12 states. The naive DP-EP prepare/finalize is not async, so
the shared expert stays on the aux stream under DP-EP (`modular_kernel.py:1924-1926`, `runner/shared_experts.py:127-128`).
v0.21.0 (the 12 TP8 cells) has the same three forks (`layers/deepseek_v4_attention.py:404-411,442-489`), with the indexer's
scoring on aux; the stream structure is not what separates the versions.

**Resources.** At decode every aux kernel is a small grid: cuBLAS 8-64 CTAs, Triton 1-64, the swap-AB GEMMs 6-64 working tiles.
The persistent kernels launch `num_sms` CTAs at one per SM (`deep_gemm/fp8_gemm.cuh:250-253`; `__launch_bounds__(...,1)` on `fp8_gemm_kernel_swapAB`,
`deep_gemm/fp8_gemm_impl.cuh:443-445`), but a CTA without a tile exits at its first `get_next_block` (`deep_gemm/scheduler.cuh:149-158`),
so they hold only their working tiles' SMs. Marlin holds every SM's shared memory and stays alone (§12). FlashMLA and the indexer's
DeepGEMM scoring run after the joins, on the default stream. HBM does not bind (§12). The one residency effect is a persistent
GEMM launched behind aux kernels that cover every SM: its working CTAs wait for free SMs, and later launches queue behind its
undispatched grid. `dsv4_streams/residency_sim.py` list-schedules each region on the core's own works (grid, occupancy,
θ-priced time) with those rules:

| B | credit per C128 / C4 layer | residency gives back | per step |
|---|---|---|---|
| 1 | 25.0 / 63.1 us | 0.0 / 2.3 us | 0.07 ms of 2.67 |
| 8 | 25.7 / 64.2 us | 0.0 / 2.2 us | 0.07 ms |
| 64 | 26.5 / 66.9 us | 3.9 / 13.5 us | 0.53 ms |

So residency removes about 0.07 ms at c1, not 1.3 ms. It adds 0.5 ms at c64, which is already +17% slow. It is not encoded,
for two reasons: it rests on round 3's occupancy of 1 for cuBLAS, which is a convention rather than a fact from L2, and it would
move the DSV4 median the wrong way.

**Where the shortfall is not.** Serializing every DeepSeek-V4 side stream (all lanes on the default stream; a bound, not a
model) turns c1 from short to long: TP8 1k c1 ITL goes from -11.5% to +9.9%, 8k c1 from -14.2% to +6.4%, DP8-EP c1 from -14.4%
to +3.4%. The family median goes from 5.6 / 14.4 / 10.6 / 12.3 to 6.7 / 12.6 / 7.9 / 7.5. The c1 shortfall is about half of the
credit, but nothing in the code or the resources withholds half of the credit. The front end is no basis either: NVIDIA's
measured per-node graph overhead is about 0.5 us (against θ's t_launch + c_cta of 3.1 us), and treating even that as serial
across streams removes about 0.27 ms. The "about 1.4 ms allowed" of §11-12 assumes every other role is priced exactly. The
remaining c1 gap (about 1.3 ms, about 21 us per layer, about 7 launch floors) is open. It sits outside the side streams: the
next checks are default-stream launches the lowering may omit and the per-launch floor, both against a decode trace (CI tier,
§8.2).

**Test.** `TestDSV4StepLiesBetweenItsDefaultStreamAndItsSerialSum` (kernelmodel) prices B in {1, 8, 64, 200, 256, 257, 300,
512}. Each step must lie between its default stream alone and its serial sum. Overlap must be strict at B <= 256. Above 256,
the shared expert's lane must price as the default stream to the bit; at or below 256, inlining it must slow the step. All 5
mutants are killed: lane sum, lane minimum, threshold ignored in `forward.Lowerer.lane`, the shared expert's threshold dropped,
and `lane` a no-op. Byte gate and fast-path gate pass. Every family's dev score is unchanged; there is no price change.

## 14. Where the c1 gap sits: DeepSeek-V4-Pro attention measured on H200, kernel by kernel (exp/r4-dsv4b)

Base: fork/exp/r4-int b5306ae16. No price change. Evidence: InferenceX OperatorX run 44435746862 (H200, vLLM v0.33.0,
`attn_deepseek_v4`, CUDA graph; `/api/v1/operatorx/runs/44435746862`, sha256 `2c53c645…`, as TRACE_SURVEY_R4 lists), results
596 (C4, TP8, B=1, ctx 1024; sha256 `cec1adfa…`) and 1751 (C128, same; `6cbdb866…`), plus 601-615 and 1756-1770 (B = 4-256).
Each row times one attention layer, wq_a through the wo_b all-reduce, with a per-kernel timeline
(`dsv4_streams/opx_attn_timeline.py`, `opx_attn_kernels.py`, run with `python -I`). GEMM and MoE rows of run 49657790266
(`8ca76632`) give the projections and the FFN alone.

**Per region at B=1 (us; measured = timeline start to the next region's start; layered = the core at ctx 1500):**

| region | C128 measured | C128 layered | C4 measured | C4 layered |
|---|---|---|---|---|
| input GEMMs (wq_a+wkv ‖ compressor/indexer cuBLAS) | 20.9 | 16.1 | 30.3 | 16.1 |
| q/kv norm | 2.2 | 3.2 | 2.0 | 3.2 |
| wq_b ‖ compressors, insert | 13.2 | 12.4 | 16.1 | 12.4 |
| indexer (logits, top-k) | - | - | 10.7 | 10.9 |
| FlashMLA sparse decode + combine | 19.3 | 8.8 | 19.2 | 13.2 |
| wo_a, wo_b | 18.8 | 23.0 | 19.9 | 23.0 |
| all-reduce | 5.2 | 5.1 | 4.6 | 5.1 |
| **layer attention** | **79.6** | **68.6** | **102.8** | **83.9** |

The FFN is not short: measured 69-77 us at t=1 (Humming experts, `8ca76632`), layered 66.8; t=8 133-150 against 133.7.
The projection GEMMs alone match within about 1 us (n2048 k7168 swap-AB 12.6 us, n8192 k1536 7.7, wo_b 6.9).
So the about 21 us per layer of §13 is two rows:

1. **FlashMLA sparse decode (L3, `csa.FMLADecode`), about 8 us per layer on average.** The kernel takes 16.6 us at B = 1, 4 and 16 (C128),
   21.0 at 64 and 39.0 at 256; C4 16.4, 16.1, 23.8, 35.3 and 66.3. At the pin's scheduling (`get_decoding_sched_meta.cu`, SM90
   `num_sm_parts = 132/(h_q/64)`, fixed overhead 5, `api/sparse_decode.cpp:167-173`, FlashMLA b18ed744) a B=1 CTA does one 64-token
   block, so the kernel costs about 14 us per CTA plus 2.2-2.6 us per block. The motif's grid and block counts match that scheduling
   (grid 3 at C128 B=1), but it prices the CTA at about 2.5 us of body. Large B is right (C4 B=64: layered 36.3, measured 37.1).
   The source (`legacy/sm90/decode/sparse/splitkv_mla.cuh:88-680`) shows no count that gives 14 us: the Q TMA, two dependent gathers
   per block, two WGMMAs and the output TMA store. Not encoded, because there is no code basis yet.
2. **Input-GEMM region concurrency (L6/L3), about 8.5 us per layer.** All four kernels slow down together: the swap-AB GEMM
   12.6 → 22.1 us, the compressor cuBLAS 7.4 → 15.4 and weights_proj 4.2 → 14.3. The aux nvjet on the third stream starts 12 us late.
   The region costs about its standalone serial sum (C4 29 us, measured 28-30), not its longest lane. Its working CTAs (16 + 96 + 96 + 5)
   exceed 132 SMs. In the wq_b region (64 + 64) the two GEMMs slow only 1.35×. HBM does not bind (37.6 MB in 25 us).
   §13's residency simulation (wait, not share) gives 2.3 us. The mechanism (co-resident CTAs sharing an SM, or nvjet's 4×1 cluster
   placement) is not established, so it is not encoded.

**Per-launch floor (θ).** It is not the cause. In the same timelines the small kernels price within about 1 us of the core
(QNormRopeKVInsert 2.6-2.75 us measured, 3.2 layered; quant 1.5-2.0 against 3.1 with launch). The two excesses are kernel- and
region-specific. That is consistent with gpt-oss and Kimi, whose launch counts show no excess.

**Port fidelity, found on the way.** At the pin, `select_deepseek_v4_mxfp4_moe_backend` (`oracle/mxfp4.py:895-972`) takes
`_get_priority_backends()` (`:501-526`) through `prioritize_humming` (`humming/priority.py:11-49`; Humming outranks Marlin on
compute capability 90). On H200 the pin therefore runs DeepSeek-V4's experts on HummingIndexedExperts (grouped_contiguous under EP,
`fused_humming_moe.py:124-138`), as OperatorX shows at `8ca76632`. The lowering says Marlin (`forward_dsv4.go:59-78,199-204`), and
the Humming row refuses MXFP4 (`op/forward/experts/experts.go:157-159`). The dev cells ran v0.21.0/v0.25.1 with Marlin. This needs
Humming's MXFP4 path at L3 (e2m1 dequant, `process_input`) and is left to the MoE owner.

The version caveat: the attention rows are v0.33.0. The kernel names at the pin (kernrec `3b3ffc97`, the DSV4-Flash Hopper row)
are the same: the FlashMLA sm90 sparse decode and combine, swap-AB, nvjet, `fusedDeepseekV4QNormRopeKVRopeQuantInsertKernel`
and `sm90_fp8_paged_mqa_logits`.
