# Composer basis

- Terms: (channel, lane, resource, class, seconds). Channels: device (lanes 0-7 are streams),
  host, update, serial.
- Structure comes from the plan: a stage is a pipeline stage (`plan.Stages`); a segment is one
  plan layer (its stream lanes overlap within it). Stage = max(Σ segments of max over used
  lanes, Σ host, Σ update) + Σ serial: host and update overlap the stage's whole device time,
  not one segment's. Step = Σ stages. NoOverlap: the sum of every term.
- Streaming and allocation-free: token-count terms are pre-summed per segment (`Sums`), the
  context terms are added each step, and `EstimateInto` reuses the caller's maps.
- Each stage is rounded to the nanosecond once (Layer 1's `theta.Duration`), so the stage
  figures sum exactly (kerneltest.CheckStages). PerResource, PerClass: rounded sums;
  Bottleneck: the resource with the most time.
- Expresses: TBO and DeepEP (micro-batch problems on separate lanes in one segment), shared
  experts beside routed (stream lanes), host-device overlap (host channel), pipeline stages.
- Parity with round 3 (`expstep`, max(G, H + chain, update)): one segment per operator, host on
  the host channel; 20,964 fixture steps within relative 1e-12 (FMA), and the per-segment-host
  form disagrees on most of them (the parity test discriminates).
