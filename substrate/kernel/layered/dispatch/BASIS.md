# Layer 4 basis: within-backend dispatch

Growth rule: DESIGN_R4 §2.2. Opaque and autotuned choices follow §2.4 (argmin over a candidate
set read from source and binary; a logged choice wins).

- Input: the plan's `KernelImpl` row (the backend and algorithm engine lowering chose), a
  `ProblemDesc` (kind: GEMM, grouped GEMM, attention, elementwise, reduction, collective, scan,
  copy; shape; variant flags) and `Ctx` (arch, graph mode full | piecewise | none, options).
- Output: `KernelChoice` (a `facts.Instance`), constructed only here and in
  `engines/<e>/kernels` (architecture test).
- Rules: none yet. `dispatchtest` is a stand-in for tests.
