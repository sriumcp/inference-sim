# Layer 4 basis: dispatch (package dispatch)

Growth rule (DESIGN_R4 §2.2): an entry is added only with (1) a source or compiled-code citation showing the existing basis cannot represent the behaviour, (2) a test at this layer, (3) a row here. A residual alone is never a reason.

| Basis element | Kind | Citation | Test |
|---|---|---|---|
| ProblemDesc: kind (GEMM, grouped GEMM, attention, elementwise, reduction, collective, scan, copy), Shape, flags | problem | DESIGN_R4 §2.1 | — |
| DispatchCtx: Arch, Options (bits L6 resolves) | context | DESIGN_R4 A1 | — |
| KernelChoice: lib, kernel, config, tile, stages, warps, split, algo | choice | DESIGN_R4 §2.1 | architecture_test.go TestOnlyLayer4ConstructsAKernelChoice |

Libraries: none yet (dispatch/<lib>@<ver>, engines/<e>/kernels; W4).
