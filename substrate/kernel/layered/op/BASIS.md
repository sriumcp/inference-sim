# Layer 5 basis: operators

Growth rule: DESIGN_R4 §2.2.

- Input: one `plan.LoweredLayer` (primitive, shape, kernel row, collective, stage) and the step
  `op.Counts`/`op.Shape`: tokens, padded tokens (tokens + `PadTokens`), requests, every other
  `Batch` count, this step's launch and launch change, the pass and micro-batch, the steady
  decoders as `kernel.DecodeTotals`, and the listed prefill requests. No per-request decode
  list: operators declare `DecodeBounds` and read totals (§3).
- `Passes`: the drafter passes and micro-batches of a step (L5 declares the micro-batch rule
  and draft passes; the core walks them). `Features`: what plan structure the operators
  handle; anything else is refused.
- `Counts` (token-count problems, memoized by the complete `Counts`) and `Context`
  (decoder-load problems, computed each step; `ContextClass` lets layers with one geometry
  share one computation within a step, never across steps).
- Output: `Problem`s (own row, descriptor, load, stream), in launch order.
- Operators: none yet. W4 adds the first (dense GEMM, attention) with citations.
