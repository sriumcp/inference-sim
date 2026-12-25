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

**Scope in, every feature (maintainer decision, step 6):** macro-stepping (H6) covers DP groups
(with expert parallelism), pipeline parallelism, speculative decoding and MTP, Mamba/hybrid
models, KV connectors and offload, P/D, LoRA and SGLang. It runs the same per-step code, so no
feature needs its own window rule (see H6).

**Scope out, for the engine's event form (H3) only:** DP groups, pipeline parallelism,
speculative decoding, Mamba, KV connectors and LoRA still state full batches to the driver, and
SGLang keeps the full-batch path. That is a cost, not a fidelity limit: their steps are exact and
macro-stepped. Extending H3 to them is open; H6's measurement (below) bounds what it can buy.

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
- **Responsibility:** an instance event runs the instance's later events inside it while the
  host can prove the loop would have run each of them next with nothing in between
  (`sim.EngineDriver.ProcessNextEventWithin`, `sim/cluster/macro_step.go`). Each step is still
  scheduled, priced (by its own call, so its time is the per-step float result) and applied by the
  same code in the same order, so every decision and time is the per-step one by construction.
- **Window bound, composed:** the window runs its next event at t only when every part allows it.
  Driver parts (`driverBounds`): the event runs (not a dropped no-op); the engine has not refused.
  Host parts (`windowBounds`): t is within the horizon; no cluster event at or before t (arrivals,
  router scrapes and ticks, transfers, plugin and autoscaler wakes; cluster events win ties);
  no other instance's event at or before t; no progress snapshot due; no completion, drop,
  timeout or recorded completion on the event's members (a DP replica's ranks) since the window
  began; no drain, gateway abort, plugin error or token release pending. Every feature's events
  are queue entries, so a feature bounds windows by queueing events: a KV transfer's completion,
  an adapter load, a rank's step, a stage drain. Nothing feature-specific is in the bound.
- **Fallback:** none by feature. A window ends at the first part that refuses; the next event
  then runs from the host's loop, as before.
- **Evidence:** a rapid differential test (macro vs per-step, compat engines; random arrivals,
  bursts, caps, KV sizes, seats, horizons, progress snapshots, arrivals tied to window instants)
  with an oracle that rescans every queue for each windowed event; a CLI differential test per
  feature (DP+EP, PP, MTP, offload, P/D, hybrid, LoRA, cluster, closed loop, SGLang, replay with
  INV-13); byte identity on the bench matrix; mutation checks on each bound.
- **Finding:** windows are short. The embedded router scrapes each instance every 50 ms and
  decode steps take 6-80 ms, and arrivals bound them too, so 0-76% of instance events run in a
  window and each saves only the host loop's per-event work; the engine's per-step cost
  (O(running), mostly the scheduler's per-request output append) is unchanged. Measured
  speedup is about x1.0-1.1. A larger gain needs both an engine that advances steady decoders
  lazily across a window (per-request state touched only at events) and scrapes answered as of
  their time, so that read-only scrapes stop bounding windows.

**H7 Lazy steady decoders and as-of-t observations (step 7).** H6 measured that a window saves
only the host loop's work: the engine still touches every running request every step
(`sched.Scheduler.update`'s output append, the running loop, `vllm.Engine.apply`'s sampled list,
`core.Core`'s Samples), and the router's 50 ms scrapes end most windows. H7 removes both, and
only together do they pay.

- **Contract, lazy advance (vLLM port, behind the delta capability):**
  - a running request that is a steady decoder and quiet (`quietDecode`) is stored as
    (base step s0, NumComputed c0, len(Output) o0); at step s it has NumComputed c0+(s-s0) and
    Output o0+(s-s0) tokens, the tokens being its assigned outputs (`engine.Request.Output`),
    which are known in advance;
  - the scheduler keeps a min-heap of each lazy request's next event step: the first step its
    `kv.Manager.DecodeQuiet` bound breaks (a new block, a block to cache, a window's skipped
    block), its max_tokens or max_model_len cap, and its EOS (the last assigned token). A step
    runs the per-request body (materialize, then vLLM's code) only for the requests whose event
    step it is, in running order; every other steady decoder schedules one token, as now;
  - per-step totals stay O(1): Count and Context advance by the steady count, Longest by one,
    and each `DecodeBound`'s Bounded term by the decoders whose context crosses a multiple of
    its Entry that step (a per-bound histogram of context mod Entry; a capped term leaves the
    histogram at its cap step, which is an event);
  - the sampled-request lists the engine and core build per step list only materialized
    requests; covered (steady) decoders are counted, as the delta result already states them.
- **Events that force materialization:** a request's own event step (above); preemption (victim
  choice reads the running list's order, which is kept, and the victim's tokens); a finish,
  abort or timeout; admission or re-admission; leaving the steady set (a prefill chunk, drafts,
  a connector or Mamba group, a LoRA change); any reader of per-request state (`Snapshot`'s
  per-request fields, KV events that carry token hashes, the driver's settle); the end of the run.
  Features outside H3's event form keep materializing every step (no change for them).
- **Contract, as-of-t observations (as built):** a router scrape (a daemon `CallbackEvent` at
  `cluster.PriorityGatewayScrape`) no longer ends a window. The window's last bound
  (`observationsThrough`) runs each scrape at or before the window's next event in place, at its
  own time, after every other bound has allowed that event: no other instance has an event at or
  before it and the window's instance has run every event before it, so the scrape reads exactly
  the per-step state, whatever families it reads, and needs no log and no second heap (the
  planned design; the in-place run is exact by construction and simpler). Any other cluster event
  at or before the next event ends the window; after each scrape the loop's between-event checks
  (progress snapshot, aborts, plugin errors, drains) run again. The router's other daemon
  callbacks (its timers, and its intake of KV events) run in place too, and with requests held:
  one that dispatches, rejects or evicts a request ends the window there. Guard: no plugin is
  hosted. Measured gain alone: x1.00-1.04
  CPU (the windows it lengthens still pay the engine's per-request work per step).
- **Evidence (planned):** the step-3 lockstep differential (`TestDeltaPathDifferential`) with the
  lazy path on, comparing every batch, result, block ID and running order at every step; a rapid
  property test with random arrivals and scrape intervals that the materialized state at every
  observation equals the per-step state; INV-1, INV-6, INV-13; byte identity on the 19 cases;
  a mutation per heap key, histogram term and guard.
- **RESUME (state at the end of session 2):** done and pushed on `exp/macrostep`: H6 windows
  (`sim/engine_driver_macro.go`, `sim/cluster/macro_step.go`), allocation cuts, GC pacing
  (`cmd/blismain/gc.go`); `fork/exp/sim-speed` merged (router fork pinned at the exp/scrape-speed
  head); the bench in `scripts/bench/` (`prep.sh`, then `cpurss.sh <A> <B> 3`: min-of-3 CPU,
  CPU per output token, peak RSS, byte identity); H7's as-of-t half (scrapes run in place,
  above, with `TestMacroStepping_ScrapesReadThePerStepState`). Not started: the lazy advance.
  Its ceiling, from CPU profiles of the merged build: the vLLM engine's schedule and complete
  are 16% (single_1k8k) to 29% (conc256, smallkv) of a run's CPU, of which `kv.Manager.Allocate`
  at block boundaries stays; so the lazy advance can give at most about x1.2-1.3 on those cases.
  It touches about 90 reader sites of `Request.Output`, `NumComputed` and the block hashes in
  `sched`, `vllm`, `engine` and `kv`; each must materialize first or read the lazy form. Order of
  work: (1) a `lazy` record and `materialize(r)` in `sched`, called at the top of every reader
  (start with an assertion mode that materializes everywhere and is byte-identical, then remove
  calls one reader at a time under `TestDeltaPathDifferential`); (2) the event-step heap from
  `DecodeQuiet`'s bounds, caps and EOS; (3) `update`'s skip of lazy requests; (4) `apply`'s
  Samples over materialized requests only, with a steady count.
## 3. Trade-offs

- **Interfaces at the coarse boundary, concrete slices inside.** I measured on the pinned Go release,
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
H7 (lazy steady, as-of-t) depends on H3, H6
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
- `StreamInterval > 1` (the committed DP-attention scenarios state `stream_interval: 10`) is
  covered on `exp/macrostep`: the driver writes a steady decoder's grouped client chunks when
  it settles the request (`cover`), step by step as `apply` writes them, so the delta path no
  longer turns off at intervals above one.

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

**A4 Speculative decoding (EAGLE, MTP): kernel, contract, driver, SGLang and vLLM implemented.**
The driver opts in (`engine.SpeculativeDeltas`); today's Results are unchanged.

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
- **What the driver does (`sim/engine_driver.go`; `exp/spec-delta`).**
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
- **Driver evidence.** `TestEngineDriver_DeltaEngineRunsAsItsFullForm` draws drafts and acceptance
  in [0, 1]; the FIFO fake states steady drafters and lists some entries and results it could
  cover (`Differ.List`, `Except`). Mutants of the carry, the outcome's settle, the rule and both
  width counts (`BusyOf`, `Batch.Tokens`, which counted a drafter as one token) are killed.
- **vLLM.** A verify of all K real drafts by a request the previous batch ran is a steady drafter
  of width 1+K, priced by width totals (`DraftTotalsPricer`); each request keeps the carry,
  stepped at every verify in completion order, and stays while its Computed advanced by the
  commits read since its last entry (under async scheduling its first stay re-joins). The
  scheduler's event-driven path covers verifies (`sched.quietVerify`). `SteadyTracker` now
  replays each listed verify at its own drafts. Evidence: `TestDeltaPathDifferentialUnderSpeculation`
  (budgets of a few verifies, async and sync, acceptance 0..1, every batch, result, block and
  metric per step) and `TestDeltaBatchesPriceAsTheirFullForms` on the repository's MTP scenarios.
  Under pipeline stages the verifies are stated in lanes as one-token decoders are; a request's
  carry is its own whatever lanes its verifies ran in (`TestDeltaPathDifferentialUnderPipelineStages`).
- **SGLang (exp/spec-delta-sg, merged).** Attention-DP groups state steady drafters; the fast scheduler path runs verifies, with per-member page-crossing events. Formerly not done: the fast scheduler path (`sched/lazy.go`) still refuses speculation, so the
  scheduler lists its rows; only the totals and outcome are deltas. There is no per-member
  next-crossing heap for page crossings under a varying commit. DP-group speculative deltas are
  not covered.

## 6. Refusals and fast-path accounting

No fallback from a fast path is silent (R1). An engine whose `DeltaGate` declines states why through the optional
`DeltaRefuser` (`DeltaRefusal() string`, a fixed sentence; `engine.DeltaRefusal` names the host's reason for an
engine with no capability or no stated reason); every in-repository gate implements it
(`internal/fastpath` `TestEveryDeltaGateStatesItsRefusals`). The driver counts delta and full steps, the events
macro windows cover and why each window ended (the driver's bounds and the host's `windowBounds`, by name), and the
cluster the scrapes run in place; the run adds the layered core's memo hits and the GC pacing. The report is the
Result's `runtime.fast_path` (outside INV-6's comparison) and one line on standard error, loud (a warning) when an
instance stepped in full. `testdata/fastpath/exemptions.yaml` lists each known refusal with its scenarios and the
issue that tracks it; the coverage gate holds every scenario to it and `blis score` refuses any other. The merge
checklist, and what covering pipeline stages takes, are in `substrate/registry/experiments/invariance/PLAN_R4.md`.
