# Layer 2 basis: compiled facts

Growth rule: DESIGN_R4 §2.2.

- Row (`facts.Row`, from `kernelimpls.Implementation`): library, library version, variant,
  target arch (`sm_*`), code hash, toolchain. Every field is required: an empty code hash or
  a compute capability in place of an `sm_*` arch is refused. The reflection test classifies
  every `Implementation` field as identity or not, so a new field must be placed.
- Key (`facts.Key`): the row and the instance (kernel, config) within it.
- Facts (counts only): registers, shared memory, threads, stages, spills, MMA kind (none, wgmma,
  mma.sync, UMMA), main-loop instruction counts by class (MMA, FMA, SFU, LDS, STS, LDG, STG,
  barrier).
- Instance launch parameters: tile (M, N, K), stages, warps, split, algorithm.
- Data: none yet. W4 adds a kernelfacts directory to the registry (data plus a version table),
  extracted on the Mac from shipped binaries and compiled sources (§8.0), with `--check`.
