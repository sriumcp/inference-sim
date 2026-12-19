# Host boundary: what stepmodel's step time covers, and what BLIS still charges

B = this repository at the worktree head. V = vllm@3b3ffc977c2a (BLIS's pin, `stack.json`).
The step IR (`--exp-step-ir`, `engines/vllm/vllmengine/exp_stepcost.go`; the retired BLIS_EXP_STEPCOST_CMD pipe before it) replaces one quantity:
the value `kernelPricer.StepTime` / `StageTimes` return (`B:engines/vllm/vllmengine/vllmengine.go:1005-1007,1064-1066`).
So stepmodel's `t` has to hold exactly what that value held, and nothing BLIS adds around it.

## 1. What BLIS puts inside the step value. The hook replaces all of it, so stepmodel prices all of it.

BLIS's vLLM step value is the kernel estimate's `NoOverlap` (`B:engines/vllm/core/kernelmodel/classes.go:19-23`,
`kernelmodel.go:1082`). Inside `B:substrate/kernel/kernel.go:639` `StepTime`, it is:

| BLIS term | where | vLLM work it stands for | stepmodel term |
|---|---|---|---|
| device time of every kernel | `kernel.go:639-` | GPU kernels | `G`, the sum over ops of the launch prices from theta (`launch.launch_time`, waves form) |
| `launchSeconds`: host_launch_per_kernel × kernels | `kernel.go:1833` | CPU issue of each launch | `H`: (1-graph)·t_host per eager launch, plus host_ops·t_pyop |
| host_launch_eager_per_layer/kernel, host_replay_graph_per_step (`hostPerStepSplit`) | `step.go:330-470` | eager vs graph issue | `H` += t_host per CUDA-graph replay (FULL: 1; PIECEWISE: 2·NL+1 under torch.compile, NL+1 for breakable graphs, both GUESSED; drafter passes 1..k-1: 1 each) |
| `schedulerHost` (host_step_per_request × reqs; async: only max(0, host − device)) | `async.go:21-31` | EngineCore schedule + update_from_output | `chain`, `update` (section 3) |
| `processorHost` | `step_terms.go:493` | input preparation on the host | inside `chain` (prepare_inputs and prepare_attn counts) |
| `hostAwaited` (sampling waits for the host on structured-output steps) | `async.go:64-76` | deferred sample_tokens | not priced: `vllm bench serve` sends no structured output, so `AsyncScheduler._update_after_schedule` never defers (V:vllm/v1/core/sched/async_scheduler.py:18-62) |

The composition, re-derived at V, is `t = max(G, H + chain, update)` (recipe `compose`). V runs async scheduling by default with the
mp executor (V:vllm/config/vllm.py:1864-1891). The batch queue has depth 2 (V:vllm/config/scheduler.py:304).
`step_with_batch_queue` schedules and issues step n+1 while step n runs on the GPU, and runs `update_from_output(n-1)` beside it
(V:vllm/v1/engine/core.py:774-900). Two conditions keep this steady state:
- the GPU never waits on the host when `H + chain <= G`;
- the update of the previous step never gates when `update <= G`.

This is the same max that BLIS's `schedulerHost` uses: it adds host time only above device time.

## 2. What BLIS charges outside the step value. It stays BLIS's, and stepmodel must NOT price it.

| BLIS term | where applied | coefficient (`substrate/registry/coefficients/cost-model-host-overheads.yaml`) | vLLM work, and why it is off the step |
|---|---|---|---|
| `QueueingTime` / `AdmissionDemand` | `B:sim/engine_driver.go:537-545`, `substrate/kernel/kernel.go:2111-2134` | host_admission_per_request, host_admission_per_token[_rust_frontend] | Tokenization and request processing run in the API-server process before the request reaches EngineCore's input queue (V:vllm/v1/engine/async_llm.py add_request → input processor) |
| `OutputTokenProcessingTime` | added to token report times only, so steps are not delayed (`engine_driver.go:1160,1207-1216,1287,1300`; `kernel.go:2136`) | host_output_token | Detokenization runs in the API server's `output_handler` → `OutputProcessor.process_outputs` → `detokenizer.update` (V:vllm/v1/engine/async_llm.py:888-960, output_processor.py:766-870) |
| `PostDecodeFixedOverhead` | added to E2E (`engine_driver.go:1445`; `kernel.go:2139`) | host_completion | Request finalization in the API server |
| async one-step admission/release lag | the simulator's, not the kernel's (`async.go:15-20` comment) | - | stepmodel's `t` is the steady cycle time, with no lag term |

**No double counting.** stepmodel prices only work in the EngineCore process and the GPU workers: schedule, RPCs, prepare,
launches, device, sampler, drafter and update.

**No gap, with two exceptions.** Neither side prices these yet:
- (a) EngineCore's I/O threads. They deserialize requests (`process_input_sockets`, V:vllm/v1/engine/core.py:2274-2380) and
  serialize outputs (`process_output_sockets`, :2381-) in the EngineCore process, and contend with the busy loop for the GIL.
- (b) The pickling of `SchedulerOutput` over the shared-memory message queue to the workers. Its per-request part sits in
  `chain` as op counts, but its per-byte part (new-request prompt token ids) is not priced.

Both are section-4 candidates.

**Registry coefficients the hook does not use.** host_launch_per_kernel, host_launch_eager_*, host_replay_graph_per_step and
host_step_per_request are not read under the hook. stepmodel uses theta's t_host, t_pyop and t_launch in their place.

## 3. Host terms inside the step: code-analysis counts × host coefficients

All counts were read at V. Counts marked GUESSED are op-equivalents from reading the code path, not instrumented. B_r is the
number of requests in the step.

| term | work (V cite) | count | coefficient | in theta? |
|---|---|---|---|---|
| eager launch issue | every launch outside a CUDA graph: ATen/Triton dispatch + cudaLaunchKernel | 1 per eager launch (from the lowering) | t_host (21.9 µs in r2-light) | yes |
| framework ops inside a launch's issue | launch rows with `host_ops` | per lowering | t_pyop (1.62 µs) | yes |
| graph replay | `cudaGraphLaunch` per captured piece (V:vllm/compilation/cuda_graph.py; piecewise split ops V:vllm/config/compilation.py:971-995,1357-1386) | FULL 1; PIECEWISE 2·NL+1 / NL+1 (GUESSED) | t_host | yes (same unit: one host-issued launch) |
| device gap per launch | GPU front-end per kernel | per launch | t_launch (1.88 µs) | yes (device side, inside G) |
| schedule | `Scheduler.schedule` + `_make_cached_request_data` (V:vllm/v1/core/sched/scheduler.py) | 15 + 10·B_r (GUESSED) | t_pyop | yes (approximation: Python statements priced as framework-op equivalents, see C2) |
| async placeholders | V:vllm/v1/core/sched/async_scheduler.py:18-62 | 4·B_r (GUESSED) | t_pyop | yes |
| two RPCs (execute_model, sample_tokens) over the shm MessageQueue | V:vllm/v1/executor/multiproc_executor.py; V:vllm/distributed/device_communicators/shm_broadcast.py | 2×5 + 1·B_r (GUESSED) | t_pyop (+ C1 for bytes) | partly |
| worker update + staged writes | V:vllm/v1/worker/gpu/model_runner.py:1491-1721; block_table.py:138-224 (incremental) | 10 + 3·B_r (GUESSED) | t_pyop | yes |
| prepare_inputs / attention metadata | V:model_runner.py:1491-1721 | 35 + 2·B_r (GUESSED) | t_pyop | yes |
| H2D of step inputs | async copy of positions, ids and seq lens | B_r·64 + T·8 bytes | pcie_alpha + bytes / pcie_bw | yes |
| sampler dispatch | V:vllm/v1/worker/gpu/sample/sampler.py:225-355 | 10 + eager launches | t_pyop, t_host | yes |
| drafter dispatch (MTP) | V:vllm/v1/worker/gpu/spec_decode/*/speculator.py | +10 per step (GUESSED) | t_pyop | yes |
| update_from_output (previous step) | AsyncOutput D2H on copy_stream + `tolist` + update loop (V:vllm/v1/worker/gpu/async_utils.py:117-221; scheduler.update_from_output) | 20 + 6·B_r (GUESSED) | t_pyop (+ pcie for D2H, negligible: B_r·8 bytes) | yes |

**Sums.** chain = (80 + 20·B_r)·t_pyop (+10 with a drafter) and update = (20 + 6·B_r)·t_pyop. Both are in the recipe as
`HOST_COUNTS`.

**Prefill counts.** New requests add the per-request schedule work once, which the per-request count covers. Their prompt
bytes are C1.

## 4. Candidate new host coefficients (GATES.md amendment 8). None is admitted, and none has a value.

Wherever the unit of work is the same, the existing coefficients are used:
- every launch issue and graph replay → t_host;
- framework ops → t_pyop;
- host↔device copies → pcie_alpha, pcie_bw.

Two units of work have no existing coefficient.

**C1. host_serialize_bw: CPU bytes/s for serializing a Python payload of int lists (pickle / msgpack).**
1. *Physical meaning.* One CPU core's throughput for `pickle.dumps` / msgpack of lists of Python ints: the SchedulerOutput's
   new-request `prompt_token_ids`, sent to the workers, and EngineCoreOutputs to the API server.
   - Units: bytes/s.
   - Range: about 0.1-1 GB/s on a current x86 server core. Measure it with a `pickle.dumps(list(range(n)))` microbenchmark on
     the host CPU SKU, which bounds it.
2. *Keyed to the host CPU SKU only.*
3. *Not a patch.*
   - The payload size is a code count: prompt tokens × the per-int serialized size, from V:vllm/v1/core/sched/output.py
     NewRequestData plus the shm MessageQueue pickle path.
   - It is systematic across engines that share the CPU: SGLang sends TokenizedGenerateReqInput over ZMQ with pickle.
   - The lowering gap is ruled out because the bytes are counted, not fitted.
4. *Identified by* host-bound steps that admit long prompts: FPM development rows (MiniMax-M2.7, vLLM 0.25.1) whose new
   prompt tokens are large while device time is small (chunked prefill of a 1-2 k chunk at TP4). The microbenchmark range
   bounds it. Under async scheduling the cost is hidden unless `H + chain > G`, so rows that identify it may not exist.
   **Status:** unpriced (`UNPRICED` in the recipe). Do not admit it unless those rows show a residual systematic in prompt
   bytes across ≥2 families.

**C2. t_pystmt: CPU seconds per interpreted Python bytecode-level operation in engine bookkeeping loops.**
1. *Physical meaning.* The per-request scheduler and update loops are pure CPython, with no ATen dispatch. Their unit of
   work, one interpreted statement group, is cheaper than t_pyop's unit, one framework op through the torch binding.
   - Units: seconds per op.
   - Range: about 30-300 ns per bytecode-level statement on current x86 server cores (pyperformance-style microbenchmark).
2. *Keyed to the host CPU SKU (and CPython build) only.*
3. *Not a patch, if* the per-request counts in section 3 are re-expressed in statements by instrumenting (or reading) the
   loops at V. Today they are GUESSED op-equivalents priced at t_pyop, so a gap here is first a count gap. That must be
   closed before C2 can be admitted.
4. *Identified by* decode steps where host time dominates: G < chain. These are large B_r with a small model and small
   TP-local work, e.g. the FPM MiniMax-M2.7 tp2 decode rows at the largest batches. The slope of step time vs B_r beyond the
   device slope identifies it.
   **Status:** not introduced. t_pyop prices these counts now, which overstates per-request host work if C2 < t_pyop. That
   only matters when the step is host-bound.

**What is not proposed.**
- The registry's host_output_token, host_completion and host_admission_* stay BLIS's, outside the step (section 2).
- GIL contention from the EngineCore I/O threads is a structure question, not a coefficient: its work is bytes, so C1. It
  stays an open gap until C1 is resolved.

## 5. Protocol limits that affect the boundary

- The batch rows carry `[Scheduled, Computed]` only, with no Drafts or PromptLen. stepmodel therefore classifies a row as
  decode when `new <= 1 + k` and `ctx > 0`, which is vLLM's own reorder threshold. A final prefill chunk of ≤ 1 + k tokens is
  priced as a decode.
- The init settings carry the engine block, but not the parallel block's `enable_expert_parallel`. For an EP config, start
  the hook with `stepmodel.py --serve --ep <n>`.
- DP > 1 and PP > 1 are refused by the hook, so the DP8 configurations (deepseek-v4-pro near the pin and at 0.21.0
  DP8+EP; minimax-m3-mxfp8 DP8) stay baseline-only.

## 6. Round 10: synchronous scheduling and the per-request counts
The pure-tp4 FPM cell runs async_scheduling false (its logged config). Its decode window is serial: chain + update +
max(H, G) (shared.fpm_host_counts). The per-request counts of FPM_HOST_OPS are C2-unit work (Python statements); with C2
not admitted they are priced 0 (shared.FPM_PER_REQ_PRICED), not at t_pyop, which overstated them ~15x (ITERATIONS.md
Round 9 item 2). This is an unpriced gap, not a fit.
