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
- cuBLAS bf16 (`cublas`): at M <= 64, the pinned cuBLAS's nvjet heuristic as public H200 timelines
  record it (token tile M rounded to 8, smallest weight tile that fits one wave, clusters up to 4,
  split-K to fill the SMs at > 20 k-blocks a split; `nvjet.go`, DECODE_GAP §16), because the argmin
  at θ cannot see why cuBLAS splits; above, the argmin over round 3's generic space.
- `fimoe/unscaled.go`: FlashInfer's unscaled experts (CUTLASS bf16 and per-tensor FP8, CuTe DSL bf16) run a tactic its
  autotuner measured. The proxy both engines use is the smallest token tile holding an active expert's expected rows.
