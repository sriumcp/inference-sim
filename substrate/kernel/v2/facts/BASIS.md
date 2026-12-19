# Layer 2 basis: compiled facts (package facts)

Growth rule (DESIGN_R4 §2.2): an entry is added only with (1) a source or compiled-code citation showing the existing basis cannot represent the behaviour, (2) a test at this layer, (3) a row here. A residual alone is never a reason.

| Basis element | Kind | Citation | Test |
|---|---|---|---|
| Key (Lib, KernelID, ConfigID, Arch) | key | DESIGN_R4 §2 L2 | — |
| KernelFacts: Regs, Smem, Threads, Stages, Spills | counts | DESIGN_R4 §2 L2 | — |
| MMAKind: none, WGMMA, mma.sync, UMMA | enum | DESIGN_R4 §2 L2 | — |
| InstClass: MMA, FMA, SFU, LDS, STS, LDG, STG, barrier | main-loop counts | DESIGN_R4 §2 L2 | — |

Initial basis; entries gain citations and tests as the CI compile job (W4) produces facts.
