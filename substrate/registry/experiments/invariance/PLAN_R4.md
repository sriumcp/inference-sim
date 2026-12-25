# Round 4 plan

Status: draft; cell counts are filled in from DATA_SURVEY_R4.md. Architecture: DESIGN_R4.md
(accepted). Constraints: BLIS stays on vLLM 0.35.0 and SGLang 1.0.0 (stack.json); models already onboarded,
plus any model or layer extension that gives a better like-for-like comparison at the pins
(maintainer-approved); H200 (the only fitted θ); macOS only, with GitHub Actions for compiled facts and Linux-only
tests (R8).

## Goals and gates (to be declared in PREREG3.md before any validation data is opened)

| Goal | Gate |
|---|---|
| Fast | **G1:** no Python at run time or build time. **G2:** BLIS core ≥2× faster than main at the median over the 12-scenario matrix, byte-identical to main for today's kernel. **G3:** a full development rescore (every vLLM and SGLang dev cell, new model and today's BLIS) runs on the Mac in ≤15 min. |
| E2E accuracy (vLLM) | **E1v:** held-out median per metric (TTFT, ITL, TPOT, throughput) ≤10% per source. **E2v:** the new model beats today's BLIS on every metric on the dev set, per source. Report the noise floor next to every number. |
| E2E accuracy (SGLang) | **E1s / E2s:** the same, on the SGLang cells. |
| Layers | Kernel and step gates as in round 3 (K1–K3, S1/S2), scored by `blis score`. |
| Principles | **P1:** a CI test shows no time constant in Layers 2–7. **P2:** every residual over its layer's floor has a written cause and layer, or is listed as unexplained. |

## Data (Phase 0)

- **vLLM at 0.35.0:** vLLM CI perf near the pin, refreshed; InferenceX ISL/OSL at 0.35.x if
  published (re-survey).
- **SGLang at 1.0.0:** SGLang nightly CI (static batch sweeps, H200, ±1 release); InferenceX at
  1.0.x if published. Fetch expiring artifacts first.
- **Kernel and step rows:** existing data at older library versions still fit θ (Layers 2–4 are
  keyed by library version, D1). Step-time (FPM) rows at vLLM 0.25.1 are no longer a gate, because
  the engine layer is validated only at the pinned release; they stay available as a diagnostic.
- The split holds out whole models per engine. Its counts are frozen in PREREG3 before scoring.

## Workstreams and order

| # | Workstream | Delivers | Depends on |
|---|---|---|---|
| W0 | Data and pre-registration | DATA_SURVEY_R4, cell lists, PREREG3 (gates, split, floors) | — |
| W0b | Onboarding for like-for-like cells | Catalog graphs (and, if needed, operators or kernels) for models that have good data at the pins but are not yet onboarded, ranked by validation value | W0 |
| W1 | Quick speed wins, BLIS core (`exp/sim-speed`) | Skip prompt canonicalization when no plugin reads prompt content; a fast non-crypto chain hash otherwise; lazy router metrics snapshots (BLIS side first; fork only if needed); startup trims. Each byte-identical, with tests. | — |
| W2 | Layered Go core | `substrate/kernel/layered` (first named kernel/v2): interfaces, composer (the expstep evaluator moved), memo framework, the scenario field selecting the pricing model (D4) | — |
| W3 | `blis lower` / `blis score` | Kernel, step and e2e scoring in Go; the Python fitter switched to `blis lower` output; Go e2e driver replacing run_e2e.py | W2 |
| W4 | vLLM 0.35.0 on the Go layers | Vertical slice (dense GEMM, FA3, gpt-oss) byte-identical with the Python reference; then MoE, collectives, MLA/sparse, linear attention; L6a config resolution incl. KV capacity; DP > 1. Each family's Python deleted on parity. | W2, W3 |
| W5 | SGLang 1.0.0 on the Go layers | L6 for SGLang (config resolution, overlap scheduler, CUDA graphs, DP attention); sgl-kernel as an engine-owned library; shared library dispatch reused. Static-batch workloads in the driver. | W4's shared layers |
| W6 | E2E accuracy | On the Go layers, by measured leverage: prefill-carrying and mixed steps, inter-step host gaps (the round-3 TTFT −34% driver); KV capacity; MTP acceptance as a scenario input; then the remaining kernel drivers. θ (only) refit on training splits of kernel, step and e2e data with declared likelihoods (DESIGN §2.3); every residual traced to a layer and fixed there; no hardcoded delays. | W3, W4 (W5 for SGLang) |
| W7 | Close | Held-out scored once per engine; ROUND4.md; pause for review | all |

W0, W1 and W2 start together; W1 is independent of the rest.

## Working rules

- **Design alignment.** Every change names its layer (DESIGN_R4 §2) and the interface it touches.
  A change that crosses a layer boundary, or adds to a layer's basis, needs its citation and a
  `BASIS.md` entry (§2.2). The architecture tests (dependency direction, `KernelChoice` construction,
  no time constants above Layer 1) run in CI from W2 onward.
- **Port audit.** While porting, every Python constant is classified as a count or structure (stays,
  with its source citation), a time (removed and priced by θ), or a guess (made explicit and either
  derived from code or listed as unexplained).

- One agent per workstream, narrow scope, reporting in under 200 words; long jobs run unattended.
- Every change: a declaration before scoring, tests at its own layer, a commit, a push to the fork.
- Compensating errors: a change is kept only if it holds at its own layer and does not worsen the
  layers above.
- Nothing goes to main or upstream without the maintainer's approval.

## Endgame (2026-12-21; the path to finish round 4 at least cost)

Rules: at most 3 Opus agents at once; every Opus pass checkpoints after localization and stops if nothing
explains half the gap; Sonnet for scoring, merges, gates, inventories; finished branches merge in one batch
with one gate run; every score at the layered default θ (h200-r11a) with its sha; baseline is
`git merge-base origin/main HEAD`.

1. Finish in flight (no new hunts): vLLM CI c128 TTFT (exp/r4-cittft); Marlin lockstep form + SGLang MXFP4
   Marlin lowering, Amendment M gates rerun unchanged (exp/r4-largem); then one pass on the gpt-oss
   head-dim-64 / window-128 attention over-price (the error the old eps_mma2 hid); MiniMax XQA host counts
   (exp/r4-minimax); byte-gate hardening (exp/r4-bytegate2); DeepGEMM-warm-up reclassification and B200
   inventory (exp/r4-pincov).
2. One batch merge (gemmafp8, minimax, largem, cittft, bytegate2, pincov), one gate run, one full dev
   rescore on both cells files (timed: G3).
3. Host fit: only if found data identifies t_frame apart from t_pyop and rule 9 holds; one pre-registered
   pass. Otherwise report the host gap as a known limitation; no fit.
4. Freeze, open held-out once (amendment 4), score, write ROUND4.md. No retuning after the held-out opens.

Round 5 (not in round 4 unless it moves a gate at small cost): B200 θ, facts and cc-10 SGLang forwards;
InferenceX agentic SGLang cells; SGLang PP; vLLM PP+spec on the delta path; Nemotron FlashInfer CUTLASS
prefill; GLM/LongCat layered; Marlin at TP16-32; Kimi c128 ITL residual; module zip trim (pre-upstream).

## Pre-upstream checklist

The experiment branch is never published as a module; the upstream PRs carry product code plus a trimmed record.

- [ ] Module zip 121.3 MB vs the 104.86 MB limit (`TestModuleZipIsUnder100MB`, SUB-13): trim or relocate the invariance experiment record before upstream.

## Merge checklist into exp/r4-int (local; there is no CI)

Every merge into `exp/r4-int` runs these on the Mac first and records the outputs in the merge commit's body. A
failing item blocks the merge; none is waived by a note.

1. **Byte gate (R10, INV-6, INV-13).** `go test ./internal/bytegate/ -count=1` — every case byte-identical outside
   the Result's top-level `runtime` (which the gate cuts out at its byte offsets), at GOMAXPROCS 1 and 4, including
   the run/replay pairs (`TestByteGateReplayPairs`). Then `sh substrate/registry/experiments/invariance/r10/check_byte_identical.sh`.
   The fast-path report lives in `runtime.fast_path`, so it moves no compared byte.
2. **Fast-path coverage gate.** `go test ./internal/fastpath/ -count=1 -v` —
   `TestEveryScenarioRunsFastOrIsListed` (every testdata and example scenario, run short, with the standard core and
   again under `pricing: {core: layered}`: delta steps, no refusal, macro windows over `window_floor`, or listed in
   `testdata/fastpath/exemptions.yaml` with its reason and reference; no layered scenario listed; no stale entry) and
   `TestKnobCombinationsStateTheirPath` (engine x DP/PP/spec/LoRA/KV connector/offload/Mamba/P-D combinations: every
   refusal reason tracked, no silent fallback). Paste the coverage table it logs. The list may only shrink.
3. **Bench against main (G2).** `scripts/bench/cpurss.sh <main-blis> <head-blis> 3` over `scripts/bench/cases.txt`
   (`prep.sh` first): the median CPU ratio across cases is at least 2x, every case reports SAME, and no case is
   slower than the base it merges onto beyond noise (min-of-3 CPU within 3%). Merging fast-path accounting or any
   other bookkeeping must show no measurable cost against the branch it merges onto.
4. **Lint and tests.** `golangci-lint run ./...` (v2.14.0) and `go test ./...`.
5. **Harness guard.** Score and fit runs use `blis score --expect-commit <sha>` on a clean build; the r4fit harness
   checks the binary and every cell with `r4fit/fastpath_guard.py` (a fallback for a reason the exemption list does
   not name, a full step with no reason, or a foreign or dirty build fails the run).

### PP on the delta path (exempt today; what covering it takes)

`vllm: pipeline stages (pp > 1)` (and SGLang's) are listed exemptions: 11 testdata scenarios and every PP knob
combination. Covering it is a contract change, not a flag:
- **Contract (substrate/contracts/engine).** Under PP the batch queue holds pp batches with disjoint requests, so a
  batch's steady set is its own lane's, pp batches back, not the previous batch's: consecutive deltas would be all
  leaves and joins. `SteadyDelta` gains a lane (the batch-queue slot) and `SteadyTracker` keeps one steady set per
  lane; `enginetest.DeltaFIFO` with `Stages > 1` states lanes and its conformance tests cover them. ~1.5 days.
- **vLLM engine.** `ScheduleDelta` keeps a steady set per in-flight slot (max_concurrent_batches) and drops the
  `e.pp > 1` refusal. ~1.5 days.
- **Driver (sim/engine_driver.go).** `noteStaged` and `ppWait` read each step's sampling requests from `b.Reqs`; a
  steady decoder always samples and is never capped, so the lane's steady members (from the tracker) stand in for
  the rows, and the T-pp wait reads them, not a per-request map. ~1 day.
- **Pricing.** `StagePricer.StageTimes` must split a totals batch by stage (`substrate/kernel` pipeline pricing from
  `DecodeTotals`), shared with the DSpark drafter-totals work on exp/dp-delta. ~1 day.
- **Evidence.** PP cases in the byte gate and its replay pairs, the macro-step differential test's `pp` case, and the
  exemption list shrinking by the PP entry. ~1 day.
About six working days; the contract and the pricing pieces touch code the DSpark work also touches, so it follows
that merge.

## W4 RESUME (exp/r4-w4)

Done (vertical slice, gpt-oss-120b on H200, TP 1-8, `pricing: {core: layered}`):
- L6 `vllm-engine/core/lowering/forward.go` (Forward, ForwardRows, HostActions; only for layered pools,
  R10 holds: r10/check_byte_identical.sh and the byte gate pass). L5 roles `op/forward/{misc,attention,linear,
  coll,experts}`; L4 `vllm-engine/kernels/{fa3,allreduce,moe,cache}`, `dispatch/{cublas,ncclsel,rules}`; L3
  `motif/{motifs,gemm,coll,moe,waves}`; assembly `vllm-engine/core/kernelmodel/layered.go`. The engine prices a
  layered pool by the composer's Overlap (`Model.stepOf`).
- Parity with round 3 (fixture testdata/r3_gptoss_fixture.json.gz): every role exact (experts within 3.2%:
  routing at its expectation), every step within 2% (`TestLayeredStepMatchesTheRound3Recipe`).
- Dev score (43 IX gpt-oss cells, all blocked by client.sampling, so ungated diagnostics only;
  w4/score-dev-gptoss-layered.json, `python3 w4/summarize_score.py <score> sim/score/testdata/r3-dev-input.json.gz`):
  mean |err| TTFT/ITL/TPOT/tput: standard 16.7/12.1/10.1/15.9%, layered 15.3/21.1/16.2/15.4%, round-3 hook
  38.0/9.1/15.4/26.1% (pre-A1). Layered ITL bias +19% (TP1 +33%, TP8 +7%) = round 3's A9 gap.

Session 2 (A9):
- The round-3 harness takes a Layer 2 source (`r3.Harness.Source`; the engine's `moe.Facts` prices Marlin).
- A9 is located in the experts role (ATTRIBUTION_R4 §8.2a). The step is device-bound, and its Overlap is the sum
  of the roles. Measured c4 ITL = 0.668 x experts + rest + 631 us across TP 1-8 (`w4/a9_decompose.py`).
  Composition is refuted as the cause.
- Block-8 refit (r4w4b8-physical-safe, log /tmp/w4/refit-b8.log, checkpoint
  ~/.cache/blis-invariance/breadth/ckpt-h200_sxm-r4w4b8-physical-safe): rejected at the kernel level (S2 .157 -> .164,
  vLLM Marlin in-sample .057 -> .139). θ of record stays r11a. No pricing change, so the score is unchanged.

Next: (1) A9 needs Marlin MXFP4 kernel rows at the gpt-oss shape (E 128, K 2880, M <= 64), or a code-level reason
why gpt-oss's exec config or split-K differs from the E 384/896 rows. Until then, nothing in Marlin moves.
(2) Host counts from attrib/host_counts_l6.json. (3) Widen by error share. (4) The sampler path, once the score's
sampling knob lands (fork/exp/r4-int and r4-score had nothing new at this session).

Session 3 (widening, exp/r4-w4 at 8ca532f4b + merges of fork/exp/r4-score eec4f2061 and fork/exp/r4-int 7c48a85bd):
- MiniMax-M2.5 (TP4, EP 1) lowers through the layered core: Layer 6 per-architecture layers
  (core/lowering/forward_arch.go, forward_rows.go); block-FP8 linear (kernels/fp8linear, dispatch/{fiblockscale,
  deepgemm}, motif/gemm/fp8block.go); Triton fused-MoE fp8 block (kernels/moe/triton*.go, motif/moe/triton.go,
  experts/triton.go; compiled fused_moe facts under registry/kernelfacts/compiled); roles qk_norm and gate_fp32
  (op/forward/{qknorm,gate}, motif/{norm,gate}); FlashInfer fused top-k/top-p sampler priced from the plan's
  request_sampler path (motif/sampling, kernels/fixed). Parity (testdata/r3_minimax_m25_fixture.json.gz): roles exact
  except experts -2.3% (routing expectation) and gate -4.1% (L3 fix: round 3 charged the weight read to the split-K
  reduce); steps within 1.4%. Expert parallelism is refused for MiniMax (FlashInfer CUTLASS MoE not lowered).
- Score (w4/score-dev-gptoss-mm25-layered.json, `python3 w4/summarize_w4.py <score> sim/score/testdata/r3-dev-input.json.gz`):
  gated cells exist only for gpt-oss (43/43). gpt-oss gated mean |err| TTFT/ITL/TPOT/tput: layered 15.3/21.1/16.2/15.4,
  today 16.7/12.1/10.1/15.9, round 3 38.0/9.1/15.4/26.1. gpt-oss stays the ITL outlier (+19% bias; A9 closed as not the
  Marlin price: next suspects the served ITL definition and TP-scaling roles other than experts).
  MiniMax-M2.5 TP4 (12 cells, all ungated: derived_note + DeepGEMM/FlashInfer env unexpressible): layered
  28.7/36.5/35.2/23.7, today 30.3/13.4/14.7/12.4, round 3 24.6/37.2/35.2/23.3. Layered = round 3 (parity); the low-c ITL
  excess (+70..85% at c<=4, PIECEWISE) is A2's host price.
- Host classes: counts are carried in {Ops, Views, Frames} (plan.HostCount); MiniMax adds no host action beyond the FA3
  pair and piece glue. θ HostCPU stays r11a's single t_pyop: the secondary joint fit (PREREG3 amendment 2) was not run.
- Not yet lowered: Kimi-K2.5 (MLA + int4 Marlin), Qwen3.5/3.8 (GDN), Gemma-4 (FA4 d512), DSV4, MiniMax-M3 (MSA +
  Marlin MxFp8), GLM-5.1 (DSA; Triton down-TMA path refused), Nemotron-3 (Mamba), FlashInfer CUTLASS MoE (EP).
- Blockers: (1) no family but gpt-oss is gated-scoreable (IX: derived_note; CI: DEEP_GEMM_WARMUP, max_model_len,
  acceptance unknown): a score-side like-for-like question. (2) A2 needs t_frame (CPU trace or PIECEWISE/FULL pairs).
  (3) rotary_dim is not in the catalog graph (MiniMax partial rotary priced at full head dim). (4) The experts' group
  quant is priced twice two ways (stream vs fp8block GroupQuant): unify. (5) TestEveryPlanFieldIsPricedOrListed lists
  HostActions/HostCount/LoweredLayer fields (pre-existing from session 1).


## W4c RESUME (exp/r4-w4c; widening to every scoreable vLLM dev family)

Base: exp/r4-int 051c85011, then fork/exp/r4-int (spec-delta, ncclsel fixture). Score:
`w4/score_w4c.sh <blis> <out.json>` (cells_dev.yaml, server logs, CI perf-eval rows, IX rows built from
sim/score/testdata/r3-dev-input.json.gz into /tmp/w4c/ix-rows.json). Families were lowered in per-family
worktrees (exp/r4-w4c-{dsv4,kimi,mmep,gemma,tframe}) and merged here.

Done:
- PREREG3 amendment 4: V0 stays the default; V1 (t_frame 0.75 µs) is selected by
  `--registry-overlay substrate/registry/experiments/invariance/theta/v1-tframe` (an overlay now reaches the
  layered θ namespace). V0 θ sha256 64735f8e…, V1 f0d27a7f…. Open: §8's eager-layer host counts are in neither variant.
- Speculative verifies by width totals (Decodes.Width): priced as the same requests listed (op.Shape.Verifies),
  bit-identical; Rows/Draft declared unread; the Layered wrapper's DraftDecodeBounds spans both cores.
- DeepSeek-V4 TP8 (12 IX cells): L6 forward_dsv4.go, csa roles/motifs/L4 rule, plan Join/Stream; parity with
  round 3 within 1% (31 steps but the one-token prefill). DP8-EP (9 cells) refused: MXFP4 experts + all-to-all.
- Kimi-K2.5 (4 CI gated + 7 IX ungated): MLA roles (op/forward/mla), int4 MoE; parity within 0.8%.
  FLASH_ATTN_MLA: not a port bug (#2627, oracle table lacks dense-MLA rows).
- MiniMax-M2.5 TP8-EP (6 IX cells): FlashInfer CUTLASS MoE (motif/moe/ficutlass, dispatch/fimoe). TP4 runs
  CutlassFp8BlockScaledMMKernel (kernels/linear/__init__.py:528-540), not lowered (cells refused like-for-like).

- DeepSeek-V4 follow-up: generic core speed (repeated segments composed once; load-free context work memoized
  across steps): steady step DSV4 1.6 µs, Kimi 1.1 µs, MiniMax 0.8 µs (3.4 µs for DSV4 with every context growing).
  Eager-forward host counts under compilation mode NONE (L6 plan.HostTerm; round 3's v0.21.0 counts less the
  two fused RMSNorms; estimated counts, not measured): DSV4 TTFT 61.6 -> 14.9% mean.
- Gemma-4 31B fp8 TP1 (5 CI gated): FA4 sm90 d512 fp8-KV, CUTLASS fp8 per-token scaled_mm, fused roles.
  csa.Chooser reads its tag only on its own rows (it shared flag bits 24-31 with the window).
- Final dev score: w4/score-w4c-final.txt (merged tree 618291d69+; R10 and the byte gate pass).

Open: gpt-oss IX ITL (Marlin MXFP4 experts at an unmeasured shape; CI cells on OAI Triton are fine) is moved to
exp/r4-gptoss. Gemma ITL -25% needs FA4 d512 fp8-KV rows; Gemma steady step ~3 µs under load. MiniMax-EP
decode needs ExpertRankTokens drawn upstream; TP4 CutlassFp8BlockScaledMMKernel not lowered. DSV4 DP8-EP needs
MXFP4 experts plus all-to-all. TestEveryPlanFieldIsPricedOrListed: the layered-only plan fields need proof tests
(the check only knows the kernel and envtest packages). Qwen3.5, Nemotron-3 and GLM-5.1 have no scoreable dev cell.

## W5 RESUME (exp/r4-w5; SGLang on the layered core)

Base: fork/exp/r4-w4c 37c904c21, plus exp/r4-w5-nccl (NCCL 2.31.2 tuner, `nccl.Version2312`). Score:
`blis score --cells e2e/cells_r4_dev.yaml --derived e2e/derived_settings.yaml --measured <rows> --cores
standard,layered --only <ids>`. `w5/sgl_rows.py` writes the rows (nightly zips, weekly [METRIC] lines) to /tmp.

Done:
- Scorer: SGLang static-batch cells run like-for-like (server_args through the SGLang field list, DPA widths,
  resolved facts, spec acceptance from the rows' acc_length).
- The L6 lowering for Kimi-K2.5 on sm_9x is in `sglang-engine/lower/forward.go`. Every kernel choice is
  cited at c4af57ff:
  - fa3 absorbed MLA with qv (new role `mla_attention_qv`: no concat, and an eager output copy in BCG);
  - FlashInfer AR+norm fusion at 2048 tokens or fewer, using its own one-shot/two-shot heuristic
    (motif `AlgoTwoShot`);
  - custom AR v2 up to 16 MiB, then NCCL 2.31.2;
  - Marlin JIT MoE with SGLang's host tables;
  - greedy fp32 cast and argmax (new role `greedy_sampler`).
- SGLang's L4 rules are in `sglang-engine/kernels/dispatch`. L5 aliases (`forward.Lowerer.Aliases` and
  `RoleAliases`) map vLLM row names to SGLang's rows.
- When the pool is layered, the pricer reads the composed edge (`Pool.Composed`).
- Host counts come from `attrib/host_counts_l6_sglang.json`, counted from scheduler source with cites. The
  decode set is used, with result processing folded into the chain (one thread runs both).
- Port fidelity:
  - #3176: the coverage table had Marlin MoE and custom AR v2 as Triton and v1, and lacked moe_sum_reduce.
  - #3177: the NCCL 2.30.7 port relegated fp8 AllGather.
  - Both are fixed here with tests.
- Kimi TP8 dev score (errors in %: TTFT, latency, output throughput):

  | Cell | Layered | Today |
  |---|---|---|
  | bs1 | +10.2, +2.1, −1.1 | +9.0, +7.7, −7.0 |
  | bs8 | +1.8, +2.3, −2.6 | +0.5, +2.4, −3.5 |
  | bs16 | +1.1, +5.7, −9.1 | −0.2, +3.0, −5.7 |

  The noise floor (F1 nightly proxy / F2 2-commit spread) is 0.4–1.7%. R10 and the byte gate pass.
- Per-role ablation against today's classes, at prefill 8192:
  - MLA attention: 56 ms layered, 99 ms today;
  - experts: 207 ms layered, 193 ms today;
  - AR: 156 ms layered, 128 ms today.
- At decode bs16, the layered experts take 9.6 ms against today's 6.2 ms. This is the bs16 ITL residual, from
  Marlin at 256-wide expert shards (L3/L1).

- Port fidelity, after r4-int 8494a1a0a (today's core, goldens moved with `Golden change:` lines):
  - #3179: NemotronH latent MoE projections are replicated (SGLang and vLLM sharding tables), and SGLang runs the
    prefill eager on sm90 (`prefillGraphDisabled`). Nemotron bf16 bs1 TTFT −17.7 -> −11.9%.
  - #3180: under attention DP the prefill-graph step pads every rank, idle ones included, to one prefill bucket.
    Kimi DP8 bs1 TTFT −49.3 -> +7.8%.
- Kimi TP8+DP8 (attention DP 8, attention TP 1) is lowered. New plan roles `dp_gather` and `dp_scatter` bracket a
  gathered region (`forward.Lowerer` runs its entries at Batch.GroupTokens; L5 `op/forward/coll/dp.go`: MAX_LEN
  all-gather / reduce-scatter on a piecewise step, SUM_LEN zero-fill + copy + all-reduce otherwise). The MLP shards
  TP8 over the gathered rows; the head gathers the sampled rows. SGLang's L4 sends AG/RS to NCCL. Dev score (TTFT,
  latency, output throughput, %):

  | Cell | Layered | Today |
  |---|---|---|
  | bs1 | −13.1, +19.0, −26.8 | +7.8, +57.3, −45.8 |
  | bs8 | −19.8, +1.1, −10.2 | −0.6, +33.7, −33.5 |
  | bs16 | −18.8, −1.3, −11.2 | +0.8, +23.8, −29.6 |

  Follow-up (#3180 comment): an idle rank's dummy rows route alike (`Batch.GroupAlikeTokens`), and a graphed decode
  with an idle rank gathers MAX_LEN. bs1 is now −8.2 / +2.3 / −7.5; bs8 and bs16 are unchanged. The bs8/bs16 decode
  excess is the Marlin gap that exp/r4-moe owns.
  DP prefill is under by 50–80 ms a step; the simulated TP8 to DP8 saving (about 127 ms) is 4x the measured one.
  Code analysis at c4af57ff found nothing else that serialises:
  - the prefill graph captures the gather and scatter (MAX_LEN, one shared bucket);
  - idle ranks vote for the graph;
  - the per-iteration gloo sync is sub-ms;
  - the attention and linear FLOPs match TP8.
  No public H200 DP-attention Kimi benchmark exists. A profile is needed.
- GLM-4.6 (#3178) is now served:
  - an archTable entry, accepted by Resolve, with `_glm4_moe_overrides` ported;
  - the fp32 router is not read as a quantization.
  Standard-core score (TTFT / latency / output throughput, %): bs1 −1.4 / −6.0 / +6.7, bs8 −10.4 / +0.8 / −4.2,
  bs16 −11.3 / +2.6 / −8.5.
- LongCat-Flash-Lite (#3178) is now resolved but not yet priced:
  - its facts are in (read as LongcatFlashForCausalLM, MLA, block fp8);
  - the LongCat branches of `_deepseek_moe_quant_resolution` are ported;
  - its sharding rules are in, from the graph's markings;
  - its forward is refused by name. Priced without the ScMoE overlap, the n-gram embeddings and the zero-compute
    experts, the standard core missed latency by −33 to −49% and bs8 TTFT by −72%.

- Nemotron-3 Super bf16 TP8 (#3179) is lowered on SGLang:
  - L3 `motif/mamba2` (KernelIDs 150-159): causal conv1d fwd and update, chunk cumsum, chunk state, state passing,
    bmm, chunk scan, SGLang's varlen final states, selective state update, the fused gated RMSNorm. FactFree.
  - L5 `op/forward/mamba2`: roles `mamba2_core` (Context, keyed) and `mamba2_norm`. The layout is the row's
    library: SGLang chunks the concatenated batch (one serial state-passing run), vLLM each sequence on absolute
    multiples of L. Decode is priced from totals: conv update and state update per request (§2.9).
  - L3/L5 bf16 FlashInfer CUTLASS experts (`motif/moe/ficutlass_bf16.go`, `experts.ficutlassBF16`): non-gated
    relu², the strides kernel, the TMA WS grouped GEMMs.
  - L4 `fa3hopper` is shared by vLLM's fa3 rule and SGLang's GQA rule.
  - L6 `sglang-engine/lower/forward_nemotron_h.go`: 40 Mamba, 8 attention, 40 MoE layers; latent fc1/fc2
    replicated; routed experts, router and fc1 on the alternate stream; host counts plus the Mamba metadata.
  Dev score (TTFT, latency, output throughput, %):

  | Cell | Layered | Today |
  |---|---|---|
  | bs1 | −14.4, −6.3, +6.0 | −11.9, −9.2, +9.8 |
  | bs8 | −26.7, −3.6, −5.0 | −23.9, +2.4, −11.0 |
  | bs16 | −27.7, −2.3, −11.8 | −24.9, +6.6, −20.7 |
  | mtp-bs1 | −15.5, −3.8, +1.7 | −13.4, −4.6, +3.1 |
  | mtp-bs8 | −26.3, −5.5, −11.7 | −23.9, +1.4, −19.5 |
  | mtp-bs16 | −26.9, −11.8, −8.5 | −24.4, −6.6, −15.3 |

  The MTP drafter (EAGLE chain, topk 1) is lowered on the layered core:
  - The drafter's forward is `Plan.DraftLayers`.
  - The core gives the draft passes the drafting requests (`Counts.DraftRequests`). It also gives
    the target's head every verified row (`Counts.SampledRows`).
  - A verify runs the Mamba updates over every row, then commits the state (L3 ids 160-161).
  - Acceptance comes from the cells' `acc_length`.
  - GLM-4.6 MTP (#2456) is not covered: GLM is not lowered on the SGLang layered core, and there
    is no GLM MTP dev cell.

  Noise floor 0.3%. Prefill 8192 is 107 ms (experts 41, linear 37, AR 37, Mamba 6); measured is about 150 ms a
  prefill. Kimi's layered TTFT is within +10%, so the gap is Nemotron's own. A profile is needed to place it.

- Nemotron prefill (exp/r4-nemo). Prefill 8192 by kernel: AR 36.7 ms (89 NCCL), experts 40.9 (the two grouped GEMMs
  26, permute/activation/finalize 15), dense linears 25.4 (Mamba in/out proj 11.9), router 1.7, Mamba2 5.9 (148 us a layer:
  chunk scan 47, state passing 29, chunk state 24, conv 22, norm 15), attention 1.2. Port fidelity: SGLang runs NCCL with
  NVLS disabled (`NCCL_NVLS_ENABLE=0`, engine.py:1959-1967@c4af57ff); BLIS chose NVLS (eager: 16 channels; captured: 4).
  Now Ring. Nemotron prefill 8192: 107 -> 118 ms. Layered TTFT: bs1 −14.4 -> −8.5, bs8 −26.7 -> −20.1, bs16 −27.7 -> −21.0,
  mtp −15.5/−26.3/−26.9 -> −9.7/−19.6/−20.1. Kimi TP8 TTFT moves +6.5/−1.9/−2.6 -> −3.4/−11.9/−12.6 (its captured
  4-channel NVLS AR was over-priced, which hid the same under-pricing). DP8 unchanged. Both models now under at large
  prefill by 12-21%: the residual is shared, not Nemotron's. Public kernel timings checked: vLLM #61718 (H20, Triton 3.7.1,
  NemotronH-like 128 heads, 8192 tokens: chunk scan 425 us, best 64/64/32 w4 s1) does not contradict the Mamba2 motif
  (Mamba is 6 ms of the step either way); no public bf16 FlashInfer CUTLASS MoE timing on Hopper was found.
Open:
- Nemotron prefill is under by about 20% (above). vLLM: the only Nemotron dev cell is fp8 EP + MTP, which is not
  like-for-like on either core (spec acceptance does not resolve); the vLLM NemotronH lowering is not written.
- LongCat-Flash-Lite's standard lowering (see above).
- The bs1 TTFT of +10% is the prefill at 8192 tokens.
- HostActions holds one set, so prefill-step host work is short. Listed in `sglang-engine/kernels/BASIS.md`.
## W4d RESUME (exp/r4-w4d)

Done:
- SUB-11: every layered-only plan field has a proof test (kernelmodel layered_plan_fields_test.go). The substrate
  check accepts engine-side proofs without naming engine-dir/ paths (X7).
- MiniMax TP8-EP: the busiest expert rank (ExpertRankTokens, drawn by today's routing) reaches the layered core.
  Mean |err| gated TTFT/ITL/TPOT/tput 29.6/11.6/15.6/19.0 -> 29.4/6.5/11.4/13.3 (today 24.5/7.9/2.9/2.5).
- MiniMax TP4: the CUTLASS blockwise FP8 linear, selected by VLLM_USE_DEEP_GEMM=0. It is exact against round 3's
  lower_gemm, and the shipped L2 facts are checked. Ungated 28.7/36.5/35.2/23.7 -> 20.5/37.4/34.5/22.4. ITL worsens
  by 0.9 pt (above the IX F1 floor); the residual is outside the linear (c<=4 ITL is +68..84%, unchanged).
- DSV4 DP8-EP (9 cells, now gated): naive AG/RS dispatch (NCCL RS ported), Marlin MXFP4 under EP.
  Layered 19.4/12.3/7.2/7.7 against today's 18.1/14.6/13.7/12.1.
- Gemma FA4 d512 fp8-KV rows: no authoritative public kernel rows. The only H200 numbers are five timings in a
  vllm-project/flash-attention PR description (#199). They are from a non-pinned branch, with heads and method not
  stated, so they are not used.

Open: the DSV4 DP-EP parity fixture against round 3 (fixtures.py --ep) was not generated. The input fusion of
layer 0's norm and quant is not modelled for the CUTLASS linear. go test ./... failures are all pre-existing at
37c904c21 (repocheck, stack, schemagen, prcheck, scripts, harness).

## EP RESUME (exp/r4-ep; MiniMax TP8-EP TTFT)

Finding: the residual is not expert-parallel communication. No pricing change was made (score unchanged:
gated TTFT/ITL/TPOT/tput layered 29.4/6.5/11.4/13.3, today 24.5/7.9/2.9/2.5).
- What runs at DP 1 (vLLM 3b3ffc97): no all-to-all. `use_all2all_kernels` needs dp, pcp or sp > 1
  (fused_moe/config.py:1093-1096); sp needs dp > 1 (config/parallel.py:990-1008); `all2all_backend` auto would
  resolve to allgather_reducescatter on H200 (parallel.py:129-170) but is never used. Every rank routes all
  tokens through its 32 local experts (FlashInferExperts, experts/flashinfer_cutlass_moe.py:282-425, ep_size 8,
  no chunking: VLLM_MOE_DP_CHUNK_SIZE is DP-only). The only collectives are the two hidden all-reduces per
  layer, fused with the next RMSNorm at <= 0.5 MiB, else symm-mem multimem at <= 64 MiB
  (cuda_communicator.py:399-483), as vllm-engine/kernels/allreduce lowers them. No host sync on this path
  (fused_moe/ scanned; FlashInfer 0.7.6.post1 runMoe syncs only under LoRA). The measured server logs agree
  (server_407890.log: MoEPrepareAndFinalizeNoDPEPModular, FLASHINFER_CUTLASS, 32/256 local experts).
- Differential, the cell scenario, 7237-token prefill: layered 97.8 ms vs today 87.0 (AR 36.5 vs 49.6, experts
  35.0 vs 27.3, attention 12.1 vs 9.8); 922 tokens: 25.8 vs 28.9 (layered host-bound). The layered step is not
  short of today's, so today's better TTFT is not a missing term.
- Where the time is: the prefill stall per request, (TPOT - ITL) x (OSL - 1) / prefills in its lifetime, is
  sim/measured 0.74 for MiniMax against 0.98 (gpt-oss IX) and 1.05 (DSV4 IX incl. DP8-EP). It is a roughly
  constant 31-45 ms per prefill step (922 and 7.4k tokens alike), so neither AR bandwidth nor expert compute
  (both scale with tokens). Next suspects, Layer 6: the host of non-graphed (> 512-token) MiniMax steps
  (CuTe-DSL bf16x3 gate, FlashInfer MoE Python path with two AutoTuner lookups per call, block-FP8 linear
  wrappers), which would need eager host counts from source; and the per-request part of TTFT (about 30 ms
  more than the stall at c8).
- Note: CudaCommunicator tries FlashInfer's standalone all-reduce first (<= 0.5 MiB at TP8,
  flashinfer_all_reduce.py:436-560); vllm-engine/kernels/allreduce omits it, but every lowered hidden
  all-reduce of that size is already fused with its norm, so nothing is mispriced today.

## HOSTLOW RESUME (exp/r4-hostlow; two host mechanisms lowered)

Base fork/exp/r4-int d90751f47 + fork/exp/r4-ttft + fork/exp/r4-ep. Dev data only; nothing fitted.

**Mechanism 1: MiniMax eager-step Python (L6 counts, csa eager-host role).**
- At the pin MiniMax TP8-EP runs FULL_AND_PIECEWISE, capture sizes 1..512 (server_407890.log agrees:
  PIECEWISE=51, FULL=51, largest 512; compile ranges (1,85), (86,8192)). A step of more than 512 padded
  tokens runs the split graph without CUDA graphs, and every opaque custom op runs its Python body.
- Counts per decoder layer, net of one frame per launch (attrib/host_counts_l6.json
  eager_prefill.custom_ops_minimax_m2_ep, file:line there): FlashInfer CUTLASS path 293 frames, 13 ops,
  139 views (MoE chain 107/4/51, FlashInferExperts.apply 24/1/0, FlashInfer outer 30/0/19, inner with
  two AutoTuner.choose_one cache lookups 81/3/15, fp32 gate 18/2/8, Lamport q/k norm 1/1/2, two
  symmetric-memory all-reduces 32/2/44); above 2048 tokens the q/k norm adds 21/4/8. TP4 Triton reuses
  the existing count (279/19/155). No per-layer host sync on either path (runMoe copies nothing back).
- Lowered: `forward_arch.go minimaxEagerHost` (one RoleEagerHost entry per layer from ceiling+1); csa's
  eager-host role now carries frames as frames (bit-identical at V0).
- Dev score (V0 θ, layered; every other family byte-identical): MiniMax TP8-EP gated mean |err|
  TTFT/ITL/TPOT/tput 29.4/6.5/11.4/13.3 -> 21.6/6.5/8.3/9.3. 1k c32 TTFT -42% -> +32% (host-bound: V0
  prices frames at t_pyop); 8k cells -31..-21% -> -23..-13% (device-bound at 7.4k tokens). Ungated TP4
  diagnostics worsen at V0 (TTFT 20.5 -> 27.3, TPOT 34.5 -> 36.4): RESIDUAL_TRIAGE §4b's frames
  over-price. With the V1 overlay (t_frame 0.75) every MiniMax set improves: gated 29.9/6.5/11.5/13.5 ->
  24.1/6.5/10.1/11.9, ungated TTFT 22.7 -> 15.4 (ITL 10.0 -> 10.1).
- Open: the 8k cells' remaining ~45-60 ms is not host by these counts (host < device at 7.4k); next
  suspect is device or scheduling. gpt-oss's eager count (169/8/70) is TP1-only (TP>1 all-reduce bodies
  uncounted), so it is not lowered; Kimi, Gemma uncounted.

**Mechanism 2: tokenizer/admission (structure + optional θ terms).**
- Source at 3b3ffc97: the render pool is a ThreadPoolExecutor of renderer_num_workers (4) threads running
  only `_tokenize_text_prompt`; each worker has its own tokenizer copy; the HF fast tokenizer calls
  tokenizers 0.23.3 `encode_batch`, which releases the GIL (`py.detach`, tokenizer.rs:1328); single
  `encode` does not, but is not called. GIL-held per token: ids to a Python list, max and min, array("i")
  (4 boxed passes); per output token the event loop also runs DecodeStream.step, process_outputs and the
  SSE write. api_server_count defaults to the DP size (1 here). Structure: c parallel workers for the
  encode, one interpreter lock per API-server process for the serial passes.
- Lowered: `plan.HostActions.Admission {Encode 1, Serial 4}` (vLLM L6), `kernel.HostDemand.Serial`, the
  admission stage holds the queue's lock for it (`AdmitSerial`), θ terms `t_tok` (us/token) and
  `t_pyelem` (us/pass), HostCPU scope, optional. Without them the layered core keeps today's coefficient
  (R10; all scores byte-identical). Band-midpoint prior overlay: `theta/tok-prior` (bands cited there).
- Finding: by count the serial part is ~5% of the encode, so the structure predicts nearly 4x; gpt-oss CI
  median TTFT at t_tok 0.5/1.17/2.0/8.0 us (t_pyelem 0.005-0.1): 93/84/77/120 ms (measured 136-176). The 4-worker shortfall
  is not the GIL-held tail. Open suspects: the event loop's per-output-token load at c128 contending for
  the GIL (CPython hands a contended GIL over at the 5 ms switch interval), and host cores shared with
  the TP workers' busy loops. Data that settles it: one CI server's per-request render time at c128.


## Host-ID RESUME (exp/r4-hostid)

Done: PREREG3 amendment 6 (host θ identification; frozen 065d4acf8, before any host fit). r4fit/triage.py separates
lowering errors from θ errors (Jacobian by Go overlays, Euler host share, per-family direction fits with a
median-over-families θ shift; tests plant both kinds of error). Report: attrib/RESIDUAL_TRIAGE_R4.md.
State (r4-int b5306ae16, merged as 63404c72d; r4fit/results/triage-r4int-b530.json.gz; report §0.6-§0.7): the host fit
may not run. Rule 9(a) fails (DeepSeek-V4 is the only host-critical family). Amendment 8 admits cw by the clock law
(0.72 vs 0.75), and then 9(b) fails on single cw high-concurrency cells. Waits on exp/r4-dsv4b (1.3 ms overlap) and a
second step-host family (MiniMax TP8-EP after exp/r4-hostlow; MiniMax TP4 needs a small-M device fix plus like-for-like).
The triage needs a clean tree (fast-path guard); fit only when §0.7 shows "holds".
State (r4-int b7a0d34cb, merged as 8094b9cd0; results r4fit/results/triage-r4int-b7a0-{off,on}.json.gz): the precondition
does not hold. Rule 9(a) fails: DeepSeek-V4 is the only host-critical family. Rule 9(b) passes in both variants
(the off margin is fragile, +4.9%). SGLang Kimi TP8 is layered and GPU-critical (within ±3.5%). The public H2 rows
plus a blis t_frame sweep classify MiniMax TP4 low-c as a t_frame price (≈0.75-1.0 µs, V0's 2.96 over-prices it),
not a MiniMax count error. cw is not 1/clock (published clocks predict cw faster; it is 1.4x slower), so it stays
excluded. Amendment 7 (tokenize term, exp/r4-hostlow) is committed. Waits on exp/r4-moe (stripes + DeepSeek-V4
overlap) and a second step-host family (MiniMax TP8-EP after exp/r4-hostlow's counts). Re-run triage.py
(--no-build reuses the sims memo after a docs-only commit) and fit only when §0 of the report shows "holds".

## DSV4c RESUME (exp/r4-dsv4c; base fork/exp/r4-int 7762be413)

Done (DECODE_GAP §15). Composer: a segment with more than one lane costs at least its launches' SM holds (`motif.Priced.SM`,
`compose.Program.segmentCost`). FlashMLA SM90 sparse decode: the tile scheduler's partition, with 5 blocks of fixed work per
split, and a combine that reads only split requests. DSV4 IX median ITL / TPOT / tput: 14.4 / 10.6 / 12.3 -> 12.5 / 9.8 / 11.1.
No other family moves.

Open:
1. C4 input GEMMs at B <= 16 (28 µs measured, 16 priced): CTA residency. cuBLAS's measured grids are 96 CTAs, and L4 picks 64;
   the CTAs hold an SM each. Next: cuBLAS tile fidelity, then a residency list schedule.
2. FlashMLA C4 per-block rate at large B (about 1.6 µs priced, 3.9 measured).
3. OperatorX attention rows are eager; graph-mode rows would remove the host-spacing caveat.

## SCORECOV RESUME (exp/r4-scorecov, base fork/exp/r4-int cc541e898; no pricing change)

Goal: raise like-for-like coverage of the dev score without weakening it. Each unscored reason ended as (a) expressed,
(b) classified no-effect with a cited source line, or (c) unscorable with the reason recorded. PREREG3 amendment 10 (and
two errata, all before the rescore under the rule) adds the invalid-run exclusion and the run version's renderer default.
- (a) FP8 linear kernel (DSV4, 45 cells): the server log's "Selected <K> for Fp8LinearMethod" is compared with the lowering's
  own rule (`lowering.FP8BlockLinearKernel`, the list order of kernels/linear/__init__.py:528-540); entry `backend.fp8_linear`.
- (a) renderer_num_workers: cells on a release before v0.35.0 state `--renderer-num-workers 1` (default 1 at v0.20.2, v0.21.0,
  v0.22.0, v0.25.1); the micro-batching tokenizer is a recorded version difference (entry `frontend.tokenizer_microbatching`).
- (a) hardware cells: `cells_r4_hw_dev.yaml` parses (split.family, split.stratum declared); `w5/sgl_rows.py` reads B200 nightly
  and weekly rows (gpu_config from the cell's job; weekly logs in r4data/bw-sglang); `w5/sgl_server_args.py` states the B200
  launches (test files byte-identical at the five nightly commits; weekly `command=` lines of jobs 145882332932 and
  150858268300); the three CI cells state their perf-eval recipe. Both cores still refuse most B200 cells (layered not lowered
  on compute capability 10.x, Laguna not in the catalog, GLM-4.6 moe_runner_backend on bf16), so no hardware cell is scored.
- (b) `fuse_minimax_qk_norm`: the pin always applies the same Lamport kernel (rms_norm_tp.py:209-228); `SAFETENSORS_FAST_GPU`: read
  by no vLLM, safetensors, fastsafetensors or PyTorch source (`resolved_facts`, tested; removing the rules re-refuses the cells).
- (c) TRITON_PTXAS_PATH (ptxas 13.x of the image vs Triton's bundled 12.8.93, version in no log), VLLM_DEEP_GEMM_WARMUP=skip
  with warm-up targets (no CI server log), CI MTP acceptance (not recorded by perf-eval), FLASH_ATTN_MLA (#2627), the
  off-tree minimax-m3 build, in_flight above concurrency (5 IX cells; the log mixes in another client), Inkling NVFP4 knobs.
