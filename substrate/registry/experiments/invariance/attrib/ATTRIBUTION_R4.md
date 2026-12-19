# Attribution of the remaining e2e error (round 4, W6a)

Experiment-only. **Dev cells only** (round-3 `cells_dev.yaml`, θ of record r11a); no held-out value was opened. The
round-4 cells (`cells_r4_dev.yaml`) have no hook runs yet; section 4 says which findings carry over to them.
Scripts: `attrib/decompose.py` (per-family signatures, Σ|err| shares, rerun comparison), `attrib/stepmix.py`
(step-kind decomposition from each Result's `reports.engine.cluster.class_shares`), `attrib/test_forwarding.py`.
Inputs: `e2e/results/score-dev-r11a.json`, `hook-dev-r11a/`, `baseline-dev-ir2/`, and the counterfactual rerun
`score-dev-a1fwd.json` (fix A1, snapshot `91ba96bd7`).

## 1. The suspected driver, tested

"Prefill-carrying steps are priced too cheap under load": **true, but not as a general mixed-step or composition
error.** `stepmix.py` compares hook and BLIS-today mean step times per step kind on the same cells (BLIS today gets the
TTFT of these families right at c <= 4):

| family | mixed-step hook / BLIS | decode-step hook / BLIS |
|---|---|---|
| gpt-oss (all versions, TP1-TP4) | **0.52-0.65** | 0.86-1.02 |
| MiniMax-M3 TP4 / TP8 | **0.56 / 0.65** | 0.91 / 0.85 |
| DSV4 v0.25.1 TP8 | **0.37** | 1.25 |
| Kimi-K2.5, MiniMax-M2.5, Qwen3.5, Gemma-4, DSV4 v0.21 | 0.9-1.16 | 0.37-1.36 |

The under-pricing sits in three families, with three different causes (A1, A4, A3 below); every other family's
prefill-carrying steps are priced like BLIS today. Two more checks rule out host and client terms as the cause at low
load. (1) The gpt-oss TTFT deficit at c4 grows with ISL and shrinks with TP (8k minus 1k: 20, 12, 8.5, 6.5 us/token at
TP1/2/4/8), so it is device work. (2) After fix A1, gpt-oss TP1 8k c4 TTFT is 355.9 ms against 352.6 measured, which
leaves at most a few ms for tokenization, IPC, detokenization and the client (mechanism (c)/(d) at low load).

## 2. Ranked mechanisms

Rank = error reduction x cells. "Share" is the mechanism's cells' share of Σ|err| on the metrics it moves (an upper
bound on its gain, additive across disjoint rows; `decompose.py`). "Rerun" is a real counterfactual.

| # | mechanism | layer | owner | cells | evidence | estimated gain | proposed fix |
|---|---|---|---|---|---|---|---|
| 1 | **A1 run's MoE backend never reached the recipe.** `expressible()` drops env/keys BLIS can't state; the IR init is BLIS's. gpt-oss lost `VLLM_MXFP4_USE_MARLIN=1` (priced on OAI Triton, the run used Marlin MXFP4); M3's Marlin MxFp8 was never stated; MM2.5 TP4 lost `moe_backend=triton` + DeepGEMM/FI-blockscale env; `sampling` never forwarded | L6 config (harness) | **W6a, done** (`91ba96bd7`) | 65 IX (gpt-oss 43, M3 22) + MM2.5 12 | gpt-oss TP1 8k prefill: Triton 175 ms, Marlin 357 ms, measured c4 TTFT 353 ms; server.log names Marlin | share: IX TTFT 76%, tput 72%. Rerun (83 cells): IX TTFT 34.1 -> 15.0%, tput 16.0 -> 12.0%, TPOT 13.6 -> 13.6% (bias -11 -> +7%), ITL 9.6 -> 15.0% (A9 exposed) | done: `stepir.py --recipe-settings`, run_e2e forwards what BLIS did not state; derived rule M3 marlin |
| 2 | **A9 gpt-oss Marlin decode over-priced: NOT the Marlin lowering (section 8.2).** `lower_marlin` + r11a predicts the measured Marlin MXFP4 kernel rows (v0.24, same kernel source as v0.21) at median log(pred/meas) +0.007, +0.03 at T<=5; the gpt-oss step after A1 stays +17% (c<=4) to +37..54% (c16) | located (8.2a): experts role (Marlin GEMMs) x0.67 vs e2e; composition refuted; kernel rows disagree | layered core | 43 gpt-oss | B=4 Marlin 129 us/layer vs measured-row equivalent ~134 us; B=16 348 us | ITL/TPOT on gpt-oss | per-op attribution of one gpt-oss decode step (trace tier); the mma_trans count fix (8.2) waits for a theta refit |
| 3 | **A10 CI admission at c128: capacity knife-edge, not a port bug (section 8.3).** Align-mode split and hybrid hit rule are oracle-diff-tested at the pin (sched goldens `mamba-align-*`, pass); the 159 image commits do not touch them. In BLIS, KV capacity -5.5% (util 0.95: 6.00M -> 5.66M tokens) flips Qwen3.5 whole-run hits 43% -> 0% (LRU sequential scan over warm-ups + 256 prompts) and throughput 530 -> 334 tok/s/GPU (measured ~317-330) | L6 memory accounting (+-5%) + data | data (server.log KV size) | 17 CI | TTFT stays -95% at u95: a queue mechanism remains open | CI tput (qwen3.5 +60% -> ~+5%) once capacity is known | CI server.log "GPU KV cache size"; not stateable as a fix without it |
| 4 | **A4 M3 prefill kernels** (cute_dsl MoE priced as Triton; MXFP8 as bf16 over 1-byte weights; MSA lowered at v0.24 params; all guessed) | L3/L4 kernel | layered core | 22 IX | excess grows with ISL, ~1/TP; Marlin (A1) adds 70 ms at 8k (217 -> 288) but measured is 448-525 ms | IX TTFT share 29% before A1; after A1 the M3 TTFT ratio moves only 0.51 -> 0.55 (TP8): A4 is the remaining driver | kernel rows for MSA prefill and Marlin MxFp8 MoE at M >= 1k; CI trace tier for the op sequence of the custom image |
| 5 | **A2 MM2.5 TP4 PIECEWISE decode host over-PRICED, not over-counted (section 8.1).** Counts at the pin match the recipe (piece glue 1 + 12; FA attention pair ~20 + 21; the FlashInfer-XQA pair the run states is larger). The earlier "4x over-count" compared the pair count with the kv-update half and was wrong | θ HostCPU (`t_frame`, a cheap metadata-binding class) | layered core (θ) | 12 IX | ~4150 host units per step; measured ITL needs <= ~1.9 us per unit vs t_pyop 2.96 | IX ITL share 31%, TPOT 25% | identify `t_frame` (CPU microbenchmark on the serving CPU class, or PIECEWISE-vs-FULL step pairs); W4 carries counts in three classes |
| 6 | **A7 Gemma-4 decode at B=128, d=512 FA4 fp8-KV dequant (guessed)** | L3/L4 kernel (attention) | layered core | 5 CI | hook decode 36.6 ms, BLIS 99.4 ms; measured ITL implies ~53 ms; global layers d 512 run FA4 SM90 fp8_kv_dequant, lowering guessed (`dep`, combine tile) | CI ITL share 62%, TPOT 62%, tput 45% | FA4 SM90 d=512 fp8-KV decode kernel rows |
| 7 | **A5 TP8 MLA/EP decode over-priced** (Kimi-K2.5, DSV4 v0.21 at c >= 4) | L3/L4 kernel or collectives | layered core | 14 IX | decode hook/BLIS 1.10-1.36; ITL +9..+35% (BLIS -11..+5%) | IX ITL share 15% | per-op step attribution on FPM-style decode rows for an MLA model (none in dev); MLA decode + NCCL ~12 us fixed cost (ROUND3 §7.6) |
| 8 | **A3 eager (compile-off, breakable) prefill host not counted** (DSV4 v0.25.1). 512-token chunk: G 72.7, H 20 ms; v0.21 prices about 228 ms/chunk from 3599 eager launches, and both measure about 230 ms. `compose` skips `piece_pyops` for breakable graphs and the recipe counts no per-module Python for compile-off prefill | L6 host counts (recipe) | layered core | 3 IX (+ r4 DSV4 cell) | TTFT -60%, mixed hook/BLIS 0.37 | IX TTFT share 5% | count the eager module-forward framework ops for compile-off prefill as v0.21's recipe does (code analysis, `vllm-0.25.1` recipe) |
| 9 | **A6 run artifacts**: both pricers miss TTFT by >70% | client/run (d) | data / PREREG | 8 (4 IX, 4 CI) | identical-args neighbours differ 3x (gpt-oss TP1 8k c16: 1207 ms on v0.20.2 vs 374 ms on v0.21.0); server logs show 15-41 waiting requests at ~1% KV use (warm-up overlap or stalls) | IX TTFT share 11%; CI tput 51% (qwen3.5) | name them in the next PREREG amendment as not scoreable, or model the client's warm-up overlap; not a pricing fix |
| 10 | **A8 MiniMax-M2.5 TTFT low in both pricers** (-11..-38%) | open (L6 host or scheduling) | open | 18 IX | mixed-step hook/BLIS 0.91-1.15, so not step-model specific; TP4 1k c2: measured 105 ms vs 37 ms priced prefill | IX TTFT share 12% | price `[[8192,0]]` at TP4/TP8 against the c1 cell; check the untuned Triton config path for T > max_capture (eager) |

(c) Host gaps between steps: no evidence of a missing inter-step gap at low load (gpt-oss TTFT after A1 within 1%; the
c4 decode deficit before A1 was the MoE backend). Under async scheduling the window is max(G, H + chain, update);
A2 and A3 are where H is wrong, not the gap.
(d) Client semantics: lengths, warm-up and concurrency follow the clients; the only client-side residual found is A6.

## 3. Fix implemented (A1)

`91ba96bd7`: `step/stepir.py --recipe-settings JSON` merges the run's unstatable engine keys and env into the settings
the recipe resolves from; the IR keeps BLIS's init (so `CheckInit` is unchanged) and records them under
`generator.recipe_settings`; they enter the IR cache key only when given (existing IRs keep their keys).
`e2e/run_e2e.py forwarded_settings()` forwards everything `expressible()` dropped plus the cells' recipe-only
settings (`sampling`, previously never forwarded). `e2e/derived_settings.yaml`: M3 `moe_backend: marlin` from its
server.log. Tests: `attrib/test_forwarding.py` (5 tests, mutation-checked). No file under substrate/kernel,
contracts, cmd or engines changed; BLIS-today pricing is untouched (R10). Merge: the experiment branch owner.

### A1 rerun: full dev score (`attrib/score-dev-a1fwd-full.md`; r11a with the 83 rerun cells replaced)

| source | metric | BLIS today | step model before (r11a) | step model after (A1) | n |
|---|---|---|---|---|---|
| InferenceX | TTFT | 13.9% (-10%) | 34.1% (-34%) | **15.0% (-13%)** | 102 |
| InferenceX | ITL | 9.8% (+2%) | 9.6% (-0%) | 15.0% (+14%) | 102 |
| InferenceX | TPOT | 7.3% (-2%) | 13.6% (-11%) | 13.6% (+7%) | 102 |
| InferenceX | tput/GPU | 6.8% (+2%) | 16.0% (+14%) | **12.0% (-6%)** | 102 |
| vLLM CI | TTFT / ITL / TPOT / tput | 45.3 / 22.3 / 20.2 / 16.1% | 50.5 / 15.3 / 9.9 / 40.5% | unchanged (A1 touches no CI cell) | 17 |

BLIS today is unchanged by construction (R10). Per family (`attrib/decompose-a1fwd.md`): gpt-oss c<=4 TTFT/measured
0.54-0.78 -> 0.93-1.10, and the mixed-step signature TPOT-ITL -0.12..-0.15 -> -0.10..+0.00, which verifies the
"prefill-carrying steps too cheap" finding for gpt-oss and locates it in the MoE backend. The cost is ITL: gpt-oss
c<=4 ITL -0.13 -> +0.15..+0.17, which is A9 (Marlin decode over-priced), now the top ITL driver. One cell
(gpt-oss v0.22.0 TP2 8k c16) panicked once in `driverStepEnd` and passed on an identical rerun (exit 0), most
likely an IR read while a sibling cell was writing it; it is scored from the rerun.

## 6. A10 settled by code analysis (vLLM CI TTFT, all 17 dev CI cells and the 8 r4 CI cells)

Sources: vLLM `3b3ffc97` (`~/.cache/blis-invariance/src-vllm-pin`), perf-eval `a685abb` (`lib/run_vllm_bench.sh`,
`workloads/*_h200.yaml`), the dev CI rows (`vllm-perf-eval/raw`, H200 rows only; the API also returns MI355X rows
for the same commits, which the cells correctly exclude).

**(b) What the benchmark sends.** `vllm bench serve --dataset-name random --random-input-len 8192
--random-output-len 1024 --ignore-eos --num-prompts N --max-concurrency 128`, no `--seed` (default 0), so every
repetition sends the same prompts; `repetitions: 3` loops on the same server with no restart and no cache reset
(`run_vllm_bench.sh:150-225`); each rep runs `num_warmups: 128` warm-ups, each with a fresh `cache_salt`
(`vllm/benchmarks/serve.py:76-83,982-992`), and one salted ready check (`:939-969`); the value is the median of each
field over the reps (`aggregate_perf.py`). **The harness already expresses this with BLIS knobs**: a phased trace
(`run_e2e.write_trace`, protocol `repetitions`) where main request i of every rep is prefix group i with its whole
prompt as the prefix, and the warm-ups are fresh groups. Only the ready check is unmodelled (one request). Classification:
**no harness or cell error.** Server args match the cells (gpt-oss `--max-model-len 32768 --max-num-seqs 512`,
Qwen3.5 `--max-num-seqs 256 --language-model-only`, N 256 for Qwen3.5 and 512 otherwise); prefix caching is on by
default at the pin (`engine/arg_utils.py:3159-3161`, `config/cache.py:271`), so the cells' `enable_prefix_caching:
true` is right.

**(c) KV capacity.** With `gpu_memory_utilization` unset, the pin resolves 1.0 under the extensible KV cache, else 0.92
(`config/cache.py:220-231,494-500`); every dev CI image (-148..+159 commits) has the same rule (checked at each commit).
BLIS resolves a budget of 0.978 x device for the CI Kimi cell, i.e. it follows the extensible rule; at the IX cells,
where server logs exist, BLIS's KV tokens are within 0.1-7% of the logged "GPU KV cache size" (Kimi 892k vs 892k,
gpt-oss TP4 6.15M vs 6.59M, MM2.5 TP4 2.49M vs 2.47M). Classification: **no capacity error found where it can be
checked.**

**(a) Hit rule and retention.** The port has the hybrid coordinator and per-group managers with pin citations and
oracle tests: SWA hit = right-to-left scan for `cdiv(window-1, block)` contiguous cached blocks
(`engines/vllm/core/kv/manager.go:745-803` = `single_type_kv_cache_manager.py:1152-1236`), mamba align mode
(`mamba_manager_align.go`), DFlash. Eviction is the free-queue LRU. No port difference found by reading.

**What the TTFT miss is, per model** (sim per-rep TTFT from the phased runs; measured are H200 medians of 3 reps):

| model | regime (from the data) | sim reps (ms) | measured | cause | class |
|---|---|---|---|---|---|
| Kimi-K2.5 | queue: working set 4.7M tokens >> KV ~0.9-1.0M, LRU scan gives 0 hits in vLLM and in BLIS; mean TTFT 26 s, p99 93 s | 10274 x3, 168 preemptions | 13.4 s | admission-queue time; tput is right (+1%), so the gap is capacity or admission order. Capacity is unlogged for CI | data (server.log) |
| Gemma-4 31B | queue, 0 hits both | 3212 x3 | 6.4 s | follows the decode under-pricing: hook tput +40% (A7) drains the queue too fast | L3/L4 (A7) |
| gpt-oss TP4 | mostly hits (working set 5.9M < 9.1M) | 759 / 80 / 80 | 0.14-0.18 s (p99 0.9 s) | reps 2-3 at near-full hits; TTFT is the hit-prefill step plus queueing behind decode; 2x low | open: price of the 1-block recompute and mixed steps at B=128 |
| Qwen3.5-397B (GDN hybrid) | **whole run queued in vLLM** (median 16 s, mean 14-17 s, p99 24-28 s, steady 330 tok/s/GPU); BLIS never queues (6.0M tokens, 576-token unified blocks, 96-98% hits, tput +60%) | 865 / 343 / 265 | 6.4-17.6 s | an admission cap in vLLM that BLIS lacks: effective capacity must be < ~1.2M tokens (128 x 9.2k) vs BLIS 6.0M. Lead: align-mode mamba state retention at every `mamba_block_size = block_size` boundary under prefix caching (`models/config.py:1361-1367`) consuming the shared pool, and the hybrid page-size unification | **possible port fidelity bug (engines/vllm)**, not confirmed |

Proposed check for the engines/vllm owner (not changed here, R10): run the oracle tier on the Qwen3.5 CI deployment
(TP8 EP, prefix caching, mns 256, mml default) with 128 concurrent 9.2k-token requests and compare the number of running
requests and free blocks per step with the port. If vLLM caps the running set near 128 x 9.2k / (blocks per request
including retained mamba states), the port under-counts the per-request mamba footprint in align mode; the fix is in
`mamba_manager_align.go`'s allocation count, and the expected effect is CI Qwen3.5 TTFT from -98% toward 0 and tput
+60% toward 0 for both pricers (4 dev cells, and the r4 hybrid cells: Qwen3.8-Flash-Next, Nemotron-3-Super). The
same server.log line ("GPU KV cache size", "Maximum concurrency") from one CI run would settle it without the oracle.

**Update (fidelity rule, maintainer decision).** The Qwen3.5 lead above is **refuted by code**: with prefix caching,
a request keeps only `2 + decode_hold + spec + prefill-checkpoint` mamba state blocks resident; earlier states are
nulled by `remove_skipped_blocks` (`single_type_kv_cache_manager.py:1884-1915@3b3ffc97`). Mamba retention cannot cut
capacity 5x. **No port fidelity bug is confirmed, so no issue was filed and engines/vllm is unchanged.** The remaining
lead is scheduling: align mode schedules prefill in block multiples so states can be checkpointed (`vllm.py:3862-3872`,
`num_prefill_checkpoint_blocks`). If that chunks an 8k prefill into many steps in vLLM but not in the port, it would
explain a run-long queue and lower throughput. To be settled with the oracle tier on the Qwen3.5 CI deployment
(running-set size and scheduled tokens per step); if it differs, it is a fidelity bug to file and fix under the new rule.

## 7. A8 and A2/A3 by code analysis

**A8 (MiniMax-M2.5 TP4 TTFT low in both pricers).** The c1 and c2 cells isolate the prefill step (mnbt 32768: one step).
With A1's forwarded settings (Triton MoE, DeepGEMM and FI-blockscale off), the step model prices 8k at 191 ms
(measured c1 TTFT 289) and 1k at 37.7 ms (measured c2 105, about 8 ms of which is the in-flight decode step). That
is a fixed ~55 ms intercept plus a 0.66x slope, and BLIS today shows the same (177 / 72 ms). Both lengths exceed
`max_capture` 512, so the step is eager, with host H = 19-21 ms < G. The untuned path is modelled: `lower_moe.py:634`
follows vLLM's `get_default_config` for fp8 block-quant when no tuned JSON matches, as the run logged. Leading
explanation, from the A3 parallel (DSV4 v0.25.1 eager prefill, host under-counted by about 10x): the eager-step
host is under-counted (L6), and any CPU synchronization in the eager MoE path makes it serial rather than overlapped.
Not settled: it needs the eager-prefill counts in `host_counts_l6.json` (status open) from the trace tier. Class: L6
host counts (layered core), not a harness or cell error.

**A2/A3 host counts** (`attrib/host_counts_l6.json`, the L6 host-action form DESIGN_R4 section 2 names):
- PIECEWISE pieces = 2*NL+1, confirmed at the pin (`compilation.py:971-995,1357,1385`).
- The kv-cache update op outside a graph is 5 bindings + 6 frames per layer. **Correction (section 8.1):** the recipe's
  `EAGER['attn']` (20 + 21) counts both split ops (kv update and attention forward) at one site, and the pin's pair is
  ~17-21 + 23-26 for FA. The earlier "4x over-count" and the 14.6 -> 9.1 ms re-pricing were wrong. A2 is the unit price.

**t_frame identifiability.** Not from kernel rows: bindings and frames co-vary at a fixed ratio per op family
(round 3: corr -0.95, t_frame at its 1 ns floor). It becomes identifiable from either (1) a CPU-only host
microbenchmark on the serving CPU class (θ `HostCPU` scope): a chain of k no-op Python frames and a torch binding on
meta/CPU tensors, varying k at fixed bindings; or (2) step rows that differ only in frames, e.g. the same model's
PIECEWISE vs FULL decode at equal batch, once the trace tier gives exact counts. Both keep θ hardware-only, and
the counts stay engine facts (invariance test).

## 8. Round-4 fix pass (coordinator items A2, A9, A10): counts and rules for W4

Dev score per metric, BLIS today vs new: **unchanged from section 3** (IX TTFT 13.9 / 15.0, ITL 9.8 / 15.0, TPOT 7.3 / 13.6,
tput 6.8 / 12.0; CI 45.3/22.3/20.2/16.1 vs 50.5/15.3/9.9/40.5). None of the three items yields a principled recipe-path fix: the
code says the recipe's counts and the Marlin lowering are right at the pin, and the A10 gap is capacity data. Nothing was
rescored because nothing changed.

### 8.1 A2: L6 host counts at the pin (`attrib/host_counts_l6.json`, now counted)
| action (per layer or per piece) | bindings | frames | cite @3b3ffc977c | recipe |
|---|---|---|---|---|
| piece replay glue (per piece, 2·NL+1 pieces) | 1 | 10-12 | `compilation/cuda_graph.py:230-325`, `forward_context.py:29`; pieces `config/compilation.py:971-995,1357,1385` | 1 + 12, keep |
| kv update split op (FA) | 5 | 6 | `attention.py:761-829`, `flash_attn.py:1572-1594` | inside `EAGER['attn']` |
| attention split op, FA3 forward | 12-16 | 17-20 | `breakable_cudagraph.py:75-110`, `kv_transfer_utils.py:15-60`, `attention.py:845-878`, `flash_attn.py:1311-1570`, `torch_utils.py:158-181,988` | pair 20 + 21, keep |
| attention split op, FlashInfer XQA decode (sm90) | ~30-35 | ~25-28 | `flashinfer.py:1197-1243,1567-1573,2613-2700,3086-3230` | priced as FA (gap; under-count) |
Rule for W4: carry each count in three classes, {aten op dispatch, tensor metadata/view binding, Python frame}, and price them by
separate HostCPU terms. At one price (t_pyop 2.96 us), MM2.5 TP4 decode carries ~4150 units (H 14.2 ms); measured ITL 7.9-8.7 ms
bounds the mean unit at <= ~1.9 us. So the residual is the unit price, which a CPU microbenchmark or PIECEWISE-vs-FULL step pairs identify.

### 8.2 A9: Marlin MXFP4 MoE at the pin (`breadth/lower_moe.py` lower_marlin, unchanged)
- Kernel source v0.21.0 and v0.24.0 are the same apart from the libtorch_stable move (`git diff`: only checks and messages in
  `ops.cu`). The MXFP4 rounding is the same at v0.21.0 (`oracle/mxfp4.py:561-589`: I x128, H x256 on CUDA).
- Thread config (`ops.cu` determine_exec_config), block_size_m (`marlin_moe.py:317-323`) and dequant (`dequant.h:433-470`, bf16
  FE2M1f with skip_flop false: 7 int + 2 bias HMUL2; plus 2 scale HMUL2 per 4 weights = 11 instr = 5.5 ops/elem at 2 ops/issue) are
  as lowered.
- One count is not: block_size_m 8 runs `mma_trans` (`marlin_template.h:1142-1152`, `marlin_mma.h:78-126`). That is one m16n8k16
  per 16 weight columns where a 16-row block runs two, so the tensor work per tile is 8 rows. Applied at r11a, it makes the measured
  Marlin rows under-predict by 12-17% at T <= 512 (median: mxfp4 +0.007 -> -0.087, int4 +0.039 -> -0.088). r11a's `eps_mma2` has
  absorbed the doubled MMA, so the fix belongs with a θ refit (W4 / refit owner), not alone. Reverted.
- With the lowering validated on measured rows (gpt-oss B=4 Marlin 129 us/layer against the ~134 us that the measured E=896 row at
  T=1, scaled by weight bytes, implies), the gpt-oss post-A1 ITL excess is not in the MoE kernel. Open: per-op attribution of a
  gpt-oss decode step.

### 8.2a A9 located (W4, layered core): the experts role, not composition
- Per-role prices of a gpt-oss Marlin decode step (`TestLayeredMarlinRoleReport`, BLIS_A9_REPORT=1; the core's
  Overlap equals the roles' device sum, `TestLayeredMarlinDecodeStepIsTheSumOfItsRoles`): a full-graph decode
  step is device-bound (host 54 us, launched ahead), so L6/L5 composition adds nothing. TP1 B=4 ctx 1500:
  7154 us = experts 4846 (Marlin w13 67 + w2 44 + 7 small launches 24 us per layer) + linear 734 + attention 547 +
  lm_head 278 + router 240 + AR-norm 232 + kv_write 127 + rotary 114. BLIS today: 6051 (grouped_moe 3005).
- Measured c4 ITL by TP against the role split (`w4/a9_decompose.py`): measured = 0.668 x experts + rest + 631 us
  fits TP 1/2/4/8 to -38/+78/-17/-24 us (or 0.580 x experts + 1.462 x rest). The TP-proportional excess is the
  experts role's Marlin GEMMs, priced ~1.5x what the served step implies; the rest is not over-priced.
- At B=64 the Marlin GEMM is priced compute-bound: tensor (16 rows, mma.sync at eps_mma2) plus dequant summed
  (ILP 1), 434 us for w13 against a 249 us HBM bound.
- The block-size-8 count fix does not survive a kernel-row refit (r4w4b8-physical-safe, r11a argv, warm start
  r11a, `BLIS_MARLIN_BLOCK8=1`): S2 median over 179 families .157 -> .164, vLLM Marlin in-sample .057 -> .139
  (bias +.015 -> -.060), int4 .066 -> .115; eps_mma2 stays .384 (shared). It moves TP1 B=4 7154 -> 6325 us but is
  rejected at the kernel level. Switch kept off (Go `moe.MarlinBlock8Rows`, Python `BLIS_MARLIN_BLOCK8`).
- So the kernel rows (Marlin at E 384/896, K 7168/3584) and the gpt-oss step (E 128, K 2880) disagree on
  Marlin. No code-analysis fix passes both levels. Data that settles it: Marlin MXFP4 rows at the gpt-oss shape,
  M <= 64 (section 5).

### 8.2b A9 by code analysis of the Marlin pipeline (W4, session 3): no fix passes the kernel rows
Source: vLLM@3b3ffc97 `csrc/moe/marlin_moe_wna16/marlin_template.h` (identical at v0.20.2 and v0.21.0, the cells'
release; v0.30 -> pin only drops the 8-bit-activation path, ff9b7d3ae3).
- **Expert activation is already sparse.** `parallel = num_tokens_past_padded / moe_block_size` (`:344-351`), and
  moe_align pads only experts with rows (`moe_align_sum_kernels.cu:295-303`). The motif reads
  `Routing.Active()` experts' weights and `Routing.Tiles(bsm)` row blocks (`motif/moe/marlin.go`, `oai.go grouped.eval`),
  e.g. 4.0 / 15.3 / 51 / 111 of 128 experts at B = 1/4/16/64. It never prices all 128. Hypothesis refuted.
- **Global -> shared memory overlaps compute.** A 4-stage cp.async ring (`:1508-1530` start_pipes; `:1535-1561` main loop issues
  fetch_to_shared(pipe+stages-1) before matmul(k); `:897-904` wait_for_stage = cp_async_wait<stages-2>). So HBM vs compute is a
  max, as priced (smax).
- **Dequant vs MMA.** matmul(k) (`:1049-1158`) dequantises fragment j (LOP3/PRMT on the INT pipe, then HMUL2 scale) and issues
  thread_m_blocks x 2 mma.sync (or 1 mma_trans at block 8, `:1142-1152`) on the tensor pipe. Fragment j+1 does not depend on
  MMA j: "m dimension as the inner loop ... to encourage overlapping dequantization and matmul" (`:1093`). Registers are double
  buffered (frag_b_quant[k%2], fetch_to_registers(k+1) before matmul(k), `:1544-1556`), and there are 2 warps/SMSP x 2 CTAs/SM.
  The code therefore implies max over the pipes (ILP >= 2), not tensor + dequant (ILP 1, today).
- **Stream-K remainder.** Grid = SMs x blocks_per_sm. Full DP tiles come first, then the remainder is split over all CTAs at
  k-tile granularity (`:355-365`, iters = ceil(k_tiles x part2 / grid)). The motif ceils waves instead.

Acceptance was declared before scoring: (a) every vLLM Marlin kernel family at r11a stays within its current error. The
score is median |log(pred/meas)| (in-sample, r11a); bins are median log by num_tokens (<=8 | 8-64 | 64-512 | >512).

| family (vLLM Marlin) | n | today | ILP 2 (pipe max) | stream-K remainder |
|---|---|---|---|---|
| mxfp4 (E896, K3584) | 2916 | .069 (-.06/+.08/+.05/-.05) | .322 (-.43/-.31/-.34/-.26) | .080 (-.10/+.05/+.01/-.07) |
| int4 wna16marlinmoe | 2106 | .069 | .211 | .068 |
| int4 wna16moe | 1053 | .066 | .204 | .056 |

Both forms fail (a), and both were reverted; θ stays r11a and nothing ships. Effect on the gpt-oss Marlin MoE op (w13 + w2 +
small launches, E128, Hp 3072, Ip 2944, TP1), Python lowering at r11a:

| B | today us | ILP 2 | ratio | stream-K | E896 row at equal load: meas / today / ILP 2 |
|---|---|---|---|---|---|
| 1 | 61.1 | 45.7 | .75 | 49.4 | T1: 160 / 141 / 98 |
| 4 | 128.8 | 87.9 | .68 | 114.1 | T4: 469 / 474 / 318 |
| 16 | 405.6 | 269.2 | .66 | 385.8 | T16: 1596 / 1804 / 1197 |
| 64 | 768.5 | 512.2 | .67 | 748.4 | T64: 5721 / 6182 / 4121 |

The pipe-max form gives exactly the step's 0.668 x experts (§8.2a). The measured E896 rows at the same per-expert load
(c ~ 0.1-2 rows, block 8, tn 128, kp 1, 2 CTAs/SM: the same template instance and per-tile arithmetic) run at
2.1-2.9x their HBM bound, as the sum form prices. Per tile, the two shapes differ only in K and N, so no shape term of
the code separates them. The disagreement is between data sources (kernel collector vs served step), not in the
lowering. Open: whether the collector's timing (eager op, cycled weight copies) adds per-launch time that the
served graph does not, or whether the gpt-oss cells' MoE is not this kernel. The trace tier or a Marlin row at E128
settles it (section 5).

### 8.2c A9 like-for-like: the E896 Marlin rows time the same kernel under the same conditions (stop)
Collectors: vllm/0.24.0 `src-aic@d5bad971c:collector/vllm/collect_moe.py:565-583`; vllm/0.25.0 `AISim@cbaf51b6`;
vllm/0.30.0 `AISim@ee219cc6:python/aisimulate/collector/vllm/collect_moe.py:815-851` (the timed region is the same in all
three; per-collection |err| .073/.067/.071).

| item | E896 rows (collector) | gpt-oss cells (VLLM_MXFP4_USE_MARLIN=1, v0.20.2 / pin) |
|---|---|---|
| timed region | whole `FusedMoE.forward`: router, moe_align, w13 Marlin, act, w2 Marlin, moe_sum (`:833-838`) | same ops inside the decode graph |
| row lowering | prices those extra ops as separate launches (topk/align/sort/silu/sum/zeros); GEMM compared alone already | same launches in the experts role |
| graph / eager | CUDA graph, 3 warmups, 6 replays (`helper.py:220` use_cuda_graph=True) | full-graph decode |
| L2 | no flush; weights 896 x 33 MB >> 50 MB L2 (cold by size) | active experts x 13.5 MB per layer >> L2 |
| weights | CompressedTensors W4A4 MXFP4 -> weight-only MarlinExperts W4A16: FE2M1f, e8m0 scales group 32, bf16 A | Mxfp4 MARLIN: FE2M1f, e8m0 group 32, bf16 A, + bias (epilogue) |
| wrapper | MarlinExperts: is_k_full, no act_order, use_atomic_add False, use_fp32_reduce True (`experts/marlin_moe.py:147-148,198-199@3b3ffc97`), block_size_m loop `:317-323` | same wrapper, same args, w13 and w2 |
| exec config | determine_exec_config: small cfg (128,128,256), 2 CTAs/SM, block 8 at decode | same (N, K multiples of 128) |
| kernel source | v0.24-0.30 = v0.20.2 for the bf16 path (ff9b7d3ae3 drops only 8-bit A, after 0.30) | same |
| weight values | random uint8, scale 127 (= 1.0); Marlin dequant is data-independent | real |

Conclusion: the rows are the same kernel, with the same wrapper and config, under the same conditions; the
non-GEMM ops are already separate launches in the row lowering. No like-for-like gap justifies pipe-max for the
GEMM, so no fix was made. Extra evidence: the vllm/0.19.0 `vllm_mxfp4_moe` rows at the gpt-oss shape (E128, H=I=2880,
k4; backend unrecorded, UNVERIFIABLE, lowered as OAI) fit the Marlin sum form at TP1 for T 8-512 (median log -.01/-.00) and
under-predict at T<=8 (-.26). The OAI lowering gives -.44 and pipe-max -.40/-.62. If those rows are Marlin, they
contradict 0.67 x Marlin at gpt-oss decode directly. A9 is therefore not in the Marlin GEMM price. The remaining candidates are
outside it: the served cells' measured ITL, or other roles that scale with TP the way experts do (the 4-point fit
cannot separate them, §8.2a).

### 8.3 A10: align-mode scheduling and the Qwen3.5 queue
- Port fidelity: `engines/vllm/core/sched/mamba_split.go` is derived from `scheduler.py:461-499,597-700@3b3ffc97`, and the
  oracle goldens (`mamba-align-*`, `mamba-ckpt-*`, `mamba-fuzz-*`, nemotron-like and kimi-k3-like) pass (`go test ./engines/vllm/core/sched/`).
  The 159 commits from the pin to the CI image touch Mamba only for spec-decode and external hits (#70829, #70743) and a ROCm
  kernel. **No fidelity bug, so no issue was filed** (fidelity rule: a settings or translation cause comes first).
- Both engines cache the state at the prompt checkpoint 8064 = 14 x 576 (`get_reusable_prefix_length`; internal checkpoint or
  aligned split). A rep therefore leaves about 16 attention + ~9 GDN state blocks per request in the LRU free queue.
- BLIS counterfactual (BLIS today, `gpu_memory_utilization` knob):

| util | KV tokens | whole-run hit | TTFT ms | TPOT ms | tput tok/s/GPU |
|---|---|---|---|---|---|
| 1.0 (pin default) | 5,996,614 | 43% | 393 | 29.5 | 530 |
| 0.95 | 5,664,001 | 0% | 930 | 45.5 | 334 |
| 0.92 | - | 0% | 916 | 45.5 | 334 |
| 0.88 | - | 0% | 1072 | 45.5 | 334 |
| measured | (unlogged) | - | ~16-19 s | ~35 | ~317-330 |

  A 5.5% capacity cut flips the run into the LRU sequential-scan regime (0 hits) and lands throughput on the measured value. The
  cell's error is then a capacity question at the +/-5% level (weights, activation peak, CUDA graphs), settled only by the
  server.log "GPU KV cache size". The measured 16-19 s TTFT is not reproduced even with 0 hits, so a queue mechanism stays open
  (A6 overlap). This is not a knob fix: stating util 0.95 would be fitting the cell.

## 4. Round-4 cells

`cells_r4_dev.yaml` (8 vLLM CI at the pin, 18 SGLang) carries no gpt-oss Marlin env; A1's channel still matters
there: the DSV4 r4 cell names `compilation_config.mode=0` as unexpressed, which it can now state and forward. A10
(CI admission and prefix retention) applies to all 8 r4 CI cells; A3, A5 and A7 apply to the DSV4, MLA and attention
families present. The SGLang cells need the SGLang recipe; none of the above was checked against SGLang.

## 5. Data that would settle the open rows

- Marlin MXFP4 MoE (gpt-oss path) kernel rows at M <= 64 (A9); MSA prefill and Marlin MxFp8 rows (A4); FA4 SM90
  d=512 fp8-KV decode rows (A7).
- A host-side CPU trace of one PIECEWISE decode and one eager prefill step (A2, A3; identifies `t_frame`).
- vLLM CI server.log: KV cache size and per-repetition prefix-cache hit rate (A10).
- The CI trace tier (DESIGN §8.2) for the M3 custom image's op sequence (A4).
