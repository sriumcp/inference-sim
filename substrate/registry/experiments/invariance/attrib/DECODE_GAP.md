# Why the layered core over-predicts decode ITL (gpt-oss, MiniMax-M2.5 TP4)

Experiment-only, dev cells only, θ r11a. No pricing changed; BLIS today untouched (R10).
Scripts: `attrib/decode_gap.py <score.json>` (joins cells with step prices, regressions, counterfactuals) over
`TestDecodeGapReport` (`vllm-engine/core/kernelmodel/decode_gap_report_test.go`, skipped unless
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
candidate ops are the aux-stream lanes of `vllm-engine/core/lowering/forward_dsv4.go:118-123` (compressor and indexer input
GEMMs on aux 1-3 at <= 1024 tokens) and `:174-178` (shared expert on aux 1 at <= 256 tokens), with the per-step stream count at
`:263-278`. That lowering belongs to exp/r4-w4d and is not touched here.

**Kimi-K2.5 CI** moves because its experts run Humming, which is priced through the Marlin motif as a stand-in
(`vllm-engine/kernels/moe/facts.go:23-26`). Marlin's stripes have no code basis for Humming.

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

**DeepSeek-V4 stream structure** (`vllm-engine/core/lowering/forward_dsv4.go`, vLLM@3b3ffc97). Two side-stream credits had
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

**Humming** (`vllm-engine/kernels/moe/humming.go`, `substrate/kernel/layered/motif/moe/humming.go`). vLLM 0.35.0 pins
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

## 14. Kimi-K2.5 vLLM CI after Humming: where the shortfall is (exp/r4-kimi, base r4-int 0c71141a4)

Dev cells only (the 4 `ci-kimi-k2.5-*-tp8-8192x1024-c128`; the InferenceX Kimi cells are held out on vLLM and were not
opened). Median |err| TTFT / ITL / TPOT / tput: today 11.7 / 3.2 / 15.5 / 3.8, layered 45.3 / 19.6 / 18.9 / 36.0. Every
layered metric is too fast.

**The attention backend is like-for-like (lead hypothesis refuted).** The CI server states no `attention_backend`
(perf-eval `workloads/kimi_k2_5_h200.yaml`: `--tensor-parallel-size 8 --mm-encoder-tp-mode data`, parsers only; no server
log is published). On sm90 the pin's dense-MLA priority list puts FLASH_ATTN_MLA first (`_get_backend_priorities`,
`platforms/cuda.py:146-151@3b3ffc97`), and the layered core lowers exactly that (`forward_kimi.go`, FA3 absorbed decode,
tile 64x64 from `hopper/tile_size.h` at vllm-flash-attn 8bfb5666 for hdim 64 / dv 512, `IntraWGOverlap` false). The other
choices also match the pin: Humming WNA16 experts (`oracle/int_wna16.py`), async scheduling on (mp executor,
`config/vllm.py:1864-1891`), AR+norm fused only to 0.5 MiB at TP8, then symmetric memory to 64 MiB, then NCCL
(`kernels/allreduce`). A *stated* `attention_backend: FLASH_ATTN_MLA` is still refused by both cores (#2627), but no dev
cell states it, so that gap moves no score.

**Per-op differential (same batches, `TestKimiRoleDiffReport`; cell documents from `blis score --work-dir`).**

| batch | today | layered | layered roles that differ most from today's classes |
|---|---|---|---|
| decode b128, ctx 8700 | 57.6 ms | 43.4 ms | MLA attention 19.6 vs 28.0; experts 17.5 vs 20.6; today adds 4.1 ms uncovered host |
| prefill 8192 | 401 ms | 245 ms | experts 88 vs 193; all-reduce 88 vs 128; attention 17 vs 28 |
| replayed run: decode / mixed step mean | 45.4 / 416 ms | 36.1 / 260 ms | same KV capacity (958,144 tokens) and preemptions (168) |

Today's core is within 4% of measured throughput. The layered core is short in both regimes: about 20% on memory-bound
decode and about 38% on compute-bound mixed steps. Against the measured median ITL (50.7 ms), the layered decode step is about 10 ms short.

**Not θ: Kimi-specific, and it is Humming.** Layered/measured median ITL: gpt-oss InferenceX 1.05 (40 cells), gpt-oss CI
1.06 (4), DeepSeek-V4 TP8 0.88-1.63; Kimi CI 0.80. A hardware-θ cause would show up on those families too, so the θ
reading in the first draft of this section is withdrawn. Roofline at b128 decode, TP8, per GPU, from the catalog graph:

- experts: about 358 of 384 experts touched at 3.10 MB each (int4 + g32 scales) over 60 layers, 66.5 GB;
- MLA latent KV: 78.2 GB;
- projections, router, shared expert and dense layer 0: 4.2 GB;
- lm_head: 0.3 GB.

That is 149 GB, or 31 ms at peak HBM. Layered prices 1.4x that floor.

Public kernel rows decide the experts role: the performance document of novitalabs/chord (docs/performance.md there), "H200 TP8", raw file sha256
67c05acaa5733a70cb339f1bf162d78c33b37c8aff2c8db42458e43b03894b40
(https://github.com/novitalabs/chord/blob/main/docs/performance.md). Those rows are Kimi K2.5 TP8 shapes, 512x7168 and
7168x256 with 384 experts and top-k 8. They were timed on H200 SXM with `triton.testing.do_bench`, launch included,
against vllm-project/humming@7ec54ed, the v0.1.18 commit. The pin is 0.1.20; the commits in between touch the sm90 MoE
heuristics (#155) and the skipping of padded K (#183). The tile configs the port selects match the table's (96x256x64 for
gate_up). Measured / layered µs per layer (`TestKimiHummingRows`):

| tokens | gate_up | down |
|---|---|---|
| 1024 | 307 / 200 (0.65) | 208 / 125 (0.60) |
| 2048 | 373 / 247 (0.66) | 311 / 157 (0.51) |
| 4096 | 603 / 399 (0.66) | 520 / 243 (0.47) |
| 8192 | 1071 / 727 (0.68) | 956 / 415 (0.43) |
| 16384 | 2064 / 1419 (0.69) | 1842 / 784 (0.43) |

Humming is under-priced 1.5-2.3x at L3/L1, in both the memory-bound and the tensor-bound regime. At the table's rates the
8192-token prefill gains about 53 ms (245 -> about 298 ms). The table has no TP8 row at decode sizes. Two mechanisms were
ruled out:

- L2 reuse: the indexed raster is m-major with n inner (`map_mn_block`, scheduler.cuh:238-251), so concurrent CTAs share
  A rows and expert slices.
- A per-tile chain (index fetch, then stage loads, in the non-WS loop humming.cuh:97-135): it moves no price, because the
  down GEMM's second resident CTA hides it and gate_up is warp-specialized (humming_ws.cuh).

Open: the mechanism, from the 0.1.20 mainloop (dequant on the consumer path, the s2r pipe), or these rows as Humming
kernel rows for the θ fit (owner exp/r4-fit). No FA3-MLA timing at these shapes was found: vLLM's FLASH_ATTN_MLA PR posts
no table, and the FA3 repository publishes no MLA decode table.

**Conformance at the pin, and what the shapes say.** The Chord rows are a valid kernel-row test of the 0.1.20 motif.
The diff from 0.1.18 (sdist sha256 be9ec9c6…7b74) to 0.1.20 (40c1fc66…f838b) touches three things on sm90:

- the short-K indexed MoE path (`sm90_policies.py`), which needs `use_packed_k_layout`, and that requires 8-bit
  activations (`transform.py:483`);
- skipping padded K (`humming.cuh`, `wgmma.cuh`), which needs PadShape.K > 0, and Kimi's K of 7168 and 256 carry none;
- register indices, for UMMA only (`scheduler.cuh`).

#155, between 7ec54ed and 0.1.18, changes `tune/sm100.py` only. The bf16 x int4 sm90 indexed path is therefore unchanged.

The shapes discriminate:

- **gate_up** runs at about 450-466 TFLOPS under both TP8 (N 512) and EP8 (N 4096, K 7168), so N does not matter. The
  layered price is a flat 0.65-0.69 of measured at every size, including 1024 tokens, which is memory-bound (816 MB in
  307 µs is 2.7 TB/s, against the motif's 4.1). That is a rate miss, in HBM and tensor alike, not a per-tile cost.
- **down** reaches 458 TFLOPS at EP8's K 2048 but 252 at TP8's K 256, and its ratio worsens with tokens (0.60 to 0.43).
  So it carries an extra cost per short-K tile: about 3.4 µs per tile per CTA beyond the K-2048 rate, at 8192 tokens.

Ruled out: L2 reuse (m-major raster), and a per-tile chain under occupancy 2 (it moves no price). The serial CUDA-core
dequant is already summed with tensor work (`waves.go`: ILP 1 gives tc + cc).

Marlin does not share the miss. Its motif is fitted against 525 measured vLLM rows (moe group S2 0.15), and gpt-oss on
Marlin scores 1.05. So the cause is in the Humming motif or its Layer 4 inputs, not a generic dequant-in-register cost.

Open, in order:

1. Humming's smem estimate and occupancy against the JIT kernel's real smem. Does down really fit 2 CTAs per SM with its
   epilogue staging?
2. The epilogue: per-tile fp32-to-bf16 conversion and the scattered row store in the non-WS loop.
3. The wgmma RS rate at n = block_m (96).

No pricing change yet, so nothing is rescored.

**Fix: each consumer warpgroup's fragment chain (Layer 3, `motif/moe/humming.go`).** Occupancy is as priced:
`__launch_bounds__(kNumThreads, kNumCtasPerSm)` (humming.cuh:32, humming_ws.cuh:31) caps the registers so that the
selected CTA count fits, and that count is the selector's smem-checked choice. The wheel ships no GEMM cubin (NVRTC JIT),
so no compiled facts exist. For bf16 activations the wgmma is RS: weights are dequantized into registers, and partial
accumulators are promoted only for activations below 16 bits (`final_regs_c_index`, wgmma.cuh:257-261).

Both loops run each 16-wide fragment (kWarpIters = block_k / 16, context.cuh:96) as issue, `wgmma_wait<0>`, then dequant of
the next fragment (humming_ws.cuh:180-216, `MMA::run`). One warpgroup's drain is overlapped only by its CTA's other
consumer warpgroups and by the SM's other CTAs. The motif now prices one consumer warpgroup as the unit:

- its share of the tensor and dequant work;
- one `t_chain` per fragment;
- the epilogue's 4 barrier rounds per tile (pipeline.cuh:66-106; kOutputRows = block_m, storage.cuh:157);
- without warp specialization, the loop-start barrier and 2 dependent trips per tile.

L4 states `HummingWarpSpec`. No new constant; θ is untouched.

Chord rows, measured / layered µs per layer:

| tokens | gate_up | down |
|---|---|---|
| 1024 | 307 / 231 (0.75) | 208 / 126 (0.60) |
| 2048 | 373 / 249 (0.67) | 311 / 200 (0.64) |
| 4096 | 603 / 587 (0.97) | 520 / 386 (0.74) |
| 8192 | 1071 / 1073 (1.00) | 956 / 593 (0.62) |
| 16384 | 2064 / 2098 (1.02) | 1842 / 1135 (0.62) |

Before the fix these ratios were 0.43-0.69. Tests: `TestHummingPricesEachWarpgroupsFragmentChain` and
`TestHummingInstanceStatesWarpSpecialization`, with 8 of 8 mutants killed. The byte gate and the fast-path gate pass.

Rescore, median |err| TTFT / ITL / TPOT / tput:

- Kimi CI: 45.3 / 19.6 / 18.9 / 36.0 -> 38.7 / 19.3 / 14.4 / 28.9 (today's core: 11.7 / 3.2 / 15.5 / 3.8).
- gpt-oss IX and CI, DeepSeek-V4: 0 cells move (they run Marlin, a separate motif).
- SGLang Kimi: unaffected by construction (`fused_marlin_moe`).

Still open:
- down at about 0.62;
- gate_up at 1024-2048 tokens, about 0.7: memory-bound, 4 consumer warpgroups;
- decode: w13 runs the mma.sync 8x128 schedule, and the table has no TP8 decode row to test it;
- Kimi ITL at -19%.

**RESUME (exp/r4-kimi).** Base: r4-int 0c71141a4.

Established:
- The attention backend is like-for-like (FLASH_ATTN_MLA).
- The cause is not θ: the gpt-oss and DeepSeek-V4 ITL ratios are near 1, against Kimi's 0.80.
- The roofline omits no Kimi component.
- The public Humming rows (Chord) show the layered Humming price at 0.43-0.69 of measured.
- The version gap does not matter.
- gate_up is a flat rate miss, and down adds a short-K per-tile cost.
- Marlin conforms to its own rows.
- Tools: `TestKimiRoleDiffReport`, `TestKimiHummingRows`. Sources go in /tmp/kimi/dl-* (the 0.1.18 and 0.1.20 sdists,
  Chord's performance.md); fetch them again by the URLs and sha256s above.

Next, in order:
1. Occupancy from L2 compiled facts: registers, smem per CTA and stages from the humming kernelfacts. Humming is NVRTC
   JIT, so first check whether kernelfacts holds anything for it; if not, take the facts from the JIT source's smem
   layout.
2. The epilogue of the non-WS down kernel.
3. gate_up's effective tensor rate: the RS wgmma at n = block_m, bf16 vs fp16 accumulate, dequant interleaved with MMA
   issue. Use SASS counts if any cubin facts exist.
4. Fix at L3/L4; rescore Kimi, gpt-oss, DeepSeek-V4 and SGLang Kimi; check against Marlin's rows.

**Earlier reading (superseded above).** At decode, MLA attention reads the replicated latent cache (78 GB per b128
step) at about 4.0 TB/s. The FA3 dv=512 path's per-block compute (about 1.6-1.8 µs serial, the QK at N=64 being shared-memory-bound) is below its
per-SM HBM share (about 2.2 µs), so near-floor is what the kernel's structure gives. The motif's ILP credit only overlaps
CUDA-core with tensor work (`waves.go`), never more than one SM's tensor rate. Humming experts at decode are about 78% of peak HBM. At
prefill, Humming w13 is tile 96x256x64 (padding 1.15x) at about 77% of per-SM tensor peak, and w2 (K 256) is SM-bound at
415 µs against a 285 µs HBM floor. Host is hidden legitimately (async on). A uniform 20-38% shortfall across HBM-bound and
tensor-bound roles is not one role's lowering. It looks like the sustained-load rate that θ (fitted on short kernel
rows) does not carry: compare `cw` in RESIDUAL_TRIAGE_R4 (1.4x slower than published clocks predict). That is θ's layer
(exp/r4-hostid), not a lowering fix. Humming has no kernel rows and FA3-MLA has none either. One row of each at these shapes
would decide it. No pricing change here, so no golden moves.

## 15. DeepSeek-V4 decode against measured per-kernel timelines: SM sharing and FlashMLA's split cost (exp/r4-dsv4c, base r4-int 7762be413)

Evidence: OperatorX H200 run 44435746862 (`/api/v1/operatorx/runs/44435746862`, sha256 2c53c645af37d5d3…, as
TRACE_SURVEY_R4 K1). It covers DeepSeek-V4-Pro `layers.1.attn` (C128) and the C4 layer at TP8 and ctx 1024. Results 1751,
1756, 1761, 1765 and 1770 are C128 at B 1-256; results 596-615 are C4. The image is v0.33.0, and its kernel names match the
pin. Read as untrusted data. Two caveats: the harness runs `enforce_eager` (host launch spacing shows in the timeline), and it
flushes L2 before each replay. Layered prices are graph-mode, per layer, from the r3 harness on the lowered plan.

**1. Side streams (Layer 3, composer).** A segment's lanes overlap, but its kernels share the SMs. A segment with more than
one lane now costs at least the sum of its launches' SM holds (`compose.Program.segmentCost`). A hold is a launch's device
time beyond `t_launch` times the share of the SMs its resident CTAs take, min(1, Grid / (Occ x SMs)) (`waves.Price`,
`motif.Priced.SM`). The rule uses θ and the work vector only. Every multi-lane family gets it: DSV4 attention and shared
expert, Nemotron's expert streams, DeepEP or TBO lanes. A single lane is unchanged by construction.

The input-GEMM region does not cost its serial sum. Measured / layered before / after, in µs:

| region | B 1 | B 16 | B 256 |
|---|---|---|---|
| C128 input GEMMs (layered serial 26.1 at B 1) | 18.8 / 16.1 / 16.1 | 19.1 / 16.2 / 16.2 | 30.7 / 21.5 / 21.8 |
| C4 input GEMMs (layered serial 45.3 at B 1) | 28.1 / 16.1 / 16.1 | 29.1 / 16.2 / 16.2 | 53.8 / 21.5 / 32.4 |

- **C128 overlaps** as priced. Its kernels run at 1.0-1.3x their isolated rows (OperatorX `gemm_deepseek_v4`). The 2.7 µs
  left over is the eager gap before the swapAB launch, plus per-kernel price.
- **C4 at B <= 16 is a residency limit, not an SM-time limit.** Its SM holds add up to only 9 µs. The cuBLAS kernels hold an
  SM each: 168 registers x 384 threads fills the register file. The measured grids exceed the layered ones (4x24 = 96 CTAs
  against 64), so the region's CTAs exceed 132. The first-in-first-out (FIFO) CTA dispatcher then serializes the region.
  At B 16, the second compressor waits for SMs and the quantizer queues behind it, and the region costs 29 µs. That needs
  L4 cuBLAS tile fidelity and a residency list schedule (§13's `residency_sim.py` on corrected grids). It is open.
- **C4 at B >= 64** is where the SM-time bound binds, and it closes a third of the gap at B 256.

**2. FlashMLA sparse decode (Layer 3, `motif/csa` `FMLADecode`).** At the pin (FlashMLA b18ed744; `csrc/api/sparse_decode.cpp`
sha256 4586e4b1…, `get_decoding_sched_meta.cu` 3f148618…), the SM90 kernel is persistent over num_sm_parts = SMs / head
blocks. Its tile scheduler charges `fixed_overhead_num_blocks = 5` blocks of work to every split (`Decode_Sm90_Impl::get_meta`,
:167-173). That charge stands for the split's prologue, the scheduler-metadata and Q loads, the per-request length and index
loads, and the output and LSE store with its `tma_store_wait`.

The old motif spread blocks over CTAs as independent units and charged no split cost. The motif now runs the scheduler's
greedy partition (`fmlaPartition`). The kernel lasts as its most loaded partition, (blocks + 5 x splits) block works, each
priced as a block. The combine reads splits only for requests that were split; unsplit requests' CTAs return after reading
the split count (combine.cu:64-69). Measured / layered before / after, in µs (decode kernel + combine; the per-step planner
is excluded):

| | B 1 | B 4 | B 16 | B 64 | B 256 |
|---|---|---|---|---|---|
| C128 | 19.1 / 8.8 / 16.3 | 19.1 / 8.8 / 16.3 | 19.4 / 9.7 / 17.2 | 21.0 / 17.7 / 18.5 | 40.0 / 28.9 / 32.6 |
| C4 | 19.0 / 9.5 / 17.0 | 19.1 / 9.5 / 17.0 | 26.4 / 11.2 / 18.7 | 35.9 / 26.6 / 23.1 | 67.7 / 44.1 / 42.4 |

The measured decode kernel is flat at B 1-16 (one block per partition, 16.2-17.0 µs), and the motif is now flat there too.
At B 64 the old motif's combine read 25 MB of splits that the kernel never writes: no request is split there. Dropping those reads moves C4 B 64 away from measured (26.6 to 23.1 against 35.9), because they had been covering part of the per-block shortfall below.

Large C4 batches remain short, at about 1.6 µs per block priced against about 3.9 measured. The per-block rate is open: the
DSV4 extra-cache gather and the dequant on the producer warpgroup.

**Whole attention layer, measured / layered before / after, in µs:**

| | B 1 | B 256 |
|---|---|---|
| C128 | 79.6 / 68.6 / 76.2 | 173.5 / 140.1 / 144.1 |
| C4 | 102.8 / 83.6 / 91.1 | 232.4 / 183.1 / 199.3 |

**Rescore** (median |err| TTFT / ITL / TPOT / tput, dev cells, Kimi IX held out):

| family | before | after |
|---|---|---|
| IX deepseek-v4-pro (21 cells) | 5.6 / 14.4 / 10.6 / 12.3 | 5.6 / 12.5 / 9.8 / 11.1 |
| IX gpt-oss-120b (40), minimax-m2.5 (6); CI gemma-4, gpt-oss, kimi-k2.5 | — | unchanged to the printed digit |

DSV4 c1 ITL goes from -11.5 to -7.8 (TP8 1k) and from -14.2 to -10.6 (TP8 8k). Three DSV4 cells move up by 1-5 points: TP8 1k
c4 (+2.1 to +5.7), 8k c16 (+2.6 to +3.7), and DP8-EP 8k c16 TPOT (+12.0 to +17.0). Each now prices FlashMLA's measured split
cost. The family median improves.

**Tests** (all mutation-checked: 11 of 11 mutants killed):
- `TestOverlappingLanesCostAtLeastTheirSMHolds`, plus the SM bound in the composer's reference rule and in the Sums law;
- `TestSMHoldIsTheResidentShareOfTheDeviceTime`;
- `TestFlashMLAPartitionIsTheTileSchedulers`;
- `TestFlashMLADecodeChargesEverySplitsFixedWork`;
- `TestDSV4SideStreamKernelsShareTheSMs`: a copied aux GEMM hides at B 1 and costs as much as inline at B 256.

`TestLayeredDSV4StepMatchesTheRound3Recipe` is restated with these departures:
- graph decodes are within 5% of round 3, and above it at B <= 16, because round 3 omitted the split work;
- device-bound eager steps are within 2.5%: the SM bound adds 2% to the 8192-token prefill;
- host-bound eager steps are unchanged, within 1.5%.

R10 holds: today's core is untouched.

## 16. cuBLAS at small M: the recorded nvjet choice, and why the argmin at θ misses it (exp/r4-cublas, base r4-int a2ba0807c)

**Evidence.** Every OperatorX H200 `gemm` row with bf16 operands and output, vLLM backend, replayed
in a CUDA graph, whose kernels are cuBLAS's alone: 1264 shapes at M <= 64 and 2282 above, from 11
artifacts (images vLLM 8ca76632, the pin's cuBLAS, and the 39983a5e and minimax-m31-flash nightlies,
which record the same nvjet kernel on 6808 of 6812 shared shapes; the 4 differ only in an
all-reduce kernel). `substrate/registry/scripts/derive_nvjet_small_m.py` derives, per shape, the
nvjet name, its CTA count (the product of the recorded grid), whether `splitKreduce` ran, and the
median gpu time (`dispatch/cublas/testdata/nvjet_small_m.json.gz`, artifact sha256s inside).
Read as untrusted data. The harness zeroes a 512 MB buffer before each replay (`zero_`,
`operatorx/runners/common/profiling.py`), so the timed kernel also writes back dirty L2 lines: for
weights below about 60 MB, the achieved bandwidth is 3.2-3.4 TB/s; above 200 MB, it is 4.3. Absolute
times at mid sizes are therefore biased slow. CTA counts and kernel names are not affected.

**What cuBLAS runs at M <= 64.** Its nvjet kernels have a token tile of M rounded up to 8. The
weight tile is 64 to 512, from the pinned candidate set. Each CTA takes a whole SM (168 registers x
384 threads). Clusters along the weights hold up to 4 CTAs. The kernel splits K as far as the SMs
hold the split tiles while each split keeps more than 20 k-blocks: the smallest recorded split
keeps 21.3 k-blocks, and no recorded split keeps 20.0 or fewer. When the tiles exceed the SMs, the
kernel is persistent (grid 132).

**Why the argmin at θ picks fewer CTAs.** A small-M GEMM streams its weights. At θ, the HBM cap
`min(hbm·eta_hbm, active·bw_sm)` is already reached at 6 active SMs, because bw_sm is 0.79 TB/s per
SM, which COEFFICIENTS.md calls physically impossible (P7, open). The waves form is therefore flat in
the CTA count, and a split adds only its reduction launch. The argmin never splits a memory-bound
GEMM and runs ceil(N/64) tiles, for example 64 CTAs for 4096x2880, where cuBLAS runs 128. The
measured achieved bandwidth rises with the CTA count: about 78 GB/s per CTA at 32 CTAs and 65 at 48.
That is the per-SM cap cuBLAS fills the SMs against. θ does not hold it. So the candidate set was
also incomplete (no token tile of 8, no split above 4, no persistent or cluster grid), but the
cause of the choice is the cost model at θ. cuBLAS's heuristic is not the argmin at θ there.

**Fix (Layer 4 plus the GEMM motif's grid).** At M <= 64, `cublas.Choose` runs that heuristic.
The tiles and stages are exactly the candidate set's sm_90 tst TNT configurations with a token tile
of 8 to 64 (`TestNvjetTilesAreInTheCandidateSet`). The rule reads the step's SMs. Above M 64, the
round-3 argmin is unchanged. The motif's grid now rounds the N tiles up to whole clusters, and a
persistent grid is capped at the SMs. Work units are unpadded, so prices move only through the
split and the tile. No constant is a time, and θ is untouched. `cublas.NvjetSmallM` (build switch
`nvjetBuild=0`) gives round 3's rule back, and the round-3 parity tests set it.

| M <= 64, 1264 shapes | grid = recorded CTAs | split-K reduce agrees | median abs log(price / measured) |
|---|---|---|---|
| M <= 16 (742): round-3 argmin -> rule | 13% -> 77% | 73% -> 92% | 0.166 -> 0.120 |
| M 17-64 (522): round-3 argmin -> rule | 7% -> 45% | 79% -> 96% | 0.154 -> 0.125 |

The rule's misses:

- At M > 32, cuBLAS sometimes splits the tokens over a 2- or 4-CTA cluster instead of K.
- Cluster-4 grids stop at 96-108 CTAs where the rule reaches 128. For example, DeepSeek-V4's C4
  compressor, 2048x7168, runs 96 CTAs and the rule gives 128. A cap there would be a fitted
  constant without a source, so the rule has none.

Per family, on that family's own small-M shapes (median abs log error, before -> after):

- DeepSeek-V4-Pro: 0.159 -> 0.091.
- MiniMax-M2.5: 0.224 -> 0.158.
- Kimi-K2.5: 0.172 -> 0.172.
- gpt-oss-120b: 0.098 -> 0.153.

gpt-oss worsens because θ prices the `splitKreduce` launch that cuBLAS really runs at its launch
floor. That is 3.3-3.6 µs (t_launch + c_cta), against 1.6-2.0 µs measured. For o_proj plus router at
TP 1, the sum goes from -10% to +5% of measured; at TP 8, from +7% to +14%. That floor is θ's layer
(t_launch fitted with the kernel floor of large kernels), not the dispatch.

**Large M (asked by the coordinator; rule unchanged there).** Over 1066 unsplit shapes at M > 2048,
the round-3 argmin's tile prices at 0.967 of the measured kernel (geomean; median abs log 0.053).
cuBLAS's own recorded tile, priced at θ by the same motif, gives 1.015 (0.058). The argmin takes
the cheapest candidate at θ, so it carries a 3-5% optimism at large M. cuBLAS's large-M tiles are
192x192, 256x128 and 320x128 with coopA/coopB, 2-CTA clusters and persistent grids, and the M > 2048
rows show no simple rule. This explains only part of the 10-20% SGLang Kimi and Nemotron prefill
TTFT shortfall.

**Rescore** (every dev cell of both cells files, layered core, median abs err TTFT / ITL / TPOT /
tput):

| source | family | n | before | after |
|---|---|---|---|---|
| inferencex | deepseek-v4-pro | 21 | 5.6 / 12.5 / 9.8 / 11.1 | 5.6 / 12.5 / 10.1 / 11.4 |
| inferencex | gpt-oss-120b | 43 | 7.3 / 8.6 / 6.6 / 6.6 | 6.6 / 10.1 / 7.1 / 6.7 |
| inferencex | minimax-m2.5 | 18 | 22.0 / 11.6 / 14.3 / 13.9 | unchanged |
| vllm-ci-perf | gemma-4, gpt-oss, kimi-k2.5, minimax-m2.5, qwen3.5 | 19 | | unchanged (medians equal to 0.1) |

**What worsens, and why.**

- **gpt-oss IX ITL (+1.5 points, above the 0.3% F1 floor).** Every cell moves +1.5 to +2 points.
  The cause is the two `splitKreduce` launches cuBLAS adds per layer (o_proj and router), priced at
  θ's launch floor. The family is already over-priced at ITL by Marlin (RESIDUAL_TRIAGE §0.6).
- **DeepSeek-V4 TPOT and tput (+0.3 points).** This is one cell, tp1dp8ep 1024 c16, where ITL goes
  from -13.1% to -25.0%. Its decode step prices are unchanged to 0.1% (`TestKimiRoleDiffReport` on
  its documents, b1: 19807 -> 19805 µs; b32: +0.1%). The move is the DP8 run's dynamics reacting to
  µs-level price changes, not a price shift.
- **DeepSeek-V4 C4 at B <= 16 (§15) stays open.** The region's grids are now near the recorded ones:
  weights_proj 5, index compressor 40, compressor 128 against 96. Its cost is still the lane maximum,
  because the FIFO residency serialisation is a composer schedule, not a GEMM choice.
- **MiniMax TP4 c <= 4 (RESIDUAL_TRIAGE §0.6).** With the t_frame 0.05 µs overlay, the GPU floor is
  identical to the 0.1%: -19.2 / -11.3 / -21.9 / -10.9%. Its small-M device under-price is not cuBLAS
  dispatch.

Tests: `TestNvjetTilesAreInTheCandidateSet`, `TestNvjetSmallMLaws` (20000 random shapes on 78, 114 and
132 SMs), `TestNvjetRuleReproducesTheRecordedLaunches` (floors and strict gain over the argmin),
`TestChooseRoutesSmallMToTheNvjetRule` and `TestCublasGridRoundsToClustersAndCapsPersistentGrids`.
16 of 16 mutants are killed. Byte gate, fast path, allmotifs and the §2.9 laws pass. The 4
`internal/layeredfast` failures are on the base as well: the Qwen3.5 families are not held, and
DeepSeek-V4 is refused on Humming. R10 holds: today's core is untouched.

## 17. bw_sm and the launch floor made physical: PREREG3 amendment 9 (exp/r4-theta, base r4-cublas 84a69d501 + r4-int)

**Cause, on the r11a kernel rows** (`r4fit/theta_a9.py diagnose`; the amendment gives the details).

- **bw_sm is an unidentified cap, not a confound.** At 0.79 TB/s it binds on 19 of 34,964 rows. Holding it
  at the L1 port (253 GB/s) costs 0.02% of the loss and moves no other term. One lowering gap pulls it up:
  FA4 attention, whose rows have fewer active CTAs than they stream with.
- **t_launch + c_cta = 3.12 µs is a family compromise.**
  - The loss gradient splits exactly between rep_k = 1 graph rows and rep_k ≥ 4 rows.
  - Tiny kernels at rep_k 5-10 run in 1.3-1.7 µs.
  - Module rows need about 3 µs per launch, because 81% of the lowered launches carry dep = 0. Their serial
    latency path is unlowered.
  - The eager rows alone fit an 8 µs floor.
  - A per-replay GPU cost and a separate per-wave cost for simple kernels were tested. Neither lowers the floor.

**Refit** (kernel rows only, r11a sample and procedure, amendment-9 bands as hard bounds):

| term | r11a | A9 |
|---|---|---|
| bw_sm | 789 GB/s | 253 GB/s (bound) |
| t_launch | 2.15 µs | 1.50 µs (bound) |
| c_cta | 0.97 µs | 1.20 µs (bound) |
| lat | 0.196 µs | 0.213 µs |
| link_alpha | 0.33 µs | 0.43 µs |
| p | 6.55 | 5.39 |
| eps_cc | 0.79 | 0.89 |
| sfu_rate | 1.92e12/s | 2.17e12/s |
| eps_bf16 | 0.906 | 0.872 |
| comm_bw_sm | 306 GB/s | 336 GB/s |

Every other term moves by less than 0.03 in log. The one-wave floor is 3.12 -> 2.70 µs.

**Kernel S2** (K1, pooled): 0.1571 -> 0.1544, and S1 0.1548 -> 0.1518, so rule 5.3(b) holds. Per group:
- worse: attention +0.027, linear +0.019;
- better: comm_misc -0.022, gemm -0.020.

K3 now fails: three terms sit at their band edges. That marks the structure gaps above.

**e2e** (51 like-for-like dev cells; round-4 held-out models excluded; layered core; median |err| for
TTFT / ITL / TPOT / tput, in %):

| source | family | r11a | A9 |
|---|---|---|---|
| inferencex | gpt-oss-120b | 6.3 / 8.8 / 6.6 / 6.3 | 6.9 / 9.8 / 7.9 / 7.7 |
| inferencex | minimax-m2.5 | 22.0 / 6.8 / 7.9 / 8.7 | 22.7 / 10.0 / 11.0 / 12.7 |
| vllm-ci-perf | gpt-oss-120b | 47.6 / 6.1 / 5.1 / 3.5 | 47.5 / 4.3 / 3.1 / 1.7 |

The four-metric mean goes from 7.33 to 8.53 (+1.2 points).
- gpt-oss InferenceX ITL bias is removed: the signed median goes from +6.7% to -0.1%. Its spread widens.
- MiniMax TP4's existing small-M under-price (RESIDUAL_TRIAGE §0.6) deepens: ITL goes from -6.8% to -10.0%.
- The rest of the dev cells (DeepSeek-V4, MiniMax-M3, Kimi and the SGLang rows) were not like-for-like or
  had no measured rows in this scoring set, so they are not scored here.

**Layer 4** (`TestArgminAtOverlayTheta`, 1264 shapes):

| band | measure | rule | argmin at r11a | argmin at A9 |
|---|---|---|---|---|
| M ≤ 16 | grid / split / err | 77% / 92% / 0.123 | 13% / 73% / 0.166 | 13% / 73% / 0.146 |
| M 17-64 | grid / split / err | 45% / 96% / 0.098 | 7% / 79% / 0.154 | 7% / 81% / 0.109 |

The argmin still does not reproduce cuBLAS, so the rule stays (amendment 9 rule 4).
- At 253 GB/s the HBM cap is still reached at 17 CTAs.
- cuBLAS fills the SMs because nvjet's achieved rate is 65-78 GB/s per CTA (§16), but the kernel rows refuse a
  chip-wide bw_sm that low: the loss rises by +2,541 at 80 GB/s.
- Per-SM bandwidth is a property of each kernel: bytes in flight per SM divided by lat (COEFFICIENTS P7).
  Principled split-K selection needs that field in the GEMM motif (L3), not a smaller θ.
- The splitKreduce launch now prices at about 2.7 µs, against 1.6 measured. The rest of the gap is the
  dep = 0 lowering gap, not θ.

## 18. The serial latency path and bytes in flight in Layer 3 (exp/r4-mlp, base r4-int 58c8a940c + r4-theta 4dd349fe4)

**Change (L3, shared; off by default).** `motif.SerialPath` turns on two lowerings. Select it with the build flag
`-ldflags "-X github.com/inference-sim/inference-sim/substrate/kernel/layered/motif.serialBuild=1"`. Off, every
price is unchanged to the bit (R10).

- **`Work.InFlight`.** This is a new work-vector term (amendment 8): the bytes one resident CTA keeps in flight.
  The waves form caps the HBM rate at `min(grid, occ·SMs) · InFlight / lat` (Little's law; COEFFICIENTS P7).
- **`motifs.Pipelined`.** A TMA main loop keeps `Stages` stages of its A tile and its share of the B tile in flight.
  Its first MMA waits on the first stage, so it states `Dep = 1`. It is used by the cuBLAS, DeepGEMM, FlashInfer
  and CUTLASS fp8, and bf16x3 router GEMMs.
- **Dependent round trips.** These motifs stated `Dep = 0` although their code waits on loads. They now state 1:
  streaming kernels, copies, the MLA elementwise kernel and the split-K reductions. The norms and the fp32 router
  end in a CTA-wide sum, so they also state `UChain = motifs.ReduceRounds` (2 shared-memory rounds).

**Layer 4 at A9** (1264 recorded shapes, M ≤ 16 / M 17-64; grid = recorded CTAs, split agreement, median abs log
error):

| rule | serial off | serial on |
|---|---|---|
| nvjet rule | 77% / 92% / 0.123; 45% / 96% / 0.098 | 77% / 92% / 0.115; 45% / 96% / 0.106 |
| round-3 argmin | 13% / 73% / 0.146; 7% / 81% / 0.109 | unchanged within 1 point |
| argmin over the whole nvjet space (`TestArgminOverNvjetSpaceAtOverlayTheta`) | 28% / 70% / 0.167; 18% / 84% / 0.088 | 28% / 69% / 0.129; 18% / 82% / 0.096 |

Bytes in flight do not move the argmin. nvjet's stages hold 144-208 KB per CTA, and at θ's lat (0.213 µs) that
is 0.7-1.0 TB/s per CTA. That is above bw_sm (253 GB/s), so the cap never binds. A per-CTA cap is also not
identified in the recorded times: a fit of `a + bytes / min(H, CTAs·b)` ties for every b ≥ 160 GB/s. **The rule
stays.**

A per-k-block serial step makes the split decision agree (91% / 98%), but it breaks the kernel prices. That step
is `UChain = nk` at θ's t_chain, the form the fp8 blockwise motif already uses. With it, the rule's priced error
rises to 0.188 / 0.175, and the 619 split rows with 17-32 k-blocks per CTA are over-priced by +0.25 in log.
The recorded rows fit about 0.03 µs per k-block, not t_chain's 0.13. So the step is not adopted.

**e2e** (the 51 like-for-like dev cells of §17, with `--server-logs`; median abs error in % for TTFT / ITL /
TPOT / tput; mean4 is the mean of the four):

| variant | gpt-oss IX | MiniMax IX | gpt-oss CI | mean4 |
|---|---|---|---|---|
| r11a | 6.3 / 8.8 / 6.6 / 6.3 | 22.0 / 6.8 / 7.9 / 8.7 | 47.6 / 6.1 / 5.1 / 3.5 | 7.33 |
| A9 | 6.9 / 9.8 / 7.9 / 7.7 | 22.7 / 10.0 / 11.0 / 12.7 | 47.5 / 4.3 / 3.1 / 1.7 | 8.53 |
| A9 + serial path | 7.1 / 9.4 / 7.7 / 7.8 | 22.9 / 9.5 / 10.8 / 12.2 | 47.1 / 4.6 / 3.4 / 2.0 | 8.31 |
| A9 + serial path + k-block chain (not adopted) | 6.8 / 7.2 / 6.2 / 6.5 | unchanged | 46.9 / 6.6 / 5.5 / 3.8 | 7.51 |
| r11a + serial path | | | | 7.54 |

- **e2e does not recover.** The serial path's dependent round trips are 0.2-0.5 µs per launch. That is too
  little to stand in for the 0.4 µs the A9 floor removed from every launch, and the source states no larger
  path.
- MiniMax TP4's ITL under-price stays at -9.5%. It is not a missing serial path.

**Recommendation: do not make a9-physical the default layered θ.** The serial path stays off until θ is refit
with it. That refit needs the same lowering in the round-3 kernel-row evaluator (`breadth/launch.py`).

Tests:
- `TestInFlightIsLittlesLawOnTheHBMRate`: the cap is inert when it does not bind, monotone, limited to resident
  CTAs, and exactly `HBM·lat/(R·InFlight)`.
- `TestCublasSerialPathAndBytesInFlight`.
- `TestSerialPathPricesEachKernelsDependentRoundTrips`: 11 motifs, off equals round 3, only Dep, UChain and
  InFlight move, and no price falls.

19 of 19 mutants are killed. The byte gate, the fast path, layeredfast and every package under `substrate/kernel/layered` pass.

## 19. MiniMax TP4 small batch: the per-step kernel and host inventory against the pin (exp/r4-minimax, base r4-int cc541e898 + r4-mlp 8c5125c71)

**θ.** Every score here is at the layered core's default θ of record, with no overlay. That θ is `h200-r11a`
(the set h200-r11a, since replaced, sha256 ede85c93fa61b6591e1273cf5f24df648eb3ad978d8954ebebacdd69e1b8e502),
the only layered set in the registry. It has no `t_frame`, so Python frames are priced at `t_pyop`.

**The premise was an overlay artifact.** The MiniMax TP4 "12-26% under-pricing at c ≤ 4" was measured with a
`t_frame` = 0.05 µs overlay, a conclusion that was withdrawn. At r11a these cells are heavily over-priced: ITL
is +68 to +84% before this branch and +63 to +79% after.

**Kernel inventory (no missing GPU work).** The step at b=2 has 1129 launches, 19-20 per layer:

- per-token-group quant plus CUTLASS blockwise GEMM, for each of qkv and o;
- the Lamport q/k norm;
- rotary and the KV write;
- attention;
- two trtllm AR+add-RMSNorm;
- `fp32_router_gemm`;
- the Triton MoE, on the default 16x64x128 config: the H200 file has no E=256 N=384 entry.

Checked launch by launch against vLLM 3b3ffc97, three lowering errors were fixed:

1. On SM90, FLASHINFER with an fp8 cache decodes on XQA (`flashinfer.py:1197-1248,3178-3240`;
   FlashInfer 0.7.6.post1 `mha_sm90`), not FA3 over a bf16 cache, and the KV write stores fp8.
2. Naive block assignment runs a one-element `torch.full` in place of `moe_align_block_size`
   (`fused_moe.py:1798-1808`).
3. With DeepGEMM's E8M0 scales off, TritonExperts runs the fused `silu_and_mul_per_block_quant`
   (`triton_moe.py:661-673`).

For fix 1:

- `motifs.KernelXQA` ports round 3's `lower_trtllm` xqa branch.
- `vllm-engine/kernels/xqa` is the launcher's `nbSubSeqPerSeq` (`mha_sm90.cu:2960-2972`), capped by the
  block-table tiles carried in the library options.
- Prefill rows of the same call run FlashInfer's SM90 fp8 prefill, which is not ported. They are priced on
  FA4's native-fp8 motif as a stated stand-in, and the prefill step moves by under 1%.

**Version.** The cells were measured on v0.21.0 and v0.22.0. There, `supports_trtllm_attention` is SM100-only
(`vllm/utils/flashinfer.py:335-347@v0.22.0`), so those runs decoded with FlashInfer's native tensor-core decode
(`flashinfer.py:800-810@v0.22.0`). The lowering follows the pin, XQA. The only MiniMax-M2.5 cell measured at
the pin (`r4-ci-minimax-m2.5-tp4ep-8192x1024-c128`) uses the default backend, FA3, with expert-parallel CUTLASS
experts. None of the fixes reaches it, so no pin data validates XQA.

**Where the +70% is (b = 1-4, 1500 keys, the v0.22 1k cell doc).** The step is host-bound. The composer takes,
per stage, the maximum over resources:

| b | host (ms) | SM (ms) | HBM (ms) | step (ms) | measured ITL (ms) |
|---|---|---|---|---|---|
| 1 | 14.07 | 3.09 | 1.73 | 14.00 | - |
| 2 | 14.15 | 3.10 | 1.96 | 14.06 | 7.90 (c2) |
| 4 | 14.30 | 2.67 | 3.67 | 14.17 | 8.31 (c4) |

The device sum over launches is 5.5 / 5.8 / 7.1 ms. The host, per step, from the L6 counts times r11a:

| host term | count | price at r11a | total (ms) |
|---|---|---|---|
| Python frames | 2802 | `t_pyop` 2.957 µs | 8.28 |
| framework ops and views | 1491-1569 | `t_pyop` 2.957 µs | 4.4-4.6 |
| eager launches (attention, KV write, sampler, inputs) | 132 | `t_host` 6.81 µs | 0.90 |
| graph replays | 125 | driver 3.86 µs | 0.48 |

The 2802 frames are 125 pieces x 12 frames of piece glue, plus 62 layers x 21 frames for the eager attention
pair. These counts match the pin (`attrib/host_counts_l6.json`: `piecewise.piece_glue`, `attn.kv_cache_update`).

So the excess, about 6 ms of a 14 ms step against measured 7.9-8.7 ms, is the price per Python frame. r11a
prices a frame as an aten dispatch, because kernel rows cannot separate the two; `host_counts_l6.json`
`a2_verdict` and `t_frame_identifiability` say the same. It is not a count error and not a kernel. θ is not
changed here. `t_frame` needs the CPU microbenchmark, or the PIECEWISE-vs-FULL step pairs, that
`t_frame_identifiability` names.

Kernel prices against the public H200 rows (`aisim-src` h200_sxm), per step:

- **MoE.** Layered is 42.4 / 45.9 / 52.7 µs per layer against measured 26.6 / 39.2 / 56.1 at b = 1/2/4. That
  is +0.98 / +0.42 / -0.21 ms per step.
- **Blockwise linears.** About +0.16 ms.
- **AR+norm.** About +0.09 ms.

None of this is on the critical path at b ≤ 4, because the host bounds the step.

One L6 count is known to be low. The FlashInfer XQA forward runs more Python than the FA pair the lowering
uses (`attn.forward_flashinfer_xqa`: about 30-35 bindings and 25-28 frames, against the FA forward's 12-16 and
17-20). That count is estimated, not counted, so it is report-only. Correcting it would raise the host further.
All counts are pin counts; v0.21/v0.22's piece glue and attention Python are not traced.

**e2e at r11a.** Only the 12 MiniMax TP4 cells move, of the 168 in both cells files (layered core). Their
errors are ungated, because the cells are not like-for-like for `fuse_minimax_qk_norm`. TTFT and ITL error in
%, before -> after:

| cell | TTFT | ITL |
|---|---|---|
| v0.21 8k c4 | -17.7 -> -16.8 | +68.2 -> +63.4 |
| v0.21 8k c8 | -19.4 -> -18.6 | +43.6 -> +39.5 |
| v0.21 8k c16 | -14.2 -> -13.8 | +23.9 -> +20.5 |
| v0.21 8k c256 | -14.2 -> -19.9 | +5.5 -> -23.5 |
| v0.22 1k c2 | +42.3 -> +39.1 | +83.9 -> +78.5 |
| v0.22 1k c4 | +42.2 -> +39.5 | +76.2 -> +71.1 |
| v0.22 1k c64 | +52.1 -> +75.8 | +8.9 -> +3.3 |
| v0.22 1k c256 | +43.3 -> +41.4 | -4.3 -> -11.6 |
| v0.22 8k c1 | -30.7 -> -29.3 | +16.8 -> +13.4 |
| v0.22 8k c2 | -19.7 -> -17.9 | +77.7 -> +72.6 |
| v0.22 8k c64 | -8.7 -> -9.9 | +28.0 -> +8.2 |
| v0.22 8k c128 | -23.4 -> -18.8 | +11.5 -> -10.8 |

The fp8 cache halves the KV bytes, which matters where the device bounds the step (c ≥ 64).

Tests:
- `TestXQASplitsConserveTheTiles`, `TestXQAReadsOneBytePerCachedElement`, `TestXQARefusesWhatMhaSm90DoesNotRun`.
- `TestSubSeqsIsTheLaunchersExpression` (differential against the C++).
- `TestRuleSplitsTheDecodeAndHandsPrefillToTheStandIn`.
- `TestMiniMaxAttentionRunsXQAWhereFlashInferSelectsIt`, `TestTritonActQuantFollowsDeepGEMME8M0`.
- `TestMiniMaxFlashInferDecodesOnXQA`.
- `TestNaiveBlockAssignmentFillsInPlaceOfTheAlignment`, `TestTheFusedActivationQuantReplacesTwoLaunches`.

13 of 13 mutants are killed.

The round-3 Triton parity now excludes the fill launch. The MiniMax experts-role parity bar is 0.07 (it was
0.05). That bar bounds the layered experts role's graph-mode device time against round 3's per-op price.
Round 3 never priced the pin's `torch.full`, about 3.1 µs on a 45-60 µs role, +5.4% at worst.

### 19.1 Exact host counts at the pin (fe61162fd), at θ r11a

The host counts were re-read line by line at vLLM 3b3ffc97, FlashInfer 0.7.6.post1, torch 2.14.0 and CPython 3.14.
Every frame and binding is cited in `host_counts_l6.json`, in `piecewise.pieces`, `piecewise.piece_glue` and
`attn.forward_flashinfer_xqa`. Three counts change:

| count | before (round 3's recipe) | at the pin |
|---|---|---|
| pieces per step | 2·NL + 1 = 125 | NL + 1 = 63: `split_graph` keeps the KV update and the attention in one split group (backends.py:562-573) |
| glue per piece | 1 op + 12 frames | 1 op + 10 frames: the stitching graph is codegen'd (codegen.py), so there is no `nn.Module` lookup |
| eager attention per layer, FlashInfer XQA | the FA pair, 20 + 0 + 21 | 3 ops + 60 views + 61 frames |

The XQA count is larger mainly through Python wrappers:
- FlashInfer's `@flashinfer_api` returns a 5-frame auto-dump wrapper even at log level 0, and it does so twice.
- Each Enum `.name` or `.value` read costs 2 frames.
- `is_strictly_contiguous` is called 4 times.
- The 18 metadata reads in `xqa()`.

A one-request decode adds 2 views; this is not modelled, since `EagerAttention` is plan-wide.

The table below re-scores the MiniMax TP4 cells (ungated) at r11a. ITL is the log-free percentage residual.

| cell | ITL at e690627e0 | ITL at fe61162fd |
|---|---|---|
| v0.22 1k c2 | +78.5 | +233.3 |
| v0.22 1k c4 | +71.1 | +218.2 |
| v0.22 8k c2 | +72.6 | +222.1 |
| v0.21 8k c4 | +63.4 | +203.8 |
| v0.22 8k c1 | +13.4 | +112.1 |

The decode step now carries 63·11 + 62·124 ≈ 8,380 host units. All 8,380 have to fit under the measured 7.9–8.7 ms, which means a mean
price of about 0.8 µs per unit, against t_pyop = 2.96 µs. Exact counts therefore make the price residual (frames and views
priced as dispatches) about 3× larger; they do not close it.

Effect on other families:
- DeepSeek-V4: moves by at most 3.7 points (mostly TTFT, −1.1). Its triage must be re-run on this commit.
- gpt-oss CI TTFT: about +2.5 points.
- bytegate goldens: unchanged.

Tests:
- `TestMiniMaxXQAChargesFlashInfersHostCount`.
- The round-3 parity tests now run on round 3's counts (`round3Host`).
- 6 of 6 mutants are killed.

## 18. Large-prefill MoE under-price: the Marlin op's N-independent cost (exp/r4-largem, base r4-int cc541e898)

**Question.** Prefill steps of 8192 tokens are under-priced on the layered core, more at higher TP (SGLang Kimi TP8
465 vs 406 ms a step, DP8 −79 ms; vLLM gpt-oss TP1 ≈ 0 → TP8 −15..−22%). Ruled out before: chunking, overlap,
NCCL, attention, host. Is it routing skew, per-expert padding, or the large-M tile config?

**Kernel-level differential** (layered experts of the Kimi SGLang pool, expert shard N overridden to 2048/TP, against
AISimulate's measured whole-op rows `h200_sxm/moe/sglang/0.5.21/moe_perf.parquet`, sha256 01ad7bf7…fc71, aisimulate
8ae6b658; per MoE layer, balanced routing):

| TP | T 1024 | 4096 | 8192 | 16384 |
|---|---|---|---|---|
| 1 | +2% | +7% | +6% | −2% |
| 4 | −2% | −4% | −3% | −6% |
| 8 | −10% | −17% | −18% | −20% |

The e2e TP trend is a kernel-level fact of the Marlin op: at TP8, T 8192 the layer is 3.25 ms priced, 3.99 measured;
×60 layers ≈ 45 ms of the 60 ms step gap.

**What it is not.**
- *Routing skew / busiest expert.* Both Marlin partitions (vLLM's DP + two-tile SK, SGLang's classic stripes, below)
  flatten every (m-block, n-tile) of every expert over one persistent grid, so no CTA waits on the busiest expert;
  skew enters only through Σ_e ⌈c_e/block_m⌉, which `Routing.Tiles` already prices (binomial). The gap is present
  under exactly balanced routing. A busiest-expert law would be wrong for these kernels.
- *Per-expert padding.* Balanced rows put exact counts per expert (T 3072 → one 64-row block each, 6144 → two); the
  measured steps follow those tile counts and the gap persists at exact tile counts.
- *L4 config.* block_size_m (fused_marlin_moe.py:265-267@c4af57ff), thread config and blocks per SM
  (determine_exec_config, ops.cu:181-241@3b3ffc97) match: at T 8192 both GEMMs run block 64, thread tile 64×128×64,
  128 threads, 2 CTAs per SM.

**What it is.** Fitting the measured rows (balanced, EP 1, T ≥ 1024, all TP) as a·(padded rows × N) + b·T
(`attrib/marlin_fixed_cost.py`): every Marlin kernel has a large cost that does not scale with the expert shard N,
b = 0.20-0.26 µs per token, 3.5-4.5 ps per w2 output element (T·top_k·H), rms 9-10%:

| rows | b per token | per w2 output element |
|---|---|---|
| SGLang 0.5.14+0.5.21 Marlin int4, Kimi shape | 0.210 µs | 3.66 ps |
| vLLM 0.30.0 Marlin int4 (MarlinExperts), Kimi shape | 0.204 µs | 3.55 ps |
| vLLM 0.30.0 Marlin MXFP4, 3584/3072/896/16 | 0.257 µs | 4.48 ps |

The layered motif's N-independent price is the top-k sum (0.034 µs per token at Kimi's shape) and the w2 output
bytes, which `smax` hides under the compute. Its per-N slope is 13% steeper than the measured one: eps_mma2 (fitted on
these families) has absorbed part of the missing intercept, which is why TP1 is over and TP8 under.

**Mechanism, from source, and why no count fixes it under today's θ form.** The w2 GEMM has N-independent tiles
(m-blocks × H/128) whose k-loop is short at high TP (K = N: 4 k-tiles at TP8, 32 at TP1). Per slice (tile) both
kernels restart the pipeline and drain it: `cp_async_wait<0>`, `thread_block_reduce`, `write_result` (barriers and
the output through shared memory), `init_slice`, `start_pipes` waiting for its first stage, and on a new m-block the
block's sorted ids (vLLM marlin_template.h:1508-1690@3b3ffc97; SGLang jit/csrc/gemm/marlin_moe/marlin_template.h:
537-700, 1742@c4af57ff). Counting these the way Humming's motif does (UChain barriers, UGdep trips per tile) does not move
the price: the waves pricer takes max(occ·compute, compute + chain), and with 2 CTAs per SM the co-resident CTA hides
the chain. Persistent CTAs with equal stripes run in phase, so the measured rows say the chain is not hidden.
Pricing each slice as a wave (round 3's schedule, `MarlinStripes` off, one c_cta per slice) closes TP8 only to
−9..−12% and over-prices TP1/TP2 by 5-10%.

So the residual is not a lowering count the current terms can carry. Fixing it needs a model-form change at L3
(a persistent kernel's per-slice serial path, not hidden by phase-locked co-resident CTAs) and a kernel-only refit
that releases the intercept eps_mma2 absorbed: an amendment-8 case, outside this branch (θ unchanged). No pricing
change was made; no dev cell moves.

**Port fidelity (layered, price-neutral at these shapes).** SGLang's JIT Marlin MoE partitions work by the classic
Marlin stripes, `iters = ⌈k_tiles·n_tiles·parallel/grid⌉` per CTA from (iters·blockIdx) (jit marlin_template.h:
482-505@c4af57ff), not vLLM's DP + two-tile SK (vLLM PR 24722), which `marlinStripes` ports and the SGLang row reuses.
The busiest CTA's k-tiles agree at the Kimi prefill and decode shapes checked (e.g. 1988 both at T 8192 w13); the
classic form is never above vLLM's. SGLang also skips an inactive block prefix (`has_inactive_prefix_count`).

**Also found.** AISimulate's SGLang FlashInfer CUTLASS bf16 rows (2048/5120/512/22, 2688/1856/128/6) measure 3-4x the
layered price at every TP and T (165 TF/s at TP1 T 8192). At Nemotron's step that would over-price prefill by ~80 ms,
so those rows do not represent the served kernel (tactic or path); not used.

**Measurement that settles it.** Per-launch times (nsys or torch profiler, H200, published) of one MoE layer at
Kimi TP8, T 8192: the w13 and w2 `moe_wna16_marlin_gemm` launches and the top-k sum separately. If w2 carries the
intercept (≈1.4 ms beyond its MMA time), the per-slice model form above is confirmed; ncu's "stall barrier/long
scoreboard" share on w2 would separate the epilogue from the pipeline refill.

## 19. Amendment M carried out: the lockstep form, its refit and gates (exp/r4-largem)

**Form.** `motif.Work` states a lockstep serial path (SerialChain, SerialTrips, SerialSmem), priced per wave
outside the max(occupancy-hidden, latency) term. Marlin MoE states it for every user (per slice: first-stage
wait, thread_block_reduce, write_result; per MoE block: expert id and sorted ids). Humming without warp
specialization states its tile restart. Warp-specialized Humming and DeepGEMM keep the per-unit form,
because their producer prefetches the next tile. SGLang Marlin uses its own classic stripes (#3189). Both
partitions give the busiest CTA the same k-tiles, so with the form off no price moves.

**Refit** (`marlin_refit.py`, `marlin_refit.json`; rows from `marlin_rows.py`, AISimulate 8ae6b658, 2349
dev rows): eps_mma2 0.356 (r11a 0.383), inside the band. GM1 (Marlin LOFO S2) 0.187 -> 0.094, pass. GM2
(Kimi shape, T >= 1024, TP 1-8) TP1-TP8 0.275 -> 0.156 and slope -0.091 -> -0.051, pass. GM3 fails: the
undeclared Marlin family `sglang_marlin_moe_situ_as_silu/w4a16_mxfp4`, priced by the round-3 form,
goes 0.086 -> 0.101 (+0.0146 > 0.01). Every other reached family is within 0.01. Deviation: the declared
`sglang_marlin_moe/w4a16_mxfp4` rows are not priced, because SGLang's L4 lowers Marlin for int4 only. By
the amendment the form stays off (`marlinLockstepBuild=1`) and the θ stays the overlay `theta/marlin-lockstep`.

**Per TP** (signed median, T >= 1024, before -> after): SGLang int4 Kimi TP1 +5 -> +16%, TP8 -20 -> -1%,
TP32 -53 -> -27%. vLLM int4 TP1 +4 -> +16%, TP8 -23 -> +2%. vLLM MXFP4 TP1 -2 -> +9%, TP8 -22 -> -4%.
The trend halves but does not vanish, and the level moves up at TP 1-4. A cost that does not shrink with
the shard is still missing at TP 16-32.

**e2e dev (reported, not used).** In the default build no cell moves. In the lockstep build with the
overlay, SGLang Kimi TP8 prefill improves: median |err| on input throughput 15 -> 4%, TTFT 13 -> 5%.
Its output throughput gets worse, 3 -> 8%. vLLM gpt-oss decode gets worse on 44 gated cells: ITL 7 -> 15%,
TPOT 6 -> 15%. This happens even though its Marlin MXFP4 kernel rows at decode sizes move toward the
measurement (TP8 T <= 16: -33 -> -16%). So the e2e decode price had been leaning on another layer's
over-price.
