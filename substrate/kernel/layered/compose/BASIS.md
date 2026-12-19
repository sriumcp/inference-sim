# Composer basis

- Program: stages (pipeline order) of segments (a plan layer, or a serial host action) of terms
  (lane, resource, class, seconds). Lanes 0-6 are device streams; lane 7 is the host share.
- Step: Σ over stages of Σ over segments of max over lanes of the lane's sum. NoOverlap: the sum
  of every term. Each stage is rounded to the nanosecond once (Layer 1's `theta.Duration`), so the
  stage figures sum exactly (kerneltest.CheckStages). PerResource, PerClass: rounded sums;
  Bottleneck: the resource with the most time.
- Parity with round 3 (`expstep`, max(G, H + chain, update)): bitwise on all 20,964 fixture
  steps, which are one stage of one segment. The forms differ with more than one segment
  (Σ max >= max Σ), which no round-3 fixture has (TestSumOfMaxNotMaxOfSum).
