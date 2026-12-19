# RFC: a delta engine contract and event-driven decode steps

Status: draft, on `exp/sim-speed` (not filed as an issue). Template: `.github/agent-prompts/rfc.md`.

## 1. Motivation and scope

**What.** Let an engine describe each step as a *change* to the previous one, not as the
whole running batch. Price that step from per-batch totals, and produce each request's
per-token record only when someone reads it.

**Why.** A decode step today costs O(running requests) in five places:

- the scheduler's running loop and `update_from_output`;
- the engine's batch and result;
- the driver's timing;
- the cost model's shape.

Profiles of the benchmark matrix put 65-75% of wall time in that loop, plus 25-40% of CPU in
allocation, fresh heap pages and zeroing. Most steps differ from the one before only by
"every decoder advanced one token" plus a few events:

- a KV block boundary crossed;
- a request finished, was admitted or was preempted;
- a prefill chunk.

**How it behaves.** There is no new flag and no output change. A run's Result is
byte-identical run to run (INV-6). Against the per-step form, every scheduling decision is
identical, and metrics differ by at most 1e-9 relative.

**Scope in:**
- an optional delta capability in the engine contract;
- exact per-batch totals in the shared cost model;
- an event-driven decode path in the vLLM port;
- lazy per-request outputs in the driver;
- heap layout;
- macro-stepping on top.

**Scope out:**
- SGLang's event form: it keeps the full-batch path, and the driver adapts;
- DP groups, pipeline parallelism, speculative decoding, Mamba, KV connectors and LoRA. A step
  involving any of these takes the per-step path (see *Fallback*).

**Modeling decisions.** None change. The event form is a different evaluation order of the
same vLLM decisions (`vllm/v1/core/sched/scheduler.py:817-1087, 2004-2041@3b3ffc97`).

## 2. Holes

**H1 Cost-model totals (shared kernel).**
- **Responsibility:** price a step from a *decode set* given as integer totals.
- **Surface:** a decode set keeps these totals:
  - count;
  - Σctx;
  - Σrows·ctx;
  - for each bound the plan holds (sliding window W, top-k entries, cache entry width E):
    - Σmin(ctx, W);
    - Σ⌈ctx/E⌉;
    - Σmin(⌈ctx/E⌉, k);
  - the longest context.

  A request's term changes only when its context crosses a bound: W, k·E, or a multiple of E.
  The set reports the next crossing step, so the caller updates the totals at that event.
- **Imports:** the kernel contract only.
- **Contracts:** every total is an exact integer, so for totals ≤ 2^53, `float64(total)`
  equals the per-request sequential float sum, bit for bit. Non-integer terms (DCP local
  tokens) differ from the per-request form by rounding only.
- **Evidence:** a property test that random batches priced both ways agree within 1e-12
  relative, and are bit-equal where every term is an integer. A differential test runs the
  full catalog's perturbation scenarios.
- **Invariants:** INV-6.
- **Extension type:** backend swap of the shape input.
- **No-op default:** callers that pass full batches price exactly as today.

**H2 Delta capability (engine contract).**
- **Responsibility:** an engine may answer a step as a delta.
- **Surface:** two optional single-method interfaces. The driver checks them once, at
  construction, and refuses an engine that implements one without the other (factory
  validation):
  - schedule-as-delta: the step's batch is the previous batch's steady decoders, plus the
    joined, the left and the changed requests (any with tokens ≠ 1 or a prefill), plus the
    steady set's totals (H1);
  - complete-as-delta: "every steady decoder emitted one token", plus the exceptions: first
    tokens, finishes, drafts.

  The full-batch methods stay. A driver that sees no capability uses them. Nothing
  vLLM-specific enters the substrate: the delta names requests and token counts only.
- **Imports:** none new.
- **Contracts:**
  - the delta applied to the previous batch equals the batch the full-batch method would have
    returned;
  - the same holds for the result;
  - the conservation laws of `enginetest` hold over deltas.
- **Evidence:** the differential test materializes both forms every step and compares them.
- **Invariants:** INV-1, INV-6, INV-13.
- **Extension type:** optional interface.
- **No-op default:** an engine without it (SGLang) is driven as today, byte-identical.

**H3 Event-driven decode in the vLLM port.**
- **Responsibility:** decide each step's running requests in O(events).
- **Surface:**
  - a steady decoder is stored as (base step, base length), and its length is computed on
    demand;
  - a min-heap of next-event steps per request: block-boundary crossing, max_tokens, and the
    last assigned token (EOS);
  - per-batch totals: steady count, KV blocks needed at this step's crossings;
  - the running list keeps its order (`self.running`). A Fenwick index over it gives the token
    budget spent before any position.
- **Contracts:**
  - The running loop's outcome is a function of:
    - the budget prefix at each crossing request;
    - each crossing's allocation result;
    - victim choice: the running list's tail (FCFS) or max priority (`scheduler.py:931-1018`).

    The event form evaluates exactly those in the same order. Every other steady decoder
    schedules one token, as the per-step loop would.
  - Admission from the waiting queue reads only totals (budget, free blocks, `max_num_seqs`).
  - A request is materialized (Output tokens, `num_computed_tokens`, hashes) when it is
    preempted, finished, observed by a reader, or leaves the steady state.
- **Evidence:**
  - the reference per-step loop is kept as a test path;
  - a randomized differential test compares, at every step: batch membership, token counts,
    preemption victims, block IDs allocated, waiting-queue order and timestamps;
  - property tests check:
    - INV-1;
    - that KV blocks balance;
    - that totals equal a fresh recomputation within 1e-12;
    - that each request's computed length equals the materialized one.

    Every new test is mutation-checked. The vLLM oracle tiers stay green.
- **Invariants:** INV-1, INV-4 (KV conservation), INV-6.
- **Extension type:** backend swap inside the port.
- **No-op default:** the fallback path is today's code.
- **Fallback:** a step whose running set includes a feature outside scope, or a reader of
  per-request state, materializes everything and runs the per-step loop. This is exactly
  today's behaviour, so fidelity never drops.

**H4 Lazy per-request outputs (driver).**
- **Responsibility:** per-step timing in O(1). Each request's ITL and chunk record is built
  from the shared step-end log over its (first step, last step) span, at completion or
  observation. This extends the driver's existing one-token decode runs.
- **Contracts:** the Result's per-request rows and series are identical to the eager form.
- **Evidence:** a differential test, eager vs lazy, on randomized runs; byte compare over the
  scenario matrix.
- **Invariants:** INV-6, INV-13.
- **Extension type:** none (internal).

**H5 Heap layout.**
- **Responsibility:** dense integer request indices, arenas for per-step buffers, and token
  series stored as runs. This cuts fresh heap pages and page zeroing.
- **Evidence:** byte identity, plus allocation benchmarks.

**H6 Macro-stepping.**
- **Responsibility:** with steps costing O(1), advance through windows with no event and no
  arrival in one call. Each step is still priced, because the totals change by count every
  step.
- **Evidence:** the same differential coverage, plus `winstat` windows.

## 3. Trade-offs

- **Interfaces at the coarse boundary, concrete slices inside.** I measured on Go 1.27,
  darwin/arm64 (`go test -bench`, the minimum of 3, with `-gcflags=-m` for escapes):

  | Call form | Cost |
  |---|---|
  | Per-element call through an interface held in a struct field (not devirtualizable) | 1.42 ns/element |
  | Generic over a value type (GC-shape dictionary) | 0.84 ns/element |
  | Concrete inlined loop | 0.37 ns/element |
  | Interface whose concrete type the compiler can see (devirtualized) | 0.39 ns/element |
  | Stack value passed to an interface method | moves to the heap: 64 B and 1 allocation per call, 12 ns |
  | The same value passed to a concrete method | 1.1 ns, no allocation |

  So the contract's interfaces stay where they are called once per step or event: the engine
  boundary and the pricer. Per-request and per-total loops run over concrete dense slices in
  the package that owns them. Generics are not used on hot paths: the dictionary call costs
  2.3× a concrete loop. A batch or delta that crosses an interface boundary is built once per
  engine and reused, so the escape the table shows costs one allocation per run, not per step.

- **Delta contract vs a faster full contract.** Buffer reuse and dense slices were measured
  at ×1.02-1.05: the O(N) walk itself is the cost, so only a delta removes it.
- **Exact integer totals vs float running sums.** Float add-and-subtract drifts and breaks
  INV-6 across histories. Integer totals are exact, and they are bit-identical to today
  wherever terms are integers.
- **Fallback vs covering every feature.** Fallback keeps vLLM fidelity by construction.
  Features can join the event form one at a time, each with its own differential test.
- **If wrong:** a missed event (for example, a bound the totals do not track) shows as a
  decision or 1e-9 difference in the differential test. The test runs every step, not only
  end states.

## 4. Delivery order

```
H1 (kernel totals)       no dependency
H5 (heap layout)         no dependency
H2 (delta contract)      no dependency; the driver adapter lands with it
H4 (lazy outputs)        depends on H2
H3 (vLLM event decode)   depends on H1, H2, H4
H6 (macro-stepping)      depends on H3
```

## 5. SGLang port: contract additions for the merge with `exp/macrostep`

The SGLang port (`exp/sglang-delta`) adds to `substrate/contracts/engine` only. Nothing existing
changes meaning, so an engine or driver that ignores the additions behaves as before.

**A1 `SteadyWindow` (the engine's own window bound; delta.go).**
- `SteadyPasses() int`: how many of the next passes, from the next `ScheduleDelta`, the engine
  promises are pure. Each such batch is `PureSteady`, and each result `PureSteadyResult`.
- An `Add`, `Finish`, `TransferDone`, `Deliver` or wake between the calls voids the promise.
  Passes already in flight are not part of it. Calling it changes no state.
- `PureSteady(Batch)` and `PureSteadyResult(Result)` state purity once, for engines and the
  driver. `steadyHead()` in `sim/engine_driver_macro.go` tests the batch half of the same thing,
  so H7 can read `SteadyPasses` instead of re-deriving it.
- SGLang's bound (`sched.Scheduler.SteadyPasses`) is the least of:
  - the passes before a member's finish event (`fin`), or its overlap length exclusion (`lenFin`);
  - the passes whose KV fits (free plus evictable slots, against the page residue histogram).
    Under the overlap loop it is one pass fewer, because the result of pass j is processed
    after pass j+1 forms.
  - It is zero when a waiting request could be admitted, a chunked request or a non-fast pass
    is in flight, a request was received and not yet polled, or KV events are published.
- Evidence: `TestDeltaEngineEqualsFullEngineStepByStep` holds every promise at every pass. Of
  133585 fast passes, 117451 run under a promise. Each term is mutation-checked.

**A2 Attention-DP groups (SGLang `DPGroup`).** No contract change. The group is one engine whose
delta is its ranks' deltas side by side:
- Count is the sum of the ranks' counts; Joined and Left are their union (Left sorted); Except
  is the union of the ranks' Except.
- A lock-step iteration is priced from each rank's listed requests and its steady totals:
  `DPTotalsPricer.StepTimesAcrossDPTotals`. The CUDA-graph bucket is sized on the largest rank's
  listed plus steady requests. The MoE gather's GroupTokens sums every rank's tokens, totals
  included.
- A rank that sits out an iteration the group runs states its steady decoders as Left there,
  then lists them in its next pass (`Engine.sitOut`). This keeps the contract's rule that a
  steady decoder was run by the previous non-empty batch.
- `SteadyPasses` is the least of the windows of the ranks that hold work. An idle rank bounds
  nothing.
- The driver gates deltas off at `StreamInterval > 1`, and the committed DP-attention scenarios
  state `stream_interval: 10`. So the path engages only at interval 1 until the driver covers
  intervals. That is a driver item for `exp/macrostep`: a chunk boundary is a per-request event
  every `StreamInterval` tokens, which H7's lazy outputs can compute.

**A3 Hybrid (Mamba) pools.** No contract change. Without the mamba extra buffer, a decode pass
reads no recurrent state: `prepare_for_decode` clears the batch's tracking fields and stops.
Such a pool now takes the event-driven path.

With the extra buffer (`extra_buffer`, `extra_buffer_lazy`) a pool also takes the path, with its
track boundaries as events (`sched/lazy.go`):
- A member's boundary is an event on the prep clock: the passes whose prepared sequence length
  (`cMinusP + prep + 1`) is a multiple of the track grid, and, under the overlap loop, one short
  of it (`mamba_track_mask_next_cpu`). `nextBoundary` finds the next one; a heap holds them, as
  the finishes are held. Between its events a member's tracking position and slots do not move.
- At such a pass's preparation (`lazyBoundaryPrep`) the due rows, in the batch's order, get their
  mask, the lazy prealloc of the other ping-pong slot (one `alloc_tracking_slots` for them all,
  as SGLang's), and what their result reads: the decode batch index and tracking position.
- The pass's result (`fastComplete`) processes the finishing rows and the boundary rows together
  in the batch's order, each by the per-step body (`mambaDecodeResult` on the row's arrays).
  A boundary row that does not finish is synced through that result and stays a member.
- The per-row arrays of the whole batch are written only for a reader: a fast pass dissolved in
  flight, whose result the per-step body processes (`passMamba`). `ForwardOf` does not state
  `Forward.Mamba`, which no engine reads.
- The window (`SteadyPasses`) is unchanged: a boundary is internal to the engine, and its pass
  is still pure for the driver.
- `extra_buffer_lazy` needs the overlap loop. Without it the ping-pong buffer holds one slot and
  the lazy prealloc indexes the other, in SGLang (`get_mamba_tracking_slots`,
  `mamba_lazy_prealloc_at_boundary`) as in the port, so the differential skips that loop.
- Evidence: the differential runs the 12 extra-buffer configurations pass by pass, and
  `TestDeltaEngineEqualsFullEngineAtTrackBoundaries` shrinks their grid to 2 to 4 tokens at
  page sizes 1 and 2 (23833 boundary rows on fast passes). Nine mutants of the events are
  killed. A case that reaches a path the port refuses by panic (the lazy COW-source lock,
  #2442) ends there.

**A4 Speculative decoding (EAGLE, MTP): kernel, contract and SGLang engine implemented; the
driver is specified here.** The engine side is off until the driver opts in, so today's Results
are unchanged.

- **Acceptance is not a stream draw.** The driver's `outcome()` (`sim/engine_driver.go`) keeps a
  per-request carry: `carry += α·drafts; n = min(floor(carry), drafts); carry -= n`. A request's
  accepted sequence is a function of its own verify count, in float64, and order cannot change
  it. `engine.AcceptStep(carry, drafts)` repeats that arithmetic exactly; both sides must call it.
- **Kernel (`substrate/contracts/kernel`, `substrate/kernel`, additive).** `DecodeTotals` gains
  `Width` (tokens per row; 0 means 1), `Rows` (per-bound Σ_j Term(computed+1+j), filled by
  `AddRows`) and `Draft *DecodeTotals` (the drafter's totals over the same members). `DecodeBounds`
  still refuses a speculating kernel, so vLLM's speculative runs stay on listed rows.
  `DraftTotaler.DraftDecodeBounds()` gives the bounds of the target and draft layers, and
  `DraftWidth()` gives the drafter's width. The step, FLOPs, read-bytes and `priceDraft` paths read
  `Count*RowWidth` rows and `Rows` terms. `TestSGLangSpeculativeStepsPriceByWidthTotalsAsListed`
  (cmd) checks, on four SGLang speculative scenarios, that totals price bit-identically to the
  listed rows. Ten of twelve mutants are killed. The two survivors are the width of
  `decodeQueryCtx`, which only DS V4.1 reads and SGLang refuses, and the totals of the
  sequential head.
- **Contract (`substrate/contracts/engine`, additive).** `SteadyDelta.Width` is `1 + drafts`.
  `Outcome.Steady *SteadyOutcome{Alpha}` states the rule once for the covered drafters: nil
  means α = 0, and a listed row's `Accepted[id]` still wins. `SteadyTracker` (the reference
  reading) holds a carry per drafter. At `Batch` it records each member's verify ordinal for that
  pass. `ResultWith` replays the carry to that ordinal and emits `1 + n`. It advances
  `Computed` by the commits of listed and steady verifies alike. A join must have
  `Tokens == W` and `Drafts == W-1`, and a pass of another width is refused.
- **SGLang engine.** `Engine.SetSpeculativeDeltas(true)` is an opt-in that is off by default and
  set before the first pass. With a pricer that implements `DraftWidth() >= 1`, it lets
  `DeltaReady` accept a speculative configuration. Steady verify rows go into
  `AddRows(Computed, W)` and the drafter's rows into `Draft.AddRows(Computed+W, draftWidth)`. A
  member's KV and its `Computed` advance by its committed `1 + accepted`, which the engine
  replays from the same carry. `TestDeltaEngineEqualsFullEngineUnderSpeculation` runs the
  speculative golden configurations at α ∈ {0, 0.35, 0.7, 1}: 8471 passes, 10178 steady
  drafters, 4803 multi-token covered results and no re-joins. Ten of eleven mutants are killed,
  and the survivor is now killed by a contract unit test.
- **What the driver must do (`exp/macrostep`).**
  1. Call `SetSpeculativeDeltas(true)` (through an optional interface) only once it reads
     `SteadyDelta.Width`. Until then, a speculative SGLang run takes listed rows, as today.
  2. Count a steady pass as `Count*Width` tokens and `Count*(Width-1)` drafts.
  3. In `outcome()`, walk only the listed rows. Set
     `Outcome.Steady = &engine.SteadyOutcome{Alpha: acceptance}` and draw nothing for the steady
     drafters.
  4. For each covered drafter, emit `1 + n`, where n comes from that request's carry stepped by
     `AcceptStep` once per verify it took part in, listed or steady, in verify order. The engine's
     `Result` already reports this count, and the driver checks it against its own carry.
  5. Advance the request's progress and its `Computed` by the commits of every result, and drop
     its carry when it finishes.
- **Not done.** The fast scheduler path (`sched/lazy.go`) still refuses speculation, so the
  scheduler lists its rows; only the totals and outcome are deltas. There is no per-member
  next-crossing heap for page crossings under a varying commit. DP-group speculative deltas are
  not covered.
