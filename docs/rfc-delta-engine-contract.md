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
  (progress snapshot, aborts, plugin errors, drains) run again. Guards: the gateway holds no
  request (a scrape may release one) and no plugin is hosted. Measured gain alone: x1.00-1.04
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
- The driver gates deltas off at `StreamInterval > 1`, and the committed DP-attention scenarios
  state `stream_interval: 10`. So the path engages only at interval 1 until the driver covers
  intervals. That is a driver item for `exp/macrostep`: a chunk boundary is a per-request event
  every `StreamInterval` tokens, which H7's lazy outputs can compute.

**A3 Hybrid (Mamba) pools.** No contract change. Without the mamba extra buffer, a decode pass
reads no recurrent state: `prepare_for_decode` clears the batch's tracking fields and stops.
Such a pool now takes the event-driven path.

With the extra buffer (`extra_buffer`, `extra_buffer_lazy`), most recorded hybrid
configurations keep the per-step path for now. The events are known, but not yet written:
- A member's track boundary is a per-request event every `trackGrid` tokens, with
  `SeqLen % grid == 0` at launch. Its prealloc of the other ping-pong slot happens at launch,
  and its `mambaPrefixCacheUpdate` at the result. Between boundaries a member's track index and
  slot do not change.
- The batch's per-row arrays (Indices, BufferIndices, Mask, MaskNextCPU, DecodeBatchIdx) are
  needed only by a reader, through `syncAll` and `ForwardOf`.
- So a member would carry a boundary event on the prep clock, as a finish does. At its pass it
  is processed explicitly, as an in-flight length finish is (`lazyPass.explicit`). That pass's
  result then applies the per-row result body to the boundary rows only.

**A4 Speculative decoding (EAGLE, MTP): proposed, not implemented.** Three layers need changing.
Each one is a change for its owner:

- **Acceptance is not a stream draw.** The driver's `outcome()` (`sim/engine_driver.go`) uses a
  per-request carry: `carry += α·drafts`, `accepted = min(floor(carry), drafts)`. A request's
  accepted sequence is therefore a function of its own verify count, in float64 as the driver
  computes it, and order cannot change it.
  - Proposed contract (additive): `SteadyDelta.Width` (tokens per steady decoder: 1 + drafts;
    0 means 1).
  - Proposed contract (additive): `Outcome.Steady *SteadyOutcome{Alpha float64}`. It states the
    rule once for the covered drafters, instead of `Accepted[id]` per row.
  - The engine keeps each member's carry, replays the driver's float steps for it, and puts the
    member's finish on its clock at join. The cost is O(remaining tokens) of scalar work, once.
  - The driver's `outcome()` would walk only listed rows. A steady drafter's carry is
    materialized when it is read (H4/H7, `exp/macrostep`).
- **Kernel.** `initDecodeBounds` refuses `k.speculating`. Totals for verify-width decodes and
  for the drafter's passes (`DraftPaddedTokens`) need a width-W form of `DecodeTotals`. That
  change is in `substrate/kernel` and needs a byte-identity proof on every speculative scenario.
- **SGLang engine.** A verify pass commits 1 + accepted tokens per member, so its KV pages and
  page crossings advance by a varying amount. The page-residue histogram then becomes a
  per-member next-crossing heap, keyed on the member's own accepted sequence.
