# Layer 2 basis: compiled facts

Growth rule: DESIGN_R4 §2.2.

- Key: `kernel_impls` row source hash (`plan.KernelImpl.CodeHash`), arch (compute capability),
  toolchain (`plan.KernelImpl.Toolkit`), and the instance (kernel, config) within the row.
- Facts (counts only): registers, shared memory, threads, stages, spills, MMA kind (none, wgmma,
  mma.sync, UMMA), main-loop instruction counts by class (MMA, FMA, SFU, LDS, STS, LDG, STG,
  barrier).
- Instance launch parameters: tile (M, N, K), stages, warps, split, algorithm.
- Data: none yet. W4 adds a kernelfacts directory to the registry (data plus a version table), extracted in CI
  from compiled sources and shipped binaries, with `--check`.
