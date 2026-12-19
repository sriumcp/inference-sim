# Layer 4 basis: within-backend dispatch

Growth rule: DESIGN_R4 §2.2. Opaque and autotuned choices follow §2.4 (argmin over a candidate
set read from source and binary; a logged choice wins); open selectors are ported (§2.6.3).

- Input `Query`: the problem's own `facts.Row` (library, version, variant, arch, code hash,
  toolchain), a `ProblemDesc` (kind: GEMM, grouped GEMM, attention, elementwise, reduction,
  collective, scan, copy; `motif.Shape` with variant flags and the collective) and `Ctx`
  (`plan.Launch` of this step, SM budget, options).
- `Env`: the facts and the θ price of a candidate instance, so a chooser can take the argmin
  (`Argmin`: deterministic, ties to the first candidate, an unpriceable candidate an error).
- Output: `KernelChoice` (a `facts.Instance`), constructed only here and in
  `engines/<e>/kernels` (architecture test). Choices are memoized by the complete query.
- Rules: none yet. `dispatchtest` is a stand-in for tests.
