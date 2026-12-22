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
