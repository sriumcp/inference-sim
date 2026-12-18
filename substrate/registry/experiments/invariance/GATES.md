# Invariant-coefficient PoC: gates, declared before any timing is read

Committed before the experiment opens a single timing column. Changing anything here after
data is read must be a separate commit that says why, and the report must show both.

## Hypothesis
Kernel time = g(phi; theta). theta is keyed by resource family (GPU kernel implementation
family: library + variant; later transport, host, storage, fabric tier) and by nothing else:
never model, engine, engine version or shape. phi (features) may evolve freely but never reads
a timing. Hardware enters only through catalog-stated specs, as features.

## Data
AISimulate (github.com/ai-dynamo/aisimulate) at 8ae6b65801c4993febb3c827a0e68518b20b379e,
cloned outside this repo. No third-party data is committed.

## Splits
- S1 (primary): leave one framework/version collection out, per family (engine drift).
- S2: leave one kernel family out (pooled prior for a new kernel, day one).
- S3: hold out the largest decile of the primary token-count axis (extrapolation).
- S4 (phase 2): leave one SKU out.

## Metric
Per held-out point: |predicted - measured| / measured. Reported per family: median, p90.

## Baseline
Today's registry functional forms (e.g. eff(M) = eps_max*M/(M+M_half) for GEMM; floor + rate
for attention), refitted on exactly the same training split and scored on the same points.

## Pass gates (S1, per family)
- G1: median rel. error <= 1.25 x baseline median.
- G2: p90 rel. error <= 1.5 x baseline p90.
- G3: median rel. error <= 15%.
- Tier: H0 = theta shared across SKUs (goal); H1 = theta per family per SKU (acceptable, reported as weaker).

## Stretch gate (the user's question: can invariance BEAT today?)
- G4: median rel. error < baseline median on S1 for a majority of families.

## Rules of the loop
- A residual is fixed in phi or g, never by adding a theta key. A combined key is a named exception.
- Every phi/g version and its held-out score is logged in ITERATIONS.md; S2/S3 are scored once per version.

## Amendment 1 (after v1 was read): the target is a hardware-tied theta
Reason: the requester clarified the goal: a coefficient set that does not grow with new engines
or kernels, tied to the hardware. Recorded after v1's results were seen, so v1 is scored against
both the original and the amended gates.
- Tier HW (the target): one theta per chip and resource axis (GPU compute / HBM / L2 / launch),
  shared by every kernel family. Everything that distinguishes one kernel from another must come
  from phi, i.e. from code analysis of the kernel (tiles, stages, schedule, cluster, split-K,
  swap-AB, extra passes), never from a fitted per-kernel number.
- Primary split for tier HW: S2 (leave one family out, zero refit). S1 and S3 are also scored.
- Gates for tier HW on S2, per family: G1-G3 as above, against B2 fitted on the held-out family
  itself (the per-kernel refit today's registry needs) -- i.e. HW with no refit vs today with one.
- Per-family theta (the original H0/H1) stays as the fallback tier and is reported as such.

## Amendment 2: what "family" means
The requester confirmed theta per hardware and left "family" to the experiment. A family is a
hardware resource class on one chip, never a piece of software:
- tensor-core MMA throughput per input dtype (bf16, fp8, fp4, ...) and per issue mode the ISA
  exposes (Hopper wgmma vs mma.sync; Blackwell tcgen05), since these are silicon paths;
- HBM bandwidth; L2 capacity and bandwidth; shared-memory bandwidth;
- SM scheduling (CTA launch, wave tail) and kernel launch / graph-replay cost;
- per link tier (NVLink, PCIe, scale-out NIC) bandwidth and latency; host CPU per-op cost.
Which of these a kernel uses, how much, and how it overlaps them is phi, from code analysis.
A coefficient keyed by a kernel, library, engine or version is the fallback tier only.

## Amendment 3: the noise floor is the goal
- G5 (target, tier HW): per family, held-out S1 median <= 1.5 x that family's re-measurement
  floor (ITERATIONS.md: the same shape in another collection, predicted by the others' median).
- Every family that misses G5 is reported with the named missing input that explains the gap
  (an unlowered kernel choice, an unmodelled pass, a protocol effect), not left as residual.
- Public third-party data (kernel-name traces, timing sweeps) may supply phi evidence or extra
  fitting points only with recorded provenance, SKU, library versions and methodology; it is
  never committed.

## Amendment 4: the measurement floor, defined from identical-code pairs
The cross-collection lookup floor (amendment 3) mixes measurement noise with code and protocol
differences between engines. The measurement floor is sigma per point from noise.py: per family
and shape region, the smallest robust spread of log(t_a/t_b) over collection pairs, / sqrt 2
(tight when a pair measured identical code, e.g. vLLM 0.30/0.31). A perfect model's median
|relative error| is ~0.674 sigma: cublas 0.6%, CUTLASS fp8 0.5%, FlashInfer 1.0%, CUTLASS block,
DeepGEMM, Triton, TRT-LLM block 1.2-1.3%; SGLang fp8_scaled_mm 2.8% and TRT-LLM fp8 3.9% are
upper bounds (no identical pair). G5 is evaluated against BOTH floors and both are reported.

## Amendment 5: sealed hold-out for the lowering loop (declared 2026-12-18, before any FPM scoring)
The breadth pass iterates prediction -> diagnosis -> lowering fix. To keep the lowerings
themselves from being fitted to the data:
- A lowering change must be justified by source (cited repo@ref:file:line); a residual only
  says where to look. A gap the code does not explain stays in the error budget as unexplained.
  Every change is logged in ITERATIONS.md with its citation.
- NVIDIA's FPM forward-pass dataset (huggingface nvidia/aisimulate-fpm-dataset @ ab834fc9) is
  SEALED: not used for fitting, diagnosis or any lowering decision until the final step-level
  check, which composes per-op predictions with frozen theta. Its result is reported as is.

## Amendment 6: FPM split into development and sealed hold-out (declared 2026-12-18)
Declared before any FPM row is scored. What has been seen so far: the file list, the parquet
schema, and the first 3 rows of MiniMax-M2.7 vLLM 0.25.1 pure-tp4 (schema check only).
FPM = huggingface nvidia/aisimulate-fpm-dataset @ ab834fc9 (Apache-2.0), H200 slice.
- DEVELOPMENT (unsealed, usable for composition design, diagnosis and fitting):
  MiniMax-M2.7 on vLLM 0.25.1, every parallel mode (pure-tp2/tp4, tep2/tep4, dep2/dep4),
  including its history/ re-measurements.
- SEALED (amendment 5 rules unchanged): every other H200 FPM cell: GLM-5.3-Flash on vLLM 0.31.0
  and SGLang 0.5.20 (tp4, tp8), DeepSeek-V4.1-Flash on SGLang. It tests a new model and a new
  engine at once. Cells may move from sealed to development only by a dated amendment
  declared before that cell is scored.
FPM scoring, fixed now:
- Unit: one FPM row (a forward step; latency_ms is milliseconds; total_prefill_tokens and
  total_kv_read_tokens are summed over the batch).
- Metric: median and p90 |relative error| per (cell, workload_kind) and pooled.
- Step floor: robust spread (1.4826 MAD / sqrt 2) of log latency between the current and the
  history/ re-measurement of the same cell and batch composition, where both exist; reported
  next to every error.
- Baseline: today's BLIS kernel on the same rows (engines/vllm/kerneltests bandprobe, current
  registry coefficients), scored identically.
- Coefficients for the FPM prediction are the kernel-level fit (frozen); any step-level term
  (host, overlap) is a hardware coefficient fitted on DEVELOPMENT rows only.

## Amendment 7: round-3 gates (declared 2026-12-18, before any round-3 scoring)
Kernel level (AISimulate H200, joint fit, same splits and floor as before):
- K1 median |rel err| <= 8% over families whose configuration is readable from code (families
  labelled closed-heuristic, e.g. cuBLAS selection, are reported separately, not exempted silently).
- K2 at least 40 of the scored families within 2x of their noise floor.
- K3 no coefficient at a physical bound in the final fit.
Step level (FPM development cells, amendment 6 scoring):
- S1 decode median |rel err| <= 5% in every development mode; S2 prefill <= 8% in every mode.
- The sealed cells are opened once, at the end of round 3, and reported whatever they show.
End-to-end (BLIS simulator; cells, metrics and floor fixed in e2e/PREREG.md before scoring):
- E1 median |rel err| per metric (TTFT, ITL/TPOT, output throughput) <= 10% on held-out cells.
- E2 every metric compared against today's BLIS on the same cells, and the e2e noise floor from
  repeated runs of the same configuration reported next to every error.
Lowering rule restated: structure comes from code analysis of the exact engine and kernel versions
that produced each measurement; model dimensions come from the catalog graph; pricing uses only the
per-chip coefficients. BLIS's own plan is a cross-check, never the source of structure.

## Amendment 8: admission rule for any new coefficient (declared 2026-12-18)
A coefficient joins theta only if all hold, written down in COEFFICIENTS.md before it is fitted:
1. Physical meaning: it names one hardware rate, latency or capacity (a pipe, a link, a memory,
   a CPU's cost for one defined unit of work), with units, and a datasheet or microbenchmark range
   that bounds it.
2. Keyed to hardware only: its value may differ by GPU SKU, host CPU SKU, NIC, switch or link,
   never by kernel, engine, engine version, model or workload.
3. Not a patch: the residual it would absorb is shown NOT to be a lowering or analysis gap: the
   code path was read at the version that ran, the work counts are complete, and the miss is
   systematic across at least two families or engines that share the hardware resource.
4. Identified: named data constrain it (which rows, which regime); its fitted value lands inside
   the physical range; and the S2 (unseen-family) error does not get worse when it is added.
Failing any of these, the fix belongs in the lowering, or the gap is reported as unexplained.
