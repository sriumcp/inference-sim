# Layer 6 basis: engine (package program; implementations in engines/<e>)

Growth rule (DESIGN_R4 §2.2): an entry is added only with (1) a source or compiled-code citation showing the existing basis cannot represent the behaviour, (2) a test at this layer, (3) a row here. A residual alone is never a reason.

| Basis element | Kind | Citation | Test |
|---|---|---|---|
| ResolvedConfig: max_num_seqs, max_num_batched_tokens, KV blocks, block size, pinned libraries, dispatch context, settings | resolution | DESIGN_R4 §2 L6a | — |
| Modes: FULL, PIECEWISE, EAGER | execution mode | vLLM CUDAGraphMode | expstep composition |
| Segment (After): series spans; max-plus over segments | composition | step/compose.py price; stepmodel.price_launches_ref | TestMovedEvaluatorIsBitwise |
| Call: operator, multiplicity, modes, device and host segment | step program | DESIGN_R4 §2.1 | — |
| HostAction: segment, θ term, count affine in B | host work by count | step/compose.py (replays t_drv, pyops/chain/update t_pyop) | TestMovedEvaluatorIsBitwise |
| StepInputs: Add/Remove request, State (T, B, mode, stats) | delta interface | DESIGN_R4 §3.2 | — |
