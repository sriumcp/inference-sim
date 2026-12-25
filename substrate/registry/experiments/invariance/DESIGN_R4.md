# Round 4 design: a layered, pure-Go step model inside BLIS's latency kernel

Status: revision 2 (2026-12-19). It answers all 37 findings of the independent design review
(§10) and the maintainer's rule R10. The maintainer accepted revision 1's direction and decisions
D1–D4. Revision 2 changes how the design is built, not its direction: it **reuses BLIS's existing
contracts and data instead of adding parallel ones**, and it leaves today's BLIS scoring untouched.

Revision 2.7 (2026-12-20) adds §2.9, *fast by construction*: the layered core's per-step cost is a
rule of the design, held by tests, not a property of today's operators.

## 0. Requirements

| # | Requirement |
|---|---|
| R1 | No Python when `blis` is built or run. No pre-build step: `blis run`/`replay` need only the binary, the catalog and the registry. |
| R2 | The lowering, pricing and scoring of the layered core exist once, in Go. Python may call Go (to fit θ) but never re-implements it. BLIS's existing development-time generators (`regen.py`, `gen_surface.py`, `derive_graph.py`, …) stay: their outputs are committed data, checked in CI by `--check`, and are never needed to build or run `blis`. |
| R3 | Only θ is fitted. Every other quantity comes from code analysis, or is extracted mechanically from source or compiled binaries. |
| R4 | Timing comes only from θ. Lowering yields only counts, bytes, FLOPs, chains, waves and structure. There are no hardcoded delays (§2.3). |
| R5 | Separation of concerns: one owner per responsibility (§4). A change of one kind touches one layer. |
| R6 | Maximal reuse: build on BLIS's contracts, catalog, engine lowering, kernel_impls tables, oracle, memo machinery and skills. Never duplicate them. |
| R7 | Speed: price lazily, memoize exact pure functions, share immutable tables, and keep per-step work proportional to what changed (§6). |
| R8 | Correctness: every layer is tested against its own ground truth. INV-6 determinism and INV-13 run/replay parity hold. The layered core passes `contracts/conformance/kerneltest`. |
| R9 | macOS-only development, with no GPU and no Linux machine. Compiled facts, binary extraction and Linux-only tests run in GitHub Actions. Measurements come from public sources. |
| **R10** | **Today's BLIS is untouched in what it computes** (maintainer, 2026-12-19). Its pricing, its coefficients and its outputs stay exactly as they are. Speed changes to today's BLIS are allowed only when they are byte-identical. The layered core's θ lives in its **own registry namespace** and never edits today's coefficient files. Every shared structure the layered core extends (catalog schema, `PoolPlan`, `kernel_impls`) is extended **additively**. A test proves today's Results are byte-identical before and after each such extension. |

## 1. Shape of the solution

BLIS already has the pipeline this design needs:

```
scenario ─▶ engine lowering (vllm-engine/core/lower, sglang-engine/lower) ─▶ plan.PoolPlan
         ─▶ latency kernel (substrate/kernel, contract substrate/contracts/kernel) ─▶ StepEstimate
```

Round 4 adds a **second step-pricing core** behind the same `Kernel` contract, selected per
deployment (D4). It consumes the same `PoolPlan`, `Batch` and decode totals, and it emits the same
`StepEstimate`. Today's core and its coefficients are not modified (R10). The new core is the
layered model: hardware-pinned θ, plus lowering by code analysis.

## 2. Layers, mapped onto BLIS

| L | Layer | Built on (existing, read-only for today's core) | Added for the layered core | Ground truth (and where it runs) |
|---|---|---|---|---|
| 1 | **Hardware and θ** | `catalog/hardware/*.yaml` (`hardware.Chip`, `FieldProvenance`, `chip_family.go`); `catalog/networks/*.yaml`; the registry's `coefficient.Entry` format (`Units`, `Method`, `Scope`) | Additive schema fields the motifs need (clocks, smem and registers per SM, L2, pipe rates per dtype), via SUB-2 and schemagen. **θ as entries in a separate namespace**, `registry/coefficients/layered/`, scoped `Hardware` (GPU), `Fabric` (network class) or `HostCPU` | Spec citations; held-out kernel rows (Mac) |
| 2 | **Compiled facts** | `kernel_impls.json` rows and their `hash_inputs` | Per row and config: registers, smem, threads, stages, spills, MMA kind, main-loop instruction counts. Keyed by the row's source hash, arch and **toolchain** (CUDA, ptxas, flags). Stored as data in `registry/kernelfacts/` with a version table, not as Go packages | CI extraction from compiled sources **and from shipped binaries** (`cuobjdump`/`nvdisasm` on cuBLAS/cuBLASLt, NCCL, FlashInfer and sgl-kernel wheels). `--check` in CI. Committed, so a Mac sees them without CI |
| 3 | **Kernel cost** | — | **Motifs** → the work vector x. Price = max over regimes of x·w(θ) (round 3's form) | Kernel measurements (Mac, `blis score kernels`) |
| 4 | **Within-backend dispatch** | Engine lowering picks the **backend and algorithm** (`attention_backend.go`, `collectives.go`, all2all) | Only what the library picks *below* the backend the plan names: tile, split, stages, config. Rules from source; tables (tuned configs) extracted with provenance. **Opaque or autotuned choices** (§2.4) | Library source; the CI trace tier (§8.2) |
| 5 | **Operators** | `PoolPlan` layers, MoE, collectives, launches | Shape arithmetic from the plan's ops to problem descriptors | Shape tests (Mac) |
| 6 | **Engine** | Engine lowering → `PoolPlan` (KV groups, `KVBudget`, tiers, graphs, drafts, host, MoE, collectives, stages, microbatch, launches, `KernelImpl`); `fields.json`/`surface.json`; oracle | Additive `PoolPlan` fields: **host-action counts** and **stage/segment structure**, under the experimental-contract rule (`substrate/tools/prcheck/apidiff.go`). Today's core ignores them. No separate `Resolve`: resolution stays in engine lowering | Oracle (scheduling, CI); trace tier (op sequence, CI); step data at the pin |
| 7 | **Model** | `catalog/models/*/graph.yaml` | — | Catalog validators |

The **composer** is engine-neutral. It evaluates a plan's stages and segments in order: for each
layer or stage it takes the max over the overlapping streams, then sums the stages
(Σ over stages of max over streams, not max over streams of Σ). Host terms are added where the plan
says the host is serial. It fills the whole `StepEstimate`: `Overlap`/`NoOverlap`, `Bottleneck`,
`PerResource`, `PerClass` and `Stages`, with exact pipeline-parallel stage sums. It is the round-3
Go evaluator, corrected and generalized.

### 2.1 Interfaces (Go)

```
L1  hardware.Chip (extended) ; theta = layered registry entries by Scope
L2  facts.Facts(Key{Row{library, version, variant, arch sm_*, code hash, toolchain}, kernel, config}) -> KernelFacts   // data
L3  motif.Cost(choice, Shape, Load, KernelFacts, Env{chip, fabric, SMs}) -> Work ; Price(Work, Env, θ view) -> priced terms
L4  dispatch.Choose(Query{own Row, ProblemDesc, Ctx{this step's plan.Launch, SMs, options}}, Env{facts, price}) -> KernelChoice
L5  op: Passes, Counts(layer, step counts) and Context(layer, step shape) -> []Problem{own Row, desc, load, stream}
L6  engine lowering -> plan.PoolPlan (additively extended)                // existing
in  kernel.Batch, DecodeTotals, DecodeBound, delta.Steady                  // existing
out kernel.StepEstimate                                                    // existing
```

Each layer calls only the layer below. Engine-specific vocabulary stays in `engine-dir/`: the plan
carries neutral names (e.g. graph mode = `full | piecewise | none`). Engine-owned kernels (vLLM's
Triton fused MoE, custom all-reduce; sgl-kernel) have their L2/L4 data and rules under
`engine-dir/<e>/kernels/`.

### 2.2 Growth rules

A layer's basis (its interface types, work-vector terms, motif set, problem descriptor, plan
vocabulary, schema fields) grows only with a source or binary citation, a test at that layer, and
an entry in the layer's `BASIS.md`. A new work-vector term is a θ change, so amendment 8 applies.

### 2.3 Where time comes from

1. Every second in a layered-core price is a work-vector term multiplied by a θ entry. No time
   constant exists in the **layered core's pricing-path packages** (L2–L5, the composer, and the
   plan fields it reads). An AST test over exactly those packages enforces it.
2. **θ fitting.** The primary θ is fitted on **kernel rows only**. Step and e2e data are used for
   validation and for residual attribution. A joint fit including step or e2e training rows is
   allowed only as a declared secondary analysis, and only if every host θ term passes the
   **invariance test**: fit on library or engine version *a*, score on *b*, and on both engines,
   with no degradation. This keeps θ hardware-only: a host term that absorbs an engine-layer error
   fails invariance. Likelihoods and weights are declared before any fit.
3. Residuals are traced to the layer that is wrong and fixed there (§8.3). A fix that holds at its
   layer but worsens the layers above is a compensating error and is not kept.

### 2.4 Opaque and autotuned dispatch

Some choices cannot be read from source: cuBLAS/cuBLASLt heuristics, Triton `@autotune`, the
FlashInfer autotuner, and NCCL tuner plugins. The rule:
1. The **candidate set** comes from what can be read: tuning tables and configs in source; the
   kernel names and resource facts in the shipped binary (L2 extraction); documented heuristics.
2. The choice is modelled as **argmin over the candidate set of the price at θ**, which is what an
   autotuner does by construction. The rule is declared per library in `BASIS.md` and tested at
   kernel level: the chosen candidate's predicted time against the measured row.
3. Where an engine logs or caches its tuning result (e.g. tuned-config files), the logged choice
   wins over the argmin.

### 2.5 Layering rules, enforced by tests (revision 2.1)

1. **Library versions come from engine version.** The kernel libraries a release ships, and their
   versions, are resolved in engine lowering (L6) from the engine's own pins:
   - `requirements/*.txt`;
   - cmake `GIT_TAG`s (vllm-flash-attn, CUTLASS, DeepGEMM);
   - the PyTorch pin, which fixes the cuBLAS/cuDNN/NCCL/Triton wheels;
   - for SGLang, `sgl-kernel`.

   Each pin is cited `file:line@commit`. A deployment that departs from the official image states
   it in the scenario. `kernel_impls` rows marked `pinned: false` are **measurement provenance
   only**. Their data counts for the pinned release only where the row's source hash equals the
   pinned row's.
2. **L2 completeness.** Every launch in a lowered step must resolve to a `kernel_impls` row: library,
   version, primitive, variant, arch, source hash, selection site. Primitives to cover:
   - attention;
   - dense and quantized linear GEMM;
   - MoE;
   - all-reduce, all-gather, all-to-all;
   - norm, rotary, activation;
   - sampling;
   - KV-cache write.

   Opaque libraries (cuBLAS, NCCL) are rows with a binary-derived candidate set (§2.4). A test lowers
   every catalog model at each pinned engine release and fails on an unresolved launch. Pricing by
   work type alone is allowed only for launches listed in `BASIS.md` (L2) with a reason and an issue.
3. **Key completeness.** Each layer's memo and fact key holds every input that layer reads, and
   nothing it doesn't read:
   - L1 keys hold no model or engine names;
   - L2 keys are source hash × arch × toolchain;
   - L5 keys hold no engine version;
   - L6 holds no time.

   A test perturbs each input a layer reads and checks that the key changes. A second test perturbs
   inputs the layer must not read and checks that the key is unchanged.
4. **Churn budget.** A script (`layering_budget`) classifies a diff by the layers it touches. The
   change kind is declared in the commit or PR. A diff that exceeds its kind's budget fails.

   | Change kind | Layers it may touch |
   |---|---|
   | New model | L7, plus L5 only for a new operator with a citation |
   | Engine upgrade | L6, plus L2/L4 rows whose source hash changed |
   | New GPU | L1, L2, plus L3 only for new instruction classes |
   | Residual fix | the layer the attribution (§8.3) names |
5. **Independent review gate.** Before a layer's first consumer builds on it, a reviewer that has not
   seen the author's reasoning audits it against this document for four things: duplicated
   structures, layer leaks, incomplete keys, unexplained constants.

### 2.6 Source authority for lowering (revision 2.2)

Each lowering fact is taken from the source that decides it.
- **Source code gives the function:** how a choice depends on shape and config, so it covers shapes
  nobody measured.
- **The pinned artifact gives the value:** what the toolchain actually produced.
- **An execution trace confirms** which kernel actually ran.

When two sources disagree, the one closer to execution wins. The disagreement is filed as a failing
test at that layer, never averaged away.

| Fact | Authoritative source | Supporting sources | Not enough on its own |
|---|---|---|---|
| Engine config, scheduling, step structure (L6) | Engine Python source at the pin (`file:line@commit`) | Oracle conformance (CI); public run logs | Docs and blog posts |
| Op sequence of a forward pass (L5/L6) | Engine model code at the pin plus `graph.yaml` | CI trace tier: meta-device forward (§8.2) | HF `config.json` alone |
| Which backend and kernel family run (L6/L4) | Engine selection code plus library dispatch source (FlashInfer `plan`, CUTLASS heuristics, Triton tuned-config JSON in the engine tree) | Public profiler traces (kernel names) at or near the pin | Kernel names alone (no shape rule) |
| Collective algorithm and protocol (NCCL) | **NCCL source** (`src/graph/tuning.cc`, `src/enqueue.cc`): the tuner's cost model and selection are open, so this is code analysis rather than an argmin | `NCCL_DEBUG=INFO` logs in public runs | Bandwidth tables |
| Tile/stage/warp config of compiled kernels (L2/L4) | Kernel **source and its template instantiation list** (CUTLASS/CuTe params; FlashInfer JIT generator and its `jinja` templates; Triton `@triton.jit` source plus config) | Compiler source, to map parameters to code: **Triton's compiler** (pipeliner, `num_stages`/`num_warps` lowering) and LLVM NVPTX, both open | SASS alone (semantics lost) |
| Registers, smem, spills, instruction mix, MMA kind (L2) | **Artifact compiled by the pinned toolchain:** shipped `.so`/cubin for AOT kernels; for JIT kernels (Triton, FlashInfer JIT), **compiled in CI with the pinned Triton/nvcc/ptxas for the target arch, with no GPU needed** | `cuobjdump --dump-resource-usage`, `nvdisasm` | Source-level estimates |
| cuBLAS/cuBLASLt kernel choice (closed) | Binary candidate set (kernel names and resources in the shipped library) plus argmin at θ (§2.4) | Public traces naming the cuBLAS kernel per shape; validated per shape at kernel level | Assumed "best tile" |
| Library versions (L6) | Engine pins (§2.5.1) | The official image's manifest | `pip freeze` of an unknown image |
| Hardware rates and sizes (L1, specs) | Vendor architecture docs and whitepapers, with citations | Microbenchmark papers | Marketing peak numbers |
| Time (L1 θ) | Fit on kernel rows (§2.3) | — | Any constant in code |

Rules:
1. **What we read is written down.** Every L2/L4/L6 fact records its source with commit or sha256,
   and records whether it was read from source, compiled in CI, or extracted from a binary.
2. **Compile instead of guessing.** A JIT kernel's L2 facts come from compiling it with the pinned
   compiler, never from reading its source. A kernel's tiling semantics come from its source and
   template parameters, never from reverse-engineering SASS.
3. **Use open selection code.** Where a selection mechanism is open-source (NCCL tuner, FlashInfer
   planner, CUTLASS heuristics, Triton tuned configs), it is ported as code analysis. The argmin
   rule (§2.4) is only for truly closed ones (cuBLAS/cuBLASLt heuristics).
4. **Disagreement is a defect.** If a public trace shows a kernel that our L4 selection does not
   predict, that is a failing test at L4. It is never tuned around in θ.
5. **GPU traces are found, never generated.** Kernel-level execution traces (nsys, torch profiler,
   `NCCL_DEBUG` logs, kernel names in benchmark metadata) come only from published, authoritative
   runs: engine CI artifacts, InferenceX, AISimulate collections, and vendor or engine-team
   publications. Each is cited by URL plus commit or sha256 and is matched to the pin within a
   declared window. We never run GPU traces on the Mac or in CI. The CI "trace tier" (§8.2) is a
   CPU-only meta-device forward that records the op sequence. It launches no kernels.

### 2.7 Interpolation (revision 2.4, maintainer-allowed; accuracy is the test)

Interpolation is allowed where it is the most accurate principled choice. Three places:

1. **Engine-defined lookup (L4/L6): port the engine's rule, not ours.** Where the engine itself does
   a nearest-key or bucketed lookup, we port that lookup exactly. Examples:
   - fused-MoE tuned-config JSON keyed by M;
   - CUDA-graph capture sizes;
   - FlashInfer planner buckets.

   Interpolating there would be a fidelity bug.
2. **Measured kernel surfaces (L3, timing).**
   - **What it is:** a per-kernel correction surface fitted to measured kernel rows, interpolated
     over the problem's shape coordinates.
   - **Form:** multiplicative on the θ-model price, monotone, log-space, piecewise-linear over a
     declared grid.
   - **Key:** only by the L2 identity (library, version, variant, arch, code hash, toolchain) and the
     hardware. Never by model or engine name, so it is reused wherever that exact kernel runs.
   - **Where it applies:** only inside the convex hull of measured shapes. Outside the hull the θ
     model stands alone, and Trust says which applied.
   - **Admission:** a surface is admitted only if leave-one-shape-out cross-validation on its kernel
     rows beats the θ model alone, with the gate declared in PREREG before the fit.
   - **Never on e2e data:** step and e2e residuals are never interpolated. They are attributed to a
     layer (§8.3).
   - It is stored as registry data in the layered namespace, with provenance to each measured row.
3. **Run-time memo interpolation (speed).** The memo may price a smooth-in-shape problem (for
   example attention cost over context length) on a declared grid and interpolate between grid
   points. Conditions:
   - the bound on interpolation error is measured and declared per problem kind;
   - results stay deterministic, because the grid is fixed by the problem kind, not by history;
   - it applies only where the measured error is below 0.1% of step time.

   Exact pricing remains the reference: the memo-on vs memo-off test compares the two within the
   declared bound.

Any interpolation must improve held-out accuracy at its own level and must not worsen the levels
above (§2.3.3). Otherwise it is removed.

### 2.8 Amendments from the W2 review (W2b; reviews/W2_REVIEW.md)

Each amendment states what changed in the design and why. The code and its tests carry the rest.

1. **Shared memo tables (§6, findings 13/14).** Keys arrive at run time (a new padded count, a new
   draw), so a table cannot be filled before the run. `memo.Shared` is a read-mostly table filled
   lazily under a lock, shared by `Clone` and every DP rank; a first stored value is never
   replaced, so fill order cannot change a price. `memo.Frozen` remains for keys known up front.
2. **NVLS (finding 10).** NVLS is a chip capability (θ `nvls_bw`) and an L4 algorithm choice, not a
   plan field. `motif.Collective.NVLS` is set by L4; the plan states only the group and bytes.
3. **Passes and micro-batching are L5's (findings 5, 9).** The engine's rule for when to
   micro-batch (two-batch overlap's token threshold) and how many drafter passes a step runs is
   lowering knowledge, so L5 declares it (`Passes`); the core walks what it declares and refuses
   plan structure (drafter layers, micro-batching, launch changes, tails) whose operators do not
   declare it (`Features`), naming layer 5.
4. **Context classes (§3, §6).** Attention is still not memoized across steps. Within one step,
   layers whose decoder-load problems are identical (one geometry) share one computation
   (`ContextClass`); the class is per pass and micro-batch, keyed by a fixed stride.
5. **Surface trust (§2.7.2).** `kernel.Trust` has no "surface applied" flag; a step's Trust is the
   worse of θ's (over the terms read) and each applied surface's, so an applied surface shows.
6. **The update channel (finding 9).** The composer has a channel for host work that overlaps a
   whole stage (round 3's update); no plan field produces it until W4 adds `InFlight` host
   actions additively.
7. **Bounds of the wrapper (finding 2).** The wrapper's `DecodeBounds` is today's then the
   layered core's, and steady decoders arrive as totals only when both cores allow it; each core
   reads its own slice of `Decodes.Bounded`.
8. **The MoE draw is a step input (finding 11).** `Batch.ExpertRankTokens` (the drawn tokens on
   the busiest expert rank) is drawn upstream from a named stream (DEV-6); zero is even load.
   Pricing never draws, so a price is a function of its batch. Today's core does not read it.
9. **Dispatch argmin (findings 6, 7).** `dispatch.Env` prices a candidate instance for a load-free
   problem so a chooser can take §2.4's argmin; decoder-load problems are priced at the
   chosen instance. Choices are memoized by the complete query (row, descriptor, context).
10. **Composer parity tolerance (finding 23).** Parity with round 3 is relative 1e-12, not bitwise:
    summing per-operator segments reassociates floating-point sums (and FMA may fuse). The
    parity test also requires the per-segment-host form to fail, so it discriminates.
11. **Grids (§2.7.3).** A grid is declared per problem kind with its error bound; with the memo
    off, pricing is exact, and the cross-build test asserts the bound, not equality.

### 2.9 Fast by construction (revision 2.7)

The layered core prices every step of a run, so its per-step cost is a design rule, not an
optimisation left to each operator. Six rules, each held by a test that fails on its violation:

1. **Sufficient statistics.** Every L5 operator prices decoders from their sufficient
   statistics only: their count, the sum of their contexts, the longest context, and, for a context
   cost that is nonlinear in a request's context (a window, a top-k over compressed records), the
   `Bounded` sums over the buckets the operators declare (`kernel.DecodeBound`). Listed one-token
   decodes are folded into the same totals before any operator sees them, so a decoder prices the
   same listed or stated as totals, to the bit.
2. **No per-request rows for decoders.** No operator reads a decoder's row (`op.Shape.Prefill`
   holds only the requests that are not one-token decodes). A cost that needs more than the totals
   declares a bucket; it never walks the decoders.
3. **`op.Lowerer.DecodeBounds` returns ok=true.** Returning false is a design violation, not a
   fallback: `layered.New` refuses such operators naming Layer 5, and there is no per-request
   pricing path to fall back to. A batch stating verify-width totals (`DecodeTotals.Width`,
   `Rows`, `Draft`) is refused naming Layer 5 until the operators lower drafters.
4. **O(#ops + #buckets) per step.** Pricing a steady step costs time proportional to the
   operators and the declared buckets, independent of the number of decoders and of their
   contexts.
5. **Memoized and allocation-free.** A step's token-count terms are a pure function of `op.Counts`
   (which carries no context) and are built once per counts (a bounded table and `memo.Last`); context
   problems are priced from the totals each step into reused scratch. A steady step allocates
   nothing. A step asked again (its time, then its classes, then its stages) is answered without work.
6. **A mixed step costs the plan's distinct problems, and each question once.** A step that processes
   a prompt has token counts of its own, so its token terms are built anew. Four things bound that:
   entries whose counts are always equal (`op.TokenClasser`) are lowered and priced once a step,
   whatever the model's depth; what a row fixes (its rule, its configurations' facts, a communicator's
   tuning model) is asked once a core; an argmin prices in full only the candidates that may win
   (`dispatch.BoundEnv`: those a lower bound shows dearer, at this M or over its whole range of M, are
   passed over, with ties and errors as before); and every table is bounded. None changes a
   prediction: a bound only skips what cannot win, and sums are replayed in the plan's order.

| Rule | Enforcing tests |
|---|---|
| 1 | `TestDecodersPriceTheSameListedOrAsTotals` (stand-ins); `TestTotalsPriceAsListedOnEveryLoweredFamily` (`internal/layeredfast`, every family `lowerForward` lowers, random batches) |
| 2, 4 | `TestSteadyStepCostIsFlatInDecodersAndContext` (stand-ins, 64 layers) and `TestSteadyStepWorkIsFlatOnEveryLoweredFamily` (every catalog model the engine lowers, derived, not listed; SGLang: `TestSGLangSteadyStepLawsOnEveryLoweredFamily`): the work a steady step does (`layered.Work`: context visits, lowerings, problems priced, buckets summed, terms added, token-count builds) is counted at 1 to 1024 decoders and 2 to 130k context, contexts fixed, growing, and new every step, and is bounded by the plan's structure at every batch; `TestSteadyStepWallClockBackstopOnEveryLoweredFamily` times 8 x 1k against 800 x 100k interleaved with a reference workload, bound 4x (a backstop, ratios only) |
| 3 | `TestEveryLowererPricesDecodersFromTotals` (every type under `substrate/kernel/layered` declaring `DecodeBounds`, found by reading the source), `TestOperatorsThatCannotPriceTotalsAreRefused`, `TestEveryLoweredFamilyPricesDecodersFromTotals`, `TestEveryLoweredArchitectureHasALowerableFamily` (a lowered architecture fails until a catalog model of it opens), `TestEveryCatalogGraphLowersOrIsRefusedWithAReason` (every catalog graph lowers or carries its typed refusal), `TestEveryBatchFieldReachesExactlyTheKeysThatReadIt` (verify-width fields refused) |
| 5 | `TestSteadyStepsAreMemoizedAndAllocationFree` (one token-count build over 500 growing steps; zero allocations), `TestASteadyStepAllocatesNothing`, `TestSteadyStepAllocatesNothingOnEveryLoweredFamily`, `TestAStepAskedAgainCostsNothingAndNeverAnswersForAnother` |
| 6 | `TestMixedPriceIsAFunctionOfTheStepOnEveryLoweredFamily` (random mixed steps priced to the bit whatever came before, asked twice, slices reused), `TestMixedStepCostOnEveryLoweredFamily` (classes lowered, allocations and memory held, bounded), `TestClonesPriceMixedStepsConcurrently`, the same laws in `TestSGLangSteadyStepLawsOnEveryLoweredFamily`; `TestMixedStepWorkIsFlatInDecoders`; for the bounds, `TestABoundedArgminChoosesAsAFullOne`, `TestPriceBoundsHoldAtEveryMOfARange` |

Each test is mutation-checked: a per-decoder walk in the core, a bypassed step memo, a per-step
allocation, an off-by-one fold of a listed decode, a Lowerer declaring false, a dropped refusal
and an unlisted Lowerer type each fail one of them. In the coverage gate
(`TestEveryScenarioRunsFastOrIsListed`), the exemption list for `pricing: {core: layered}`
scenarios is empty.

The standard core's per-step laws (substrate/kernel/standard_fast_test.go) hold it to the same two measures as a shrink-only known list: its steady decode step is flat in work on every catalog model (two Llama-4 models cannot state decoders as totals), and allocates 2 times a step (the PerClass map) where the layered core allocates none.

A steady step whose contexts change every step costs more than one whose contexts repeat
(DeepSeek-V4 on `exp/r4-w4c`: about 2 µs at fixed contexts, 4.5–5 µs growing, at 8 x 1k and
800 x 100k alike, so rule 4 holds). On that branch the difference is its cross-step context memo
(`keyedTerms`, keyed by what the class's context problems read): it hits only when contexts repeat;
when they grow every step it misses each step, and the step pays the exact attention pricing of §3
once per context class (about a third of the step) plus allocations (a new terms slice per
miss, and the table remade when full), which breaks rule 5. The fix, when that branch merges, is to
keep the missed terms in the core's scratch instead of a new slice and to hold the table's storage;
the memo cannot make growing steps cheaper than one exact pricing per class, which is the floor.

## 3. Step inputs and exactness

- The layered core consumes the existing `Batch` (`Decodes`, `PadTokens`) and the exact
  whole-number `DecodeTotals`/`DecodeBound`s with their 2^53 bit-exactness proof. With the delta
  capability it consumes `Steady`. Motifs declare `DecodeBound`s; nothing new is invented.
- **Attention is not memoized.** It is computed each step from the totals and bounds, at a cost
  proportional to the number of bounds, not to the number of requests or tokens.
- **Maxima** (e.g. the longest chain) come from `Batch.Decodes`' maintained longest, or from a
  multiset, never from a value that cannot be updated on removal.
- **MoE routing balance:** the plan states the routing model. Per-expert loads are drawn from a
  named stream (DEV-6), prefix-consistent, and the memo key includes the **drawn load statistic**
  the cost depends on (e.g. max tokens per rank, exact). Memo on and memo off give identical
  results, and the existing memo-transparency test proves it.
- **CUDA-graph padding:** T is padded with `Batch.PadTokens` and the plan's capture sizes. The graph
  mode is part of dispatch `Ctx`, because it changes split choices.

## 4. Ownership of every responsibility (layered core)

| Responsibility | Owner |
|---|---|
| Backend and algorithm choice (attention backend, collective algorithm, all2all) | L6 engine lowering (existing) |
| Tile, split, stages and config within a backend | L4 |
| KV capacity, KV budget, fixed and sequence bytes | L6 lowering → `PoolPlan.KVBudget`; `Kernel.FixedBytes` and friends (existing). One owner: the plan. |
| Host actions (framework ops, graph replay, synchronizations, tokenizer, admission) | Counts: L6 (plan). Time: θ `HostCPU` terms. |
| Stream overlap, two-batch overlap, DeepEP overlap, pipeline stages | Structure: L6 (plan stages and segments). Arithmetic: the composer. |
| MoE routing balance | Routing model: plan. Draws: named stream. Cost: L3 via the drawn statistic. |
| Speculative decoding (drafter passes, adaptive verification) | Passes: plan `Drafts` (existing). Acceptance: a scenario or workload input recorded in the Result. |
| LoRA | Plan adapter ops → L5 shapes → L4 (punica/sgmv kernels) |
| Encoders, vision towers | Plan stages → L5 |
| DP rank views and dummy batches | L6 (existing `dprankviews.go`), with its counts in the plan |
| Prefix cache | The engine's scheduler (existing); not pricing |
| KV offload tiers, P/D transfer, per-token overheads | Today's implementations in round 4 (§5); moved onto layered θ `Fabric`/`HostCPU` terms in a later round |
| Provenance of a run | `Provenance()`, `[]CoefficientOrigin`, `StepEstimate.Trust` (existing). An unfitted GPU reports trust "assumed", rank 7. |

## 5. The `Kernel` contract

| Method | When the layered core is selected (round 4) |
|---|---|
| `StepTime`, `StepEstimate` | The layered core |
| `FixedBytes`, `SequenceFixedBytes`, `SequenceVariableBytes` | Today's (memory accounting, not time) |
| `TierTime`, `PDTransferTime`, `AdmissionOverhead`, `OutputTokenOverhead`, `CompletionOverhead`, `Demand` | Today's, called unchanged. The Result's provenance says so. A later round prices them from layered θ. |
| `Provenance`, `Resolved` | Today's, plus the layered core's θ entries and facts |

The layered core passes `kerneltest` on its own. **Selection (D4):** an optional deployment field
in the scenario, `pricing: {core: layered}`. Its documented default is today's core, so existing
scenarios and their Results are unchanged (R10). It is regenerated through schemagen (X1/SUB-2)
and recorded in the Result.

## 6. Speed

- Token-count operators: memo per (op, every step count, launch, drawn statistic), in **shared
  tables** across instances and DP ranks (filled lazily, read-mostly; `Clone` shares them; §2.8.1).
- Dispatch and cost: maps keyed by value structs, shared the same way.
- Attention: direct computation from bounds (§3).
- Per-step work is proportional to what changed (`Steady` deltas), plus the number of bounds and
  stages. This is the honest bound: when every decoder advances, a capped term still costs O(B)
  unless its bound form is closed. Motifs prefer closed bound forms.
- Built behind the existing `blis_nomemo` tag, so the memo-transparency contract test covers it.
- BLIS core speed (gate G2) comes from workstream W1, byte-identical (R10). The layered core's
  target is: no slower than today's core per step.

## 7. Development methodology

Every workflow is a checklist. Each step has a pass/fail check and the place it runs. The skills
`onboard-model`, `blis-vllm-upgrade` and `blis-sglang-upgrade` are **extended** with the layered
steps; their existing steps for today's core are unchanged (workstream W8).

### 7.1 New model
1. Catalog graph (existing skill). ✔ catalog validators (Mac)
2. `blis` constructs the deployment with the layered core for every engine that serves it. An
   unmapped op or a missing fact refuses, naming the layer. ✔ construction test (Mac)
3. New computation → L5 op, L3 motif, L4 rule, L2 facts (CI extraction). ✔ kernel rows if public
   data exist (Mac); the trace tier shows the op sequence matches (CI)
4. Step and e2e cells if data exist. ✔ `blis score` (Mac)

### 7.2 vLLM upgrade (all models)
Existing skill (oracle tiers at zero mismatches, golden-reviewed trailers, a stratified sample,
port-then-refit DEV-12 for today's core, upgrade report, Tier C), plus, for the layered core:
1. `kernel_impls` regen. ✔ `regen.py --check` (CI)
2. For each changed `kernel_impls` row: facts re-extracted, and L4 rules and tables diffed.
   ✔ facts `--check` (CI); dispatch unit tests (Mac)
3. Motif change only if a kernel's structure changed (cited). ✔ kernel rows (Mac)
4. Trace tier: the plan's launch list against the engine's recorded op sequence for the stratified
   sample. ✔ zero mismatches (CI)
5. A price diff report old → new over the catalog, with every change attributed to a layer and an
   upstream commit. ✔ report has no unattributed change (Mac)
6. **No layered-θ refit.** An engine upgrade cannot change hardware; invariance (§2.3) checks it.

### 7.3 SGLang upgrade
The same as 7.2, in `sglang-engine`. Shared libraries are keyed by source hash, so a fork (e.g.
sgl-kernel's FA3 vs vLLM's) is a different row, not a version of the same one.

### 7.4 New GPU (H100, B200, B300)
1. L1: additive schema fields with citations; `chip_family` arch. ✔ catalog validators (Mac); today's Results byte-identical (R10)
2. Engine steps: arch-dependent backend selection in lowering, per-device tuned configs, KV
   capacity from the device's driver total. ✔ oracle tiers (CI); construction tests (Mac)
3. L2 facts for the new arch (CI extraction from sources and binaries). ✔ `--check` (CI)
4. L3: new motifs where the hardware changes kernel structure (Blackwell: tcgen05/TMEM MMA,
   2-CTA). Each needs a cited basis entry. ✔ kernel rows on that GPU (Mac)
5. Layered θ fit on that GPU's kernel rows. ✔ K-gates and invariance (Mac). Until there are rows,
   θ comes from spec plus declared priors, and runs report trust "assumed" (D3).
6. Step and e2e cells at the pins. ✔ E-gates (Mac)

### 7.5 Fixing a residual (§8.3)
`blis score` attributes the residual. The fix goes in the attributed layer, with a citation, a
test at that layer, and a re-score of all layers above. ✔ no layer above worsens beyond its floor.

## 8. Ground truth, Mac and CI

### 8.0 Mac only (revision 2.3, maintainer decision, overrides every "CI" in this document)
The experiment runs nothing on GPUs, Linux machines or GitHub Actions. Every "CI" step above becomes
one of the following, on the Mac:
1. **Committed artifacts are inputs.** Data already produced elsewhere is used as committed data,
   with its provenance: `cubin_facts.yaml`, the oracle tables, AISimulate and InferenceX data, and
   engine CI results.
2. **L2 facts from shipped binaries, parsed on the Mac.** Download the pinned wheels: vLLM (`_C.so`
   and friends), `flashinfer-cubin`/`flashinfer-jit-cache`, `sgl-kernel`, and the
   `nvidia-cublas`/`nccl` wheels that PyTorch pins. Read the fatbin/cubin ELF sections in pure Go:
   - kernel names;
   - per-kernel registers, shared memory, max threads and stack/spill from the `.nv.info` EIATTR
     records;
   - each kernel's architecture.

   These are the toolchain's own outputs, so they are authoritative. Each fact is cited to the wheel
   sha256. Nothing is executed.
3. **Kernels with no shipped binary** (Triton JIT in the engine tree; FlashInfer JIT variants absent
   from the jit-cache wheel):
   - tiling, stages and warps come from source, the tuned-config JSON and the Triton compiler's
     source, by code analysis;
   - resource facts are derived from those parameters by the compiler's own rules where they are
     deterministic (smem = stages × tile bytes).

   Anything else is marked `estimated` in provenance and Trust, with public traces as the check.
   Instruction-mix facts come from the main loop of the source (tile loop trip counts and MMA shape),
   never from disassembly.
4. **Op sequence and backend choice** come from static analysis of the engine's model and selection
   code at the pin, written as Go-side lowering with `file:line@commit` citations. A meta-device
   forward (§8.2) is used only if the pinned engine imports on macOS CPU; it is optional, never
   required.
5. **Scheduling conformance** comes from the committed oracle tables plus code analysis. New oracle
   runs are not part of this experiment.
6. **`--check` modes** re-verify facts on the Mac: re-parsing wheels and checking sha256s.

### 8.1 What runs where
| Check | Mac | CI |
|---|---|---|
| Construction, unit, shape, dispatch, architecture tests; `blis score` at every level | ✔ | ✔ |
| Today's Results byte-identical after any shared extension (R10) | ✔ | ✔ |
| Compiled-fact and binary extraction; `--check` | — | ✔ |
| Engine oracle tiers (scheduling decisions) | — | ✔ |
| Trace tier (op sequence and backend choice) | — | ✔ |

### 8.2 The trace tier (new, CI)
It runs the engine's model forward on PyTorch's meta device, using the engines' existing fake
implementations of their custom ops, under the existing oracle harness (GPU, clock and transports
mocked; decisions never patched). It records the sequence of ops and custom-op calls and the
backend each call selected, per stage. It compares them with the plan's launch list for the same
deployment. This gives Layer 6 and the backend part of Layer 4 a ground truth that needs no GPU.
Python is used here only as the oracle already uses it, in CI.

### 8.3 Residual attribution (`blis score`)
- Kernel residual → by kernel family: L2, L3 or L4. A dispatch error shows as the wrong candidate
  winning (§2.4).
- Step residual → decomposed with kernel-level predictions per op: composition (L5/L6) vs kernel
  (L2–L4) vs host (θ `HostCPU` with L6 counts).
- E2E residual → step-priced vs scheduling. Scheduling is the engine core, which the oracle checks.
Every residual above its layer's floor gets a written cause, or is listed as unexplained (P2).

### 8.4 Conformance ladder (revision 2.5)

Every level has a reference, behavioral laws, and a test that names the first divergence. A level
is "conformant" only when all three pass. It is "accurate" when its PREREG gate also passes.

| Level | Reference (authoritative) | Laws (property / metamorphic) | Divergence report |
|---|---|---|---|
| L1 hardware facts | Vendor docs (cited) | Units, positivity, same-family ordering | Field and citation |
| L2 kernel facts | Shipped binaries (sha256), compiler rules | Fuzzed parser round-trip; key completeness | Kernel name and attribute |
| L4 dispatch | Engine and library selection source; public traces | Choice is stable under irrelevant inputs; argmin is optimal over its candidates | Shape, expected vs chosen kernel |
| L3 kernel price | Measured kernel rows | Monotone in work; bandwidth and compute scaling; held-out CV | Row, term breakdown |
| L5/L6 lowering | Engine source at the pin; committed oracle tables; meta-device op sequence if available | Op count scales with layers; TP/EP splits conserve work; DP ranks consistent | First op or launch that differs |
| Step composition | Round-3 evaluator (multi-segment parity); step data | Σ stages of max streams; max ≤ Σ; permutation invariance | Step, stage, stream |
| Scheduler (vLLM/SGLang ports) | Committed oracle tables; engine source | Conservation (INV-1); per-step = macro-step; no skipped events | Step, request, field |
| Run/replay | `run` itself | INV-6, INV-13 byte identity | First differing Result field |
| End-to-end | Public measurements at the pins (PREREG3) | Monotone in load; throughput ≤ capacity bound | Cell, metric, attributed layer (§8.3) |

A fix is accepted only if it keeps every level below it conformant and does not worsen any level
above it. Accuracy gains that break conformance anywhere are compensating errors (§2.3.3).

### 8.5 Like-for-like comparison (revision 2.6)

A measured cell is compared only with a simulation of the same thing. Round 4's largest single
error, attribution A1, was a run's MoE backend env that never reached the model. So
like-for-like comparison is a gate, not a habit.

1. **The run manifest.** Each cell records everything the measured run used, from its authoritative
   artifacts (launch command, server log, env, image digest, engine commit, benchmark-client args):
   - engine flags and env;
   - resolved backends (from the server log's selection lines);
   - parallelism;
   - quantization and dtypes;
   - KV dtype and block size;
   - CUDA-graph and compile mode;
   - scheduler limits;
   - prefix-cache setting;
   - the client's dataset, seed, ISL/OSL distribution, concurrency or rate, warm-up, repetitions;
   - server restarts and cache resets between repetitions;
   - hardware and driver.
2. **Config diff.** `blis score` compares the manifest with BLIS's resolved inputs (`input.resolved`,
   SIM-20) and with the lowered plan's selected backends. Each difference is one of:
   - **identical**;
   - **expressed**: carried into the scenario, frame or recipe;
   - **irrelevant**: declared, with a code-analysis reason that it does not affect timing;
   - **unexpressible**: BLIS cannot state it.
3. **Scoreability.** A cell with an unexpressible or unexplained difference is not scored. It is
   reported with its diff and counted toward a coverage gap. The diff is part of every score
   document.
4. **Backend cross-check.** Where the server log names the backend or kernel selected, it must equal
   the plan's L4/L6 choice. A mismatch is a failing test (§2.6.4), not an accuracy residual.
5. **Same comparison on both sides.** Metrics are computed with the client's own definitions (TTFT
   origin, ITL vs TPOT, warm-up exclusion, percentile method), ported from the client source at its
   commit, on the same requests.

## 9. Migration

- Round 3's `--exp-step-ir` flag, `exp_stepcost.go`, `expstep` and `sim/exp_gaps.go` are deleted
  once W4's vertical slice passes parity on the round-3 fixtures (expstep's frozen outputs move to
  the layered core's tests).
- **Sunset rule for today's step core:** the layered core becomes the default when it beats
  today's on held-out cells at every level for two consecutive rounds, with the maintainer's
  approval. Today's core is retired one round later, also with the maintainer's approval.
- Data: FPM step rows (vLLM 0.25.1) are not at the pin. With no 0.25 engine lowering in the tree
  (D1), they can be neither scored nor fitted coherently in round 4. They stay in round 3's record.
  Their kernel rows remain kernel training data, keyed by library source hash.

## 10. Review response (all 37 findings)

| # | Finding (short) | Resolution |
|---|---|---|
| 1 | L6 duplicates `PoolPlan` | L6 = existing lowering → `PoolPlan`, additively extended (§2) |
| 2 | Sufficient stats reinvent `DecodeTotals`/`DecodeBound`/`Steady` | Use them (§3) |
| 3 | Dispatch pinning duplicates `kernel_impls.json` | L2/L4 keyed on `kernel_impls` rows and `hash_inputs` (§2) |
| 4 | Backend and algorithm choice already in lowering | L4 is within-backend only (§2, §4) |
| 5 | L1 bypasses `hardware.Chip` | Extend the catalog schema additively (§2) |
| 6 | θ bypasses registry entries | Layered θ = registry entries in its own namespace (§2, R10) |
| 7 | DType duplicates | Reuse the existing types (§2.1) |
| 8 | Result record duplicates provenance | Use `Provenance`, `CoefficientOrigin`, `Trust` (§4) |
| 9 | Memo duplicates | `blis_nomemo` tag and the transparency test (§6) |
| 10 | Methodology restates the skills | Extend the skills (§7, W8) |
| 11 | v2 covers step time only | Per-method table (§5) |
| 12 | KV capacity has two owners | The plan owns it (§4) |
| 13 | θ scope | Hardware, Fabric, HostCPU scopes (§2) |
| 14 | "No engine work for a GPU" was false | Engine steps listed (§7.4) |
| 15 | Libraries keyed by name; forks differ | Keyed by source hash (§7.3) |
| 16 | Engine vocabulary in the substrate | Neutral plan names; engine-owned kernels in engine-dir/ (§2.1) |
| 17 | `@` in Go paths | Data directories and a version table (§2) |
| 18 | P1 scope | Layered pricing-path packages only (§2.3) |
| 19 | Composer max(Σ) | Σ over stages of max over streams (§2) |
| 20 | kerneltest conformance | The full `StepEstimate` (§2, §5) |
| 21 | MoE draws vs memo | Drawn statistic in the key; transparency test (§3) |
| 22 | Attention memo unbounded | No attention memo (§3) |
| 23 | Longest chain on removal | Maintained longest or a multiset (§3) |
| 24 | cuBLAS and autotuners are opaque | §2.4 rule; binary extraction (§2) |
| 25 | CUDA-graph padding | `PadTokens`, capture sizes, mode in `Ctx` (§3) |
| 26 | Features with no layer | Ownership table (§4) |
| 27 | Facts omit the toolchain | The toolchain is in the key (§2) |
| 28 | D4 field breaks Results | Optional field with a documented default; schemagen (§5) |
| 29 | PREREG3 vs D1 (FPM rows) | FPM out of round 4 (§9); PREREG3 amended |
| 30 | e2e fitting absorbs L6 error | Kernel-only primary θ; invariance test for any joint fit (§2.3) |
| 31 | E2 on dev is biased; E1v has 3 cells | E2 on held-out; PREREG3 amended; small-n stated with floors |
| 32 | Workflow checks missing | Checklists (§7); trace tier (§8.2); committed facts; `--check`; attribution (§8.3); D3 trust |
| 33 | "Independent of batch size" was false | Honest bound (§6) |
| 34 | Dense memos too large | Shared immutable tables (§6) |
| 35 | No sunset or skill workstream | Sunset rule (§9); W8 |
| 36 | Python generators vs R2/G1 | Development-time generators are exempt (R2) |
| 37 | Claimed artifacts that don't exist; expstep removal | Docs fixed when code lands; deletion step (§9) |

## 11. Decisions (maintainer-accepted)

| # | Decision |
|---|---|
| D1 | Layers 2–4 are kept for every library source hash that has kernel data. The engine layer is validated only at the pinned release. |
| D2 | θ is fitted by a Python optimizer over `blis lower` output for now; it may move to Go later. |
| D3 | GPUs without measurements run with spec-derived θ plus priors, and report trust "assumed". |
| D4 | The pricing core is selected by an optional scenario field, defaulting to today's core. |
| R10 | Today's BLIS pricing, coefficients and outputs are untouched; only byte-identical speed changes. |
