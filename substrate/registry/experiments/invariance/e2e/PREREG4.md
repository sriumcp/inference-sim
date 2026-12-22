# PREREG4: round 5 protocol (H200)

Committed before any round-5 data is opened. It is not edited afterwards. A change is an amendment
appended below, dated, stating whether any new data had been seen. PREREG3's rules carry over unless
this file overrides them: like-for-like classification, amendment 10 (invalid runs), the host-fit
rule 9, and amendment M's form. Plan: `../PLAN_R5.md`. Standing agent rules: `../BRIEF_R5.md`.

## 1. Model under test

The layered core at the frozen commit, with its default θ (named by file and sha256 at freeze). Today's
BLIS is the standard core at the same commit, and R10 holds for it: it matches the upstream base
`git merge-base origin/main <commit>` except for the entries in `testdata/bytegate/approved_drift.yaml`.

## 2. Data

- **Dev.** Every round-4 dev cell; every round-4 held-out cell (opened once in round 4, so dev from now
  on); and every new round-5 source not listed under held-out below.
- **Held-out (sealed; identities and hashes in `SEAL_R5.md`).**
  1. InferenceX DeepSeek-V4.1-Flash on vLLM v0.35.0 / H200, the 32 records in SEAL_R5.md, minus record
     449412, which round 4's survey may have exposed. That leaves 31 records.
  2. ConfigIQ revision 9a3f3cc45d7ae846e4613dabc9dcb9a3784a0106: the H200 pairs moonshotai/kimi-k2.5,
     openai/gpt-oss-120b, and both gemma-4-26B-A4B pairs (fp8-dynamic and bf16). The bf16 pair moves to
     held-out with its fp8 sibling, so that no dev work touches that model. This overrides SEAL_R5's
     dev assignment of the bf16 pair, and is decided before any value is opened.
- No held-out value is read before freeze. Metadata (identities, configuration, counts, hashes) may be read.

## 3. Metrics and floors

The gated metrics per source are as in PREREG3: median TTFT, ITL, TPOT and output throughput per GPU for
vLLM sources (InferenceX, vLLM CI, ConfigIQ); TTFT, latency and output throughput for SGLang static-batch
sources. Error is |sim/measured − 1| per cell, and the median is taken over the scored cells of a source.
The floor is the F1 same-commit floor where repeats exist, otherwise F2. A source with no floor is
reported with "no floor", and the floor clause of E2′ cannot pass for it.

## 4. Gates

- **E2′ (decides the round).** On held-out, for each source × gated metric: layered ≤ 0.8 × standard,
  or both ≤ floor.
- **E1.** On held-out, for each source × gated metric: layered ≤ 10%.
- **Coverage.** A held-out source with fewer than 6 like-for-like scored cells is reported as uncovered.
  It neither passes nor fails E2′/E1, and the report states it.
- **F1 (speed by construction).** Every lowerable family × step kind is under the layered fast-path laws
  (work-count flat, zero allocations). Every layered cell in the held-out scoring takes the delta path or
  a reason on the exemption list.
- **F2.** The median CPU of the layered bench twins is ≤ that of the standard twins, and G2 (≥2× main,
  byte-identical outside approved drift) still holds.
- **R10.** As in §1.

## 5. Fitting

θ is fitted only to kernel rows, or to e2e dev rows under a pre-registered amendment, and never to
held-out. Before a host fit, PREREG3 rule 9 must hold (identifiable, and no lowering error above 5% in
host-critical cells). Each fit declares beforehand its terms, rows, loss and bands, and its gates are
chosen before it runs. A lowering change never conditions on a model or architecture name in shared
layers; a repocheck enforces this.

## 6. Freeze and held-out

The freeze record names the commit, the θ file and sha, the cells files and every measured input with
its sha, the scorer commit, and the like-for-like rules. It is committed and pushed before held-out is
scored. Held-out is scored once, with `e2e/score_all.sh --split heldout --freeze <record>`. A run that
fails mechanically before producing a score may be repeated once, and the report says so. Nothing is
tuned after held-out opens.

## 7. Stop rule

Once E2′ holds on dev with margin on every covered source, the round starts no new investigation and
freezes.

## Amendment N (2026-12-21): Marlin block-8 decode form and balanced-routing harness, before any change or rescore

**Why.** Round-5 D1 (gpt-oss decode over-price, LEDGER_R5 #4) localized the error to the experts role. At
every dev decode cell vLLM picks `block_size_m = 8` (`experts/marlin_moe.py:317-319` @3b3ffc97), which runs
`mma_trans`, so a tile's tensor work is 8 rows (`csrc/moe/marlin_moe_wna16/marlin_template.h:270,1144-1146`).
The layered core prices 16. Round-4 A9 rejected the block-8 form only because `TestMarlinRowsHarness`
routes AISimulate's balanced rows binomially, while AISimulate's `balanced_logits`
(`collector/helper.py:2780-2796` @8ae6b658) activates exactly min(E, T·k) experts.

**Changes (lowering and harness; no model-name conditionals).**
1. The harness prices balanced rows with the exact balanced active-expert count. Rows marked as
   power-law keep their own routing.
2. L4 counts block-8 tiles as 8 rows of tensor work wherever the lowered `block_size_m` is 8. The rule comes
   from the vLLM and SGLang selection code; SGLang's own selection is read, not assumed.
3. eps_mma2 alone is refit by Amendment M's procedure, with the same rows, loss and band.

**Gates (unchanged from Amendment M, fixed now).** GM1, GM2 and GM3 as in PREREG3 Amendment M. The GM3
baseline is h200-r12m priced on the corrected harness (change 1 only), so the harness fix is not counted as
a gain. If GM1–GM3 hold and the value is in band, the refit θ becomes the layered default. If not, the
round keeps r12m, and changes 1–2 land only if GM3 holds at the r12m eps_mma2. The e2e dev score is
reported afterwards and is not a gate for this amendment.

## Amendment O (2026-12-21): FA4 sm90 head-dim-512 attention motif, lowering only

D2 found that the d512 motif applies no causal saving to prefill (8k causal priced as a 2k chunk on 32k
context, 1.7× the published rows) and under-prices decode at 128×8.7k by about 17%. The reference is the
H100 "main" (8dd9eae) timings in the vllm-flash-attn #223 PR body. The pin builds 8bfb5666, which runs the
same d512 FP8-KV path. The fix is to the motif's work and traffic counts, not to θ. Its test is checked
against those rows, carried as H100 rows priced at H100 θ-free ratios: the prefill causal/non-causal
ratio and decode scaling in context. A residual uniform under-price of about 25% in the rest of the
Gemma step (LEDGER_R5 #3) is not identified from found data and gets no term.
