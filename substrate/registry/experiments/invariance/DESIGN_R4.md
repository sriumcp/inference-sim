# Round 4 design: a layered, pure-Go step model

Status: accepted by the maintainer (2026-12-19); D1–D4 decided as recommended. This document defines the target architecture that round 4
ports the invariant-coefficient step model into. It replaces the Python build step
(`step/stepir.py` and the `--exp-step-ir` file) with code that runs inside `blis` itself.

## 0. Requirements

| # | Requirement |
|---|---|
| R1 | No Python at simulation time, and no pre-build step: `blis run` and `blis replay` need only the binary, the catalog and the registry. |
| R2 | One implementation of the lowering and the scoring, in Go. Python may *call* it (for fitting) but never re-implement it. |
| R3 | Only Layer 1 (hardware) is fitted. Every other layer comes from code analysis or from data extracted mechanically from compiled code. |
| R4 | Separation of concerns: onboarding a model, upgrading an engine or a library, or adding a GPU touches the fewest layers that the change actually affects. |
| R5 | Speed: no up-front table; price what the simulation meets, memoize per layer, and keep the per-step cost independent of context length (it fits the delta-engine-contract RFC). |
| R6 | Correctness: every layer is tested against its own ground truth; runs are deterministic (INV-6); run and replay agree (INV-13). |
| R8 | Development is macOS-only, with no GPU and no Linux machine. Anything that needs Linux or compiled CUDA code (compiled facts, the engines' oracle tiers) runs as a GitHub Actions job. Measurements come from public sources. Every layer's tests and `blis score` must run on macOS. |
| R7 | It fits the repository's existing rules: substrate ← engines ← sim/cmd; one release per engine (`stack.json`); ported files carry their provenance; data provenance per X12. |

## 1. Where it fits in BLIS today

BLIS already has the right skeleton:
- each engine lowers a resolved deployment into a plan in Go (`engines/sglang/lower`; the vLLM engine's `kernel_impls.json` and code paths);
- the plan crosses the engine contract (`substrate/contracts/engine/plan`, `enginefacts`);
- the substrate's latency kernel (`substrate/kernel`, interface `Kernel`) prices it.

The new model is a **second implementation of the same `Kernel` contract**, selected by the
scenario, with the plan contract extended as needed. Today's kernel stays as it is, so the two
can be compared head to head on the same runs; neither changes the other's outputs.

## 2. The layers

| L | Layer | Owns | Lives in | Keyed by | Produced by (dev time) | Truth it is tested against |
|---|---|---|---|---|---|---|
| 1 | Hardware | Spec fields (SMs, clocks, bandwidth per memory level, pipe rates per dtype, smem/regs per SM, interconnect) **plus θ** | `substrate/catalog/hardware/*.yaml` (specs); `substrate/registry/coefficients/` (θ) | GPU | Specs: transcribed with source URLs. θ: **the only fit**, to kernel measurements | Spec sources; held-out kernel rows |
| 2 | Compiled facts | Per kernel instance: regs, smem, threads, stages, spills, MMA kind, main-loop instruction counts by class | `substrate/registry/kernelfacts/<lib>@<ver>/<arch>.yaml` | (kernel, config, library version, GPU arch) | CI compile job (no GPU), from pinned sources; values carry URL+commit | The compiled code (re-extraction is byte-stable) |
| 3 | Kernel cost | **Motifs** (tiled-GEMM pipeline, streaming elementwise/reduction, split+combine, flash-attention tile loop, collective steps, scan/conv) → the **work vector** x | `substrate/kernel/v2/motif` | Kernel template | Code analysis of kernel source + Layer 2 facts | Kernel measurements (residuals, never fitted beyond L1) |
| 4 | Dispatch | **Problem descriptor** → **kernel choice** (template, tile, stages, warps, split, algorithm/protocol) | `substrate/kernel/v2/dispatch/<lib>@<ver>` for shared libraries; `engines/<e>/kernels/` for an engine's own kernels (e.g. vLLM's Triton fused MoE) | Library version (+ arch, + options passed in) | Rules transcribed from library source; tables (tuned configs) extracted with provenance | Library source; engine logs of what ran |
| 5 | Operators | Closed set: GEMM (dense/grouped), MoE (route/dispatch/experts/combine), attention families, norm/elementwise fusions, embedding/LM head/sampling, collectives | `substrate/kernel/v2/op` | Operator type | Shape arithmetic | Shape tests |
| 6 | Engine | (a) config schema + resolution → **resolved config** (incl. KV capacity); (b) **step program**: per-layer operator calls, streams, host actions, scheduling behaviours; (c) pinned library versions | `engines/vllm/…`, `engines/sglang/…` (one release each, as today) | Engine release | Ported from engine source with provenance; oracle-checked in CI | The engine's own code (oracle); step measurements at the pinned release |
| 7 | Model | Graph: layer types, dims, experts, heads, quantization | `substrate/catalog/models/<m>/graph.yaml` (exists) | Model | Catalog derivation (exists) | Catalog validators |
| 8 | Scenario | Raw settings + workload | Scenario/workload/frame documents (exist) | Run | User | SIM-19/20 |

Plus one engine-neutral component that is not a layer: the **step composer** (`substrate/kernel/v2/compose`).
It evaluates a step program with the max-plus form: for each stream it sums launch prices, overlaps
streams as the program declares, adds host time, and takes the max. It is the Go evaluator that
already exists in `expstep` (digest-gated), moved and generalized.

### 2.1 Interfaces (the stable basis)

```
L1  Hardware{Spec, Theta}                                      // data
L2  Facts(kernelID, config, lib, arch) -> KernelFacts           // data lookup
L3  Cost(kernelID, config, shape, KernelFacts, Spec) -> Work    // Work = x, the vector θ multiplies
    Price(Work, Theta) -> seconds                               // max over regimes of x·w (exists)
L4  Dispatch(lib, ProblemDesc, DispatchCtx) -> KernelChoice     // DispatchCtx: arch, options L6 passes
L5  Lower(op, OpShape) -> []ProblemDesc                         // per stream, in order
L6  Resolve(ScenarioSettings, Model, Hardware) -> ResolvedConfig
    Program(ResolvedConfig, Model) -> StepProgram                // ops per layer, streams, host actions
    StepInputs(batch delta) -> sufficient statistics             // see §3.2
```

Dependency rule: each layer calls only the layer below through these signatures. L3 never sees
engine settings; L4 never prices; L6 never reaches into kernel internals. The CI architecture
test that already enforces substrate ← engines ← sim/cmd gets one more rule: nothing outside
`v2/dispatch` and `engines/*/kernels` constructs a `KernelChoice`.

### 2.2 Growth rules for the basis

The basis of each layer (its interface types, the work-vector terms, the motif set, the problem
descriptor, the operator set, the step-program vocabulary, the graph schema) grows only with:
1. a source or compiled-code citation showing the existing basis cannot represent the behaviour;
2. a test at that layer;
3. an entry in that layer's register (`COEFFICIENTS.md` for L1; a `BASIS.md` per layer for L2–L7).

A residual alone is never a reason. A new term in the work vector is a θ change, so amendment 8
applies.


### 2.3 Where time comes from (maintainer rule, 2026-12-19)

1. **Timing comes only from θ.** Every second in a price is a work-vector term multiplied by a θ
   coefficient (Layer 1). No layer above Layer 1 contains a time constant: no µs literal, no fixed
   delay, no "add 8 ms here". Lowering (Layers 2–7) produces only counts, bytes, FLOPs, chain lengths,
   waves and structure, all from code analysis.
2. **Enforced by a test.** A CI test fails if a package in Layers 2–7 declares a time-valued constant
   or converts to a duration. Composer arithmetic on priced terms is exempt.
3. **Fitting is θ only, but on any training data.** θ may be fitted jointly on the training splits of
   kernel, step and end-to-end data, never on held-out data. Each data source enters with a stated
   likelihood and weight, declared before the fit. Every coefficient still passes amendment 8.
4. **Residuals are explained, not absorbed.** A residual is traced to the layer whose code analysis
   is wrong, and fixed there with a citation. A new θ term is admitted only when the residual is a
   genuine hardware or host effect that no existing term represents (amendment 8). A fix that holds
   at its own layer but worsens the layers above is a compensating error and is not kept.

## 3. Run time

### 3.1 The flow

```
scenario ─▶ L6a Resolve ─▶ ResolvedConfig ─▶ L6b Program ─▶ StepProgram   (once, at construction)
each step: batch delta ─▶ sufficient statistics ─▶ for each op in program:
           L5 Lower ─▶ L4 Dispatch ─▶ L3 Cost ─▶ Price(θ) ─▶ composer ─▶ step time
```

Everything above is Go, constructed from the embedded catalog and registry. No file is generated,
and nothing runs before `blis` starts.

### 3.2 Memoization and factorization (speed and exactness)

Every layer is a pure function of its interface inputs, so each is memoized on exactly those
inputs:

| Memo | Key | Storage | Typical size |
|---|---|---|---|
| Dispatch | (lib, ProblemDesc, DispatchCtx) | map on a small value struct | hundreds |
| Kernel cost + price | (KernelChoice, shape) | map | thousands |
| Token-count operators (GEMM, MoE, norms, collectives, sampling) | (op index, T) | dense `[]float64` per op, indexed by T ≤ max_num_batched_tokens, NaN = not yet computed | ops × T |
| Attention | per-op **sufficient statistics** (below) | — | — |

**Attention is the one operator whose cost depends on every request in the batch.** A cost cannot
be memoized on the batch: the key space is 10⁶–10⁸. Instead each attention motif declares the
exact **sufficient statistics** its cost depends on, for example Σ kv tokens, the number of
CTAs per split class, the longest per-request chain, and the request count per q-length class.
The engine updates them incrementally from batch deltas, in whole numbers (the RFC's step 1).
The cost is then a function of a few integers.

Rule: a sufficient statistic must be exact. If a motif's cost needs per-request detail that does
not reduce exactly, it declares a per-request term, and the composer sums it from the delta-maintained
totals. Bucketing that changes values is not allowed.

Determinism: memo fill order cannot change a value, because every function is pure, there is no
map iteration on the price path, and summation order is fixed by the program. A first miss costs
microseconds; the per-step cost is a fixed number of lookups and additions, independent of
context length and batch size.

### 3.3 What the Result records

The resolved config (L6a), the engine release, every pinned library version, the hardware record,
and the θ sha256 are recorded in `input.resolved` (SIM-20). A run is reproducible from its Result.

## 4. Development time

### 4.1 Artifacts and who produces them

| Artifact | Producer | Committed? |
|---|---|---|
| Hardware spec records | Hand-transcribed with source URL per field | Yes |
| θ per GPU | Fit (§4.2) on kernel measurements | Yes (values + provenance + data sha256) |
| Compiled facts | CI compile job from pinned library/engine sources; no GPU needed | Yes (derived values + URL + commit) |
| Dispatch rules | Ported Go code with provenance header (`Derived from <lib>/<path> at <commit>`) | Yes |
| Dispatch tables (e.g. tuned configs) | A Go generator extracts only the entries needed, with URL + commit + sha256 | Yes (derived values only, per X12) |
| Motifs, operators, step programs | Go code, ported or derived from source with provenance | Yes |
| Measurements (kernel, step, e2e) | Collected or downloaded at dev time | **No**; kept in the local cache, referenced by sha256 |
| Scores | `blis score` (§4.2) | Yes (derived) |

### 4.2 The Python bridge (no duplication)

Python never lowers, dispatches or prices. It reaches Go through the CLI and plain files (stdlib
formats: JSON Lines or CSV, no new Go dependency):

| Command | Input | Output | Used by |
|---|---|---|---|
| `blis lower kernels` | kernel measurement rows (problem, library, arch) | per row: the kernel choice and the **work vector x** per regime | the θ fit |
| `blis score kernels --theta` | rows + θ | per-family error, bias, floors | fit selection, gates K1–K3 |
| `blis score steps --theta` | step measurement rows (FPM) | per-mode error, bias, p90 | gates S1/S2 |
| `blis score e2e --theta` | cells + measured | per-metric error, by source | gate E1 |

The fit needs only x: within a regime, price = x·w. So a Python fitter is a pure optimizer over
a matrix Go produced (MAP, Student-t, family-balanced, as today). It may later move to Go
(gonum) with no interface change. A `blis` build has no Python; only these harnesses, and the
engines' oracle jobs in CI (which exist today), use Python.

## 5. The four workflows

### (a) Onboard a new model

| Step | Layer | When |
|---|---|---|
| Derive `graph.yaml` (existing onboard-model skill) | L7 | always |
| Check that every layer type maps to known operators; `blis` refuses an unmapped one, naming it | L5 check | always |
| New computation (e.g. a new attention family): add the operator, its motif composition, the dispatch rule for the kernel the engine uses, and that kernel's compiled facts (CI) | L5, L3, L4, L2 | only if new |
| The engine composes it differently (e.g. a new indexer stage): add it to the step program, ported with provenance | L6b | only if new |
| Validate: kernel rows for any new kernel (`blis score kernels`), step and e2e rows if data exist | — | always |

θ never changes. For a model with an existing architecture on existing kernels, onboarding is
**L7 data only**.

### (b) Upgrade vLLM (all models move with it)

| Step | Layer |
|---|---|
| Diff upstream old → new (the existing `blis-vllm-upgrade` skill, extended with the steps below) | — |
| Config schema and resolution changes (new knobs, changed defaults, `auto` rules, KV capacity accounting) | L6a |
| Step-program changes (CUDA-graph modes, fusions, async, scheduling, DP behaviour) | L6b |
| New pinned library versions: for each library that changed, a new `dispatch/<lib>@<ver>` as a diff of the old, recompiled facts (CI), and a motif change only if a kernel's structure changed | L4, L2, (L3) |
| vLLM's own kernels (Triton fused MoE, custom all-reduce) are an engine-owned library: same as above, under `engines/vllm/kernels` | L4, L2 |
| Conformance: every catalog model × the scenario corpus resolves and prices; a refused operator blocks the upgrade; a diff report of step prices old → new, each change attributed to a layer and a cited upstream change | — |
| Oracle tiers in CI (exist today) | L6 |

θ never changes. A library version used by SGLang too is shared: the old version stays as long
as SGLang pins it (L4/L2 are keyed by library version).

### (c) Upgrade SGLang

The same as (b), in `engines/sglang`. Shared libraries are shared, not copied.

### (d) Onboard new hardware

| Step | Layer |
|---|---|
| Spec record with a source URL per field | L1 |
| Recompile facts for the new architecture (CI) | L2 |
| Dispatch: libraries choose differently per architecture; the arch is in `DispatchCtx`, so this is a rule diff, not a new layer | L4 |
| New hardware features that change a kernel's structure (e.g. a new MMA or memory unit) → a motif, under the growth rule | L3 |
| θ: fit on kernel measurements from that GPU. Until there are measurements, θ comes from the spec (the fixed-from-spec terms) plus **declared priors**, and the Result marks θ as unfitted | L1 |
| Validate against step and e2e data when they exist | — |

No engine or model work is needed for a new GPU.

## 6. Self-audit

Each item is a risk found while checking this design, and how the design answers it.

| # | Risk | Resolution |
|---|---|---|
| A1 | Dispatch depends on more than the problem: architecture, environment knobs (`VLLM_USE_DEEP_GEMM`), engine options | `DispatchCtx` carries arch and the library options **L6 resolves and passes down**. L4 never reads engine config, so L6 owns the knob → option mapping. |
| A2 | Some kernels belong to the engine (vLLM's Triton fused MoE and its tuned configs; custom all-reduce; sgl-kernel) | They are an engine-owned library under `engines/<e>/kernels`, using the same L2/L4 interfaces. The substrate never imports them. |
| A3 | Host time (framework ops, graph replay, synchronizations) is engine behaviour, not kernels | Host actions are part of the L6 step program (counts from code analysis); θ host terms price them. No hardcoded delays anywhere (§2.3). Round 3's `t_pyop` unit bug cannot recur: there is one definition, in L1, with one unit. |
| A4 | Multi-stream overlap (communication vs compute, async scheduling overlapping the CPU) | The step program declares streams and dependencies; the composer evaluates them. Overlap is engine behaviour (L6), and its arithmetic is engine-neutral (composer). |
| A5 | MoE routing balance depends on the workload, not on code | Per-expert token counts come from a named random stream (DEV-6), prefix-consistent (approved in round 2). They are an input to L5, not a fit. |
| A6 | Speculative-decoding acceptance is workload-dependent (round 3 could not score MTP cells) | Acceptance is a scenario/workload input recorded in the Result, outside the cost layers. A scoring rule must state where a cell's acceptance comes from. |
| A7 | KV capacity (round 3: up to 5.5 GiB too high) | Part of L6a resolution, from the engine's memory-profiling code (activation peak, CUDA-graph pools, fragmentation), not a fit. |
| A8 | Attention cost depends on every request (§3.2) | Exact sufficient statistics, maintained from deltas, or an explicit per-request term. No value-changing buckets. |
| A9 | The engine is one release per build, but the round-3 measurements span vLLM 0.20–0.35 | **Decision needed (D1).** L2–L4 are keyed by library version, so kernel rows at any library version keep fitting θ. Step and e2e validation of L6 can run only at the pinned release, unless frozen older step programs are kept for validation. |
| A10 | Duplication between Go and Python during the port | The Python lowering becomes a frozen reference used only by differential tests, family by family. Once a family's Go port matches byte for byte on every row, its Python is deleted. New lowering work after the port starts happens in Go only. |
| A11 | Committing third-party data (tuned config tables, compiled facts) | Only derived values, each with URL + commit + sha256 (X12). Measurements are never committed. |
| A12 | Compensating errors across layers (round 7) | Each layer is scored against its own truth (§2); θ alone may be fitted on any training data (§2.3), never per-layer knobs. A change is kept only if it holds at its own layer and does not worsen the layers above. |
| A13 | Memo memory growth | Dense per-op arrays are bounded by max_num_batched_tokens; maps hold distinct choices and shapes, bounded by the configuration. Attention keeps no per-request memo. |
| A14 | Run/replay parity (INV-13) | Everything is a pure function of the resolved inputs and of deltas the replay reproduces; memo state carries nothing across runs. |
| A15 | Coexistence with the current kernel | Separate `Kernel` implementation selected by the scenario. The current kernel's outputs stay byte-identical, and a test proves it. |
| A16 | `blis` refusing silently or falling back | Unmapped operator, missing facts, or missing dispatch rule → a construction-time error naming the missing piece and the layer. There are no defaults and no fallbacks. |
| A17 | Python harnesses drifting from Go | They call `blis`; they hold no lowering. A CI test fails if a harness imports a lowering module. |
| A18 | The evaluator digest gate (round 3) | It goes away: there is one evaluator, in Go. Fixtures freeze its outputs instead. |

## 7. Decisions for the maintainer

| # | Decision | Decided (as recommended) |
|---|---|---|
| D1 | Older engine releases for validation (A9) | Keep L2–L4 for every library version with kernel data. Validate L6 at the pinned release, using near-pin data (vLLM CI) and new runs. Do not keep frozen old step programs in the main tree. |
| D2 | Where the θ fit runs | A Python optimizer over `blis lower` output for now; move to Go when convenient (no interface change). |
| D3 | GPUs without measurements | Allow runs with spec-derived θ plus declared priors, marked unfitted in the Result, or refuse. Recommendation: allow, marked. |
| D4 | Selecting the pricing model a run uses: today's latency kernel or this layered model | A scenario field (pricing is part of what serves, SIM-19), not a flag or env var, recorded in the Result. Scoring is not selected: `blis score` scores whichever model produced the predictions, so both are compared on the same rows. Switching the default needs the maintainer's approval. |

## 8. Round 4 order of work

1. Interfaces and the composer in `substrate/kernel/v2`; move the `expstep` evaluator into it.
2. One vertical slice: dense GEMM + FA3 attention + the gpt-oss step program, on vLLM at the pinned
   release. It must be byte-identical against the Python reference on every row that uses it, and
   pass `blis score` for the slice.
3. The `blis lower` and `blis score` commands; switch the θ fit to them.
4. Families by leverage, with each family's Python deleted when its Go port matches:
   MoE (Triton, FlashInfer), collectives, MLA/sparse attention, linear/state-space attention.
5. The accuracy items of round 4 run on the Go layers as they land: mixed and prefill steps, host
   gaps, and data parallelism.
