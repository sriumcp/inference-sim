# Round 5 plan: complete the H200 story

Goal: on H200, the layered core is fast by construction everywhere and beats today's BLIS with margin on
every source. The evidence must be good enough to publish and to bring to the team for adoption.
Integration branch: `exp/r5-int` (from `exp/r4-int` 185c65abd), pushed to remote `fork`. Router changes go as
branches on `inference-sim/llm-d-router`. Standing rules for every agent: `BRIEF_R5.md`. Protocol:
`e2e/PREREG4.md`, committed before any new data is opened.

## Gates (declared in PREREG4 before data)

| Gate | Statement |
|---|---|
| E2′ (decides) | On held-out, per source × gated metric: layered median \|err\| ≤ 0.8 × standard, or both ≤ the noise floor |
| E1 | Held-out layered median \|err\| ≤ 10% per source × gated metric |
| F1 | Every lowerable family × step kind is under the fast-path laws (work-count flat, zero allocs); every layered dev cell takes the delta path or a listed reason |
| F2 | Layered core CPU ≤ standard core CPU on its bench twins (median); G2 against main still holds |
| R10 | Today's BLIS matches the upstream base except `approved_drift.yaml` |
| Coverage | Each source reports n scored and n refused by reason; a source with fewer than 6 like-for-like held-out cells is reported as uncovered, not passed |

## Phases

| Phase | What | Who | Depends on |
|---|---|---|---|
| 0 | Tooling (`score_all.sh`, `r5gate.sh`, BRIEF_R5, no-model-conditionals check); loss ledger (`LEDGER_R5.md`) from the frozen r4 dev scores; held-out sealing (`SEAL_R5.md`); PREREG4 | Sonnet; PREREG4 is mine | — |
| A | Fast by construction: families derived from the catalog; work-count laws; laws for every step kind (prefill/mixed, chunked, spec verify, PP stages, DP/EP); fast-path check in the rescore; layered bench twins; standard-core laws (tests only) | Sonnet; one Opus check on step kinds | — |
| B | H200 coverage at the pins: ConfigIQ refresh to 9a3f3cc (runtime_args/env_vars); InferenceX agentic SGLang v1.0 and newer vLLM-0.35 runs; SGLang nightly/weekly with server args translated for every role, bs1 included; vLLM CI pin-window commits, acceptance from logs; old-version settings mimicked at the pin where the path still exists, with a stated error bound | Sonnet | 0 (sealing) |
| C | Host cost: host counts derived per measured version; rows that vary the frame/op mix on one host CPU key; a pre-registered residual fit with t_frame and t_tok once rule 9 holds; otherwise a scoped per-CPU host-unit price | one Opus pass | B |
| D | Accuracy in ledger order (expected: gpt-oss decode over-price at batch ≤64; host; throughput before TTFT; Kimi c128 decode; Nemotron SGLang prefill; Marlin TP16-32; GLM/LongCat layered) | Opus, checkpointed, ≤3 at once | 0 (ledger), B for new data |
| E | Freeze; held-out once; ROUND5.md with CIs; a reproducibility pack; a one-page comparison for the team; pre-upstream list (module zip trim, router PR + `-blis.N` tag + re-pin, strip CI run URLs from cubin_facts.yaml, name scan) | Sonnet + me | D meets E2′ on dev with margin |

Phases 0, A and B run in parallel. C and D start as their inputs land.

## Efficiency rules

- Opus runs only on a ledger entry with a stated flip value. It checkpoints after localization (aim ≤80k
  tokens) and stops if nothing explains half the gap. At most 3 Opus agents at once; no resuming an agent
  past ~200k tokens.
- Sonnet does all data, scoring, merging and gate work. Reports are ≤15 lines.
- The inner loop is `score_all.sh` (~1 min). `r5gate.sh` (~20 min) runs once per merge batch, and a batch
  merges when ≥3 branches are ready.
- Stop rule: once E2′ holds on dev with margin on every covered source, start no new investigation; freeze.
