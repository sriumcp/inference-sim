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
| W2 | Layered Go core | `substrate/kernel/v2`: interfaces, composer (the expstep evaluator moved), memo framework, the scenario field selecting the pricing model (D4) | — |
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

## W4 RESUME (exp/r4-w4)

Done (vertical slice, gpt-oss-120b on H200, TP 1-8, `pricing: {core: layered}`):
- L6 `engines/vllm/core/lowering/forward.go` (Forward, ForwardRows, HostActions; only for layered pools,
  R10 holds: r10/check_byte_identical.sh and the byte gate pass). L5 roles `op/forward/{misc,attention,linear,
  coll,experts}`; L4 `engines/vllm/kernels/{fa3,allreduce,moe,cache}`, `dispatch/{cublas,ncclsel,rules}`; L3
  `motif/{motifs,gemm,coll,moe,waves}`; assembly `engines/vllm/core/kernelmodel/layered.go`. The engine prices a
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

Session 3 (A9, code analysis, ATTRIBUTION_R4 §8.2b): the Marlin template implies pipe-max overlap (ILP >= 2) and a
stream-K remainder. Pipe-max reproduces the step's 0.668, but both fail the kernel rows at r11a (mxfp4 .069 -> .322 / .080).
Reverted, so no pricing change. Active experts were already sparse in the motif.
Like-for-like (§8.2c): the E896 rows time the same kernel, wrapper and config, in a graph, cold by size. Stop: A9 is not
in the Marlin GEMM price.

Next: (1) A9 needs Marlin MXFP4 kernel rows at the gpt-oss shape (E 128, K 2880, M <= 64), or a code-level reason
why gpt-oss's exec config or split-K differs from the E 384/896 rows. Until then, nothing in Marlin moves.
(2) Host counts from attrib/host_counts_l6.json. (3) Widen by error share. (4) The sampler path, once the score's
sampling knob lands (fork/exp/r4-int and r4-score had nothing new at this session).
