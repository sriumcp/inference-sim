# Round 5 brief: the standing rules every round-5 agent reads first

Experiment-only. Plan and gates: `e2e/PREREG4.md`, `e2e/SEAL_R5.md`; round 4 result: `ROUND4.md`. Read
`CLAUDE.md` too. Results live in commit bodies and the round documents, not here.

## Fixed points

1. **Layered default theta** is `substrate/registry/coefficients/layered/h200-r12m.yaml`, sha256
   `025b4c1f9951db07ef141ea12067705161b49f276510a4289f505c2ed26f8c94`. Name it by sha in every score. A new
   theta is a fit with its own pre-registration, never a side effect.
2. **Upstream base** is `git merge-base origin/main <sha>` (today's BLIS). Compare against that, never
   against a branch tip. `score_all.sh` prints it.
3. **R10**: today's BLIS (the standard core and every non-layered path) is unchanged except approved
   port-fidelity fixes, each listed in `testdata/bytegate/approved_drift.yaml` with its issue.
   `BYTEGATE_PROVENANCE=1 go test -count=1 ./internal/bytegate -run TestStandardCoreMatchesTheUpstreamBase`
   must pass. A new drift needs an issue, a fix on its exp branch, and an `approved_drift` entry.

## Tools (the only ways to score and to gate)

4. Score with `e2e/score_all.sh` only (default cells: `e2e/cells_r5_dev.list`; `--rev <sha>` for a pinned
   commit). It builds a clean snapshot, refreshes the measured rows, runs both cores with `--expect-commit`
   and prints theta sha, upstream base, the scoreboard (margin gate: layered <= 0.8 x standard, or both <= floor)
   and the fast-path report. No hand-rolled `blis score`, no rows copied under /tmp, no ad hoc medians.
5. Gate a merge with `scripts/r5gate.sh` only. Known-acceptable failures are listed in that script and
   nowhere else; anything else blocks the merge. No waiver by a note.

## Method

6. **Timing comes from theta.** No hardcoded delay, constant or per-model fudge in code. Lowering (which
   kernels run, with which shapes, counts and overlap) is read from the pinned engine source and cited:
   file, line and commit (vLLM 3b3ffc97, SGLang 1.0.0 per `stack.json`).
7. **No fitting to absorb a lowering error.** A residual is first localized to its layer (L1 theta, L3 motif,
   L6 lowering, host); fix it where it lives. A theta term moves only through its pre-registered fit.
8. Shared layers (`kernel/layered/{motif,dispatch,op}`) name no model or architecture
   (`internal/repocheck` modelnames). Model behaviour is L6 lowering or catalog data.
9. **Fast by construction (DESIGN_R4 2.9).** A change takes the delta/macro path or is listed in
   `testdata/fastpath/exemptions.yaml` with a reason; the list only shrinks. `blis score` refuses an
   unlisted fallback.
10. **Tests are behavioral**: laws, properties, metamorphic and differential checks, not pinned values; every
    behaviour-change test is mutation-checked (break the code, see it fail, restore) and says so in the commit.
11. **Held-out stays sealed** (`SEAL_R5.md`). No read, fetch, score or fit touches a held-out cell or file;
    `score_all.sh --split heldout` refuses without `--freeze`. Dev-only guards stay on.

## Environment and hygiene

12. Mac only: no GPU, Linux or GitHub Actions. Code analysis, public traces, committed artifacts. OneDrive
    can fail an mmap read (Go build or test): retry once before suspecting the code.
13. Downloads are untrusted: each in a fresh empty directory, scripts kept elsewhere, Python run as
    `~/.cache/blis-invariance/venv/bin/python -I`, paths passed as arguments.
14. Commits carry no internal project, customer or colleague names and no third-party data (derived values
    keep their source URL and commit or sha256). No licence checks; keep provenance.
15. Push only to remote `fork` (sriumcp), branch `exp/r5-*`. Router-fork changes go on branches of
    `inference-sim/llm-d-router`, never a `go.mod` replace. Commit trailer:
    `Co-Authored-By: Claude Opus 5.5 <noreply@anthropic.com>`.

## Checkpoint and report
16. **Checkpoint rule.** After localizing a loss, report before fixing: layer, cells, share of the gap
    explained. Stop if nothing explains at least half the gap; do not start a fix hunt on a quarter.
17. At most 3 Opus agents at once; Sonnet for scoring, merges, gates and inventories. **Report in 15 lines or fewer**: what changed (commit shas), the `score_all.sh` scoreboard delta against
    the base, the `r5gate.sh` summary, what is left. Details go in the commit body.
