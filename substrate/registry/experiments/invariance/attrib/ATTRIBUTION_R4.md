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
| 2 | **A9 Marlin MXFP4 MoE decode over-priced** (exposed by A1). B=16 decode: Marlin 348 us/MoE layer (~37% of HBM peak for the ~620 MB of experts read) vs Triton 216 us; measured ITL matches the Triton-priced step | L3/L4 kernel (`lower_marlin`, guessed=1) | layered core | 43 gpt-oss (+M3 decode) | gpt-oss TP1 8k: after A1 ITL c4 +19%, c16 +37..+54%; no kernel rows exist for the gpt-oss MXFP4 Marlin path (oracle/mxfp4.py, I x128 / H x256); other Marlin MXFP4 families fit at 6.8-9.5% | ITL/TPOT/tput on gpt-oss back to the round-3 level or better (~IX ITL -3..-5 pts after A1) | kernel rows for Marlin MXFP4 MoE at M <= 64 on H200 (CI kernel bench); then fix the block_size_m / tile choice or the waves bandwidth term in `lower_marlin` |
| 3 | **A10 CI admission at c128** (section 6: protocol and capacity rule match; Qwen3.5 queue cap missing; Kimi capacity unlogged; Gemma follows A7) | L6 KV (port, unconfirmed) + data | engines/vllm owner + data | 17 CI | both pricers miss CI TTFT the same way (gemma -50/-45, kimi -23/-15, gpt-oss -46/-27..-40, qwen3.5 -98/-98). Sim reps 2-3 hit 99% (gpt-oss) / 96-98% (qwen3.5) of the prefix; measured TTFT is 2x (gpt-oss) to 19x (qwen3.5) the sim's cold rep. Gemma/Kimi get no hits in sim and still queue less than measured | CI TTFT up to its whole 50% (A6 overlaps qwen3.5) | CI server.log (GPU KV cache size, prefix-cache hit rate per rep) settles it; the logs are 403 today (CONFIG_AUDIT). Then: the SWA/GDN prefix-hit rule (vLLM hybrid KV manager) and KV capacity at the pin |
| 4 | **A4 M3 prefill kernels** (cute_dsl MoE priced as Triton; MXFP8 as bf16 over 1-byte weights; MSA lowered at v0.24 params; all guessed) | L3/L4 kernel | layered core | 22 IX | excess grows with ISL, ~1/TP; Marlin (A1) adds 70 ms at 8k (217 -> 288) but measured is 448-525 ms | IX TTFT share 29% before A1; after A1 the M3 TTFT ratio moves only 0.51 -> 0.55 (TP8): A4 is the remaining driver | kernel rows for MSA prefill and Marlin MxFp8 MoE at M >= 1k; CI trace tier for the op sequence of the custom image |
| 5 | **A2 PIECEWISE decode host over-counted** (MM2.5 TP4). H = 14.2 ms > G = 8.05: `kv_write` carries the whole eager attention path, 41 units/layer (20 bindings + 21 frames at FRAME_UNIT 1, each 2.96 us) = 7.9 ms; piece glue 125 x 13 = 4.8 ms. Measured ITL 7.9-8.7 ms bounds H <= ~8 ms | L6 host counts + θ HostCPU (`t_frame`) | layered core | 12 IX | ITL +70..+85% at c1-c16 (BLIS +6..+11%); computed: frames at 0.03 unit (about 90 ns) give H = 6.2 ms, step = G = 8.05 ms | IX ITL share 31%, TPOT 25% | identify `t_frame` (rejected in round 3 for lack of identifiability) with a host-side CPU trace (py-spy/nsys CPU timeline) of one PIECEWISE decode step and one eager prefill step; DSV4 v0.21 eager prefill (currently right) is the counter-check |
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
- The kv-cache update op outside a graph is 5 bindings + 6 frames per layer (counted, `attention.py:761-829`,
  `flashinfer.py:3327-3380`). The recipe attaches 20 + 21 there (`EAGER['attn']`), 4x the bindings.
- Piece glue (1 + 12 per piece in the recipe), the FlashInfer decode forward, and the eager module-forward chain of
  compile-off prefill are bounded but not counted (status estimated/open).

Re-pricing MiniMax-M2.5 TP4 decode with the counted kv-update (5 bindings, 6 frames) instead of 20 + 21 removes
62 x (15 + 15 x FRAME_UNIT) x t_pyop. At FRAME_UNIT 1 that is 5.5 ms: H falls from 14.2 to 8.7 ms, so the step goes from
14.6 to max(8.05, 8.7 + 0.4) = 9.1 ms against 7.9-8.7 ms measured. Even at the frame price that round 3 left
unidentified, most of A2 is a count error at L6. The rest is the frame price.

**t_frame identifiability.** Not from kernel rows: bindings and frames co-vary at a fixed ratio per op family
(round 3: corr -0.95, t_frame at its 1 ns floor). It becomes identifiable from either (1) a CPU-only host
microbenchmark on the serving CPU class (θ `HostCPU` scope): a chain of k no-op Python frames and a torch binding on
meta/CPU tensors, varying k at fixed bindings; or (2) step rows that differ only in frames, e.g. the same model's
PIECEWISE vs FULL decode at equal batch, once the trace tier gives exact counts. Both keep θ hardware-only, and
the counts stay engine facts (invariance test).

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
