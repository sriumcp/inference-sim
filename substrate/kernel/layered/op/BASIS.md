# Layer 5 basis: operators

Growth rule: DESIGN_R4 §2.2.

- Input: one `plan.LoweredLayer` (primitive, shape, kernel row, collective, stage) and the step
  `op.Shape`: tokens, padded tokens (`Batch.PadTokens`), requests, the steady decoders as
  `kernel.DecodeTotals` (count, context total, longest, bounded terms), and the listed requests.
  No per-request decode list: an operator's work is a function of totals (macro-stepping, §3).
- Output: `Problem`s (descriptor, stream, token-count flag), in launch order.
- Operators: none yet. W4 adds the first (dense GEMM, attention) with citations.
