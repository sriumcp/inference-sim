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
