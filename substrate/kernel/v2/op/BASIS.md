# Layer 5 basis: operators (package op)

Growth rule (DESIGN_R4 §2.2): an entry is added only with (1) a source or compiled-code citation showing the existing basis cannot represent the behaviour, (2) a test at this layer, (3) a row here. A residual alone is never a reason.

| Basis element | Kind | Citation | Test |
|---|---|---|---|
| Kind: GEMM, grouped GEMM, MoE route/dispatch/experts/combine, attention, norm fusion, elementwise, embedding, LM head, sampling, collective, prepare-inputs | closed operator set | DESIGN_R4 §2 L5 | — |
| Keying: by tokens, by requests, by statistics | memo class | DESIGN_R4 §3.2 | compose evaluator tests |
| Stats: requests, tokens, decode/prefill requests and tokens, Σ context, Σ prefill context, max context, Σ CTAs | exact sufficient statistics | DESIGN_R4 §3.2 | — |

Lowerings: none yet (W4).
