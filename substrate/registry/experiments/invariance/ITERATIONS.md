# Iteration log (GATES.md: every phi/g version and its held-out score)

Data: AISimulate 8ae6b658, h200_sxm. Up to 8000 points per (family, collection), seed 0; fits on
up to 25000 training points. Scores are held-out relative error, median / p90.

## Reference: the measurement noise floor (not a model)
The same (family, shape) re-measured in another collection, predicted by the median of the
other collections: cublas.bf16 2-4% median, flashinfer.fp8_block 2-4%, trtllm.fp8_block 3%,
cutlass.fp8_block 5-8%, deepgemm.fp8_block 8-11%, vLLM cutlass.fp8_scaled_mm 1% (0.24/0.25) and 4%
(0.30/0.31), SGLang fp8_scaled_mm 13-18% from vLLM's (a different dispatch table: split in v3).
Anything a smooth form misses below this floor is shape-specific kernel choice.

## v1 (gemm, results/gemm-h200_sxm-v1.json): generic autotuned tile/split-K space, roofline with
## smooth max, concurrency-limited bandwidth, L2 overflow; theta per family (8 params)
S1 median: cublas.bf16 0.082 (B2 0.100) | cutlass.fp8_block 0.144 (0.137) | cutlass.fp8_scaled_mm
0.211 (0.148) | deepgemm 0.150 (0.143) | flashinfer 0.050 (0.039) | trtllm.fp8 0.105 (0.099) |
trtllm.fp8_block 0.135 (0.120). Gates G1-G3 pass on cublas, deepgemm, cutlass.fp8_block,
trtllm.*, flashinfer (G1 only within 1.28x); fail on cutlass.fp8_scaled_mm (1.43x). G4 (beat
today): cublas only. S3 (extrapolation in M): better than B2 on cublas (0.063 vs 0.110) and triton.
S2 (new family, pooled theta): 17-96% for every model: no form has a hardware-only theta yet.
Residuals (cublas): no smooth bias in M, N or K; ~8% per-shape scatter = per-shape config choice.

## v4 (HW tier, one theta for all GEMM families; smoke, 400 pts/group)
Lowered configs for every fp8 family (lowering/). New-family-no-refit (HW_S2) medians 15-27%
(v1 pooled: 17-96%). bf16 tensor efficiency fitted 1.09x catalog peak: consistent with the peak
assuming 1830 MHz vs ~1980 MHz boost (lowering/hopper_facts.md). Residuals: CUTLASS blockwise
and Triton -20% uniform (promotion not hidden), Triton 3 CTAs/SM ignored, TRT-LLM rc20 amax
1024x1024 grid. -> v5 (streams, occupancy, per-CTA cost), then the descriptor evaluator.

## Noise floor revised (noise.py, GATES amendment 4)
Identical-code pairs give per-point sigma 0.8-2% (cuBLAS 1.0%, CUTLASS fp8 0.8%); perfect-model
median 0.5-1.3% for most families. DeepGEMM vLLM vs SGLang differ 12-18% for identical configs:
explained in code (vLLM JIT fixes N,K at compile time; different quant kernels; L2 protocol).

## Breadth b1-light (2026-12-18): 7 op groups, 189 families, 37k rows, ONE 21-coefficient H200 set
waves form, 3-fold S1/S2, 1 start (results/breadth-h200_sxm-b1-light.json, breadth/summarize.py).
Median |rel err| per family: in 21.3%, S1 25.1%, S2 (unseen family, no refit) 24.0%; S2/in = 1.04.
Per group (in / S2): gemm 17.3/18.8, linear 17.5/17.8, mla 17.8/21.8, moe 22.7/23.5,
comm_misc 20.9/28.9, sparse 27.9/31.5, attention 35.0/29.3. 11/189 families within 2x floor.
tau 0.435 (large per-family offsets): residual error is family-specific structure, not overfit.
At bound: eps_fp8 (1.1), p (20, wants a hard max). Fabric: NVLink 360 GB/s (80% of nominal),
NVLS 1.08 TB/s, launch 2.0 us, eager host 25 us/launch, per-CTA-wave 1.1 us.
Worst families are measurement-definition problems (SGLang computescale is a dynamic-minus-
static difference; wideep mlp has no collector) and named missing structure (eager host cost;
Triton attention on the older mma.sync path; FlashInfer CUTLASS MoE default tactic).

## Round 1, GEMM (2026-12-18). GEMM-only fit, 200/family, 3 folds (results/breadth-*-gemm-r1*.json)
Each change from source (lower_gemm.py docstring, descriptors/):
- promotion overlap: ilp from descriptors (CUTLASS blockwise coop/ping-pong 1; DeepGEMM = #math
  WGs, drift S-1; FlashInfer/TRT-LLM ports BLOCK_M/64; Triton = 3 resident CTAs);
- wgmma drain: wait<0> each k-block = one dependent on-chip step (fitted t_chain 76 ns ~ 150 clk);
- TMA multicast from each config's cluster; vLLM per-token quant = Inductor kernel (x read twice);
- protocol L2 residency from the collectors' weight-copy counts (50 MB L2, no coefficient);
- Triton block fp8 synchronous scale loads: one dependent global round trip per k-block.
GEMM median in / S2: breadth 13.4 / 20.3% -> 12.0 / 16.5%. Triton block fp8 26.2 -> 13.7%
(bias -0.27 -> +0.05). Remaining: CUTLASS blockwise -0.24 uniform in M (unexplained by code so
far); cuBLAS +0.09 with eps_bf16 at its bound (generic candidates: selection not public).

## Round 2 (2026-12-18): source audit, exclusions, fixes, refit; first FPM step scoring
See ROUND2_SUMMARY.md. Kernel in/S2 21.7/23.8% -> 18.5/20.7%, tau 0.54 -> 0.31; at bound eps_bf16,
eps_tf32, eps_mma2, p near 2. FPM development pooled 15.7% vs BLIS 16.9% (decode better in 5/6 modes,
prefill 13-29% under in both).

## Round 3 e2e pre-registration declared 2026-12-18
e2e/PREREG.md sha256 4d91cda9c3ec55352c6f6abe2a8c3c73976764f440acaa46290603cfeb7afda7 (git unavailable; committed later unchanged).

## Round 3: e2e pre-registration for InferenceX vLLM 0.10.2 withdrawn (2026-12-18), before any value was read
Reason (user): vLLM 0.10.2 is too far from BLIS's pin. Replaced by a new pre-registration for
InferenceX's newest H200 epoch (primary ISL/OSL sweep) plus vLLM CI perf near the pin (12 models,
8k/1k c128; held-out GLM-5.3, MiniMax-M2.5, MiniMax-M3, DeepSeek-V4-Pro; the ledger owner approved
scoring post-cutoff rows as held-out).

## Round 3 e2e pre-registration 2 declared 2026-12-18, before any e2e metric value was read
e2e/PREREG2.md sha256 949a2fd89f8c5539fa341e16ac9af2386db930a67bfc72a1b8020d86befba1ea; cells: e2e/cells_dev.yaml (142), e2e/cells_heldout.yaml (84).
Sources: InferenceX H200 vLLM v0.20.2/v0.21.0/v0.22.0 (+ v0.25.1, v0.21.0 for DeepSeek-V4-Pro;
custom minimax-m3 image), ledger fit = dev, anchor = held-out, sealed never fetched; vLLM CI perf
five nightlies within -148..+159 commits of the BLIS vLLM pin, 8k/1k c128, dev 7 models, held-out
GLM-5.3, MiniMax-M2.5, MiniMax-M3, DeepSeek-V4-Pro.

## Round 3b: MoE lowering from source (2026-12-18)
Six source-cited lowering changes in breadth/lower_moe.py. No theta change and no FPM sealed cell read. The
citations and the before/after medians at the r3b theta are in breadth/LOWER_moe.md "Round 3b":
1. Triton block-fp8 k-loop: ilp 1, with promote ops counted per engine.
2. vLLM >= 0.29 refined fp8 block shape.
3. MXFP8 -> Humming W8A16 at the pin. step/recipes/vllm-0.35.0.py routes quant_method mxfp8 to it.
4. vLLM Marlin determine_exec_config. Registers guessed: the PTX is JIT-compiled.
5. moe_wna16: 32 regs and local-memory accumulators (cubin_facts.yaml).
6. OAI matmul_ogs opt_flags (triton_kernels v3.5.1).

## Round 3c: prefix-consistent MoE routing draws (2026-12-18), declared before any score uses them
Change: the step model's uniform-random MoE routing statistic (busiest EP rank priced, EPLB off, mean over 5
draws; step/compose.py `_uniform_random`) is computed with prefix-consistent draws (step/fastpath.py
`prefix_uniform_random`, `DRAWS = "prefix-v1"`). For each expert geometry (E, top_k, ep) and draw d = 0..4,
ONE matrix of Tmax x E float32 uniforms is generated from seed crc32(repr((E, top_k, ep, d, "urand-prefix")))
and token count T reads its first T rows (per-row argpartition and the same `lower_moe._stats` as before).
Before, each (T, E, top_k, ep) had its own seed.
Reason: cost. The Go step IR (step/IR.md) tabulates the MoE op over every T = 1..max_num_batched_tokens. With
per-T seeds that costs sum_T T*E*5 draws (about 10 h for MiniMax-M2.5 at 32768 tokens); prefix-consistent draws
cost O(Tmax*E) for the whole table (seconds).
Estimator properties: each T still gets an unbiased 5-draw Monte Carlo estimate of the same expectation with
the same per-T variance (noise unchanged). The draws are now correlated across T, where before they were
independent. The definition (uniform routing, busiest rank, EPLB off, 5 draws) is unchanged; the per-T seeding
was an implementation detail. Seed scheme and IR version are recorded in every IR (generator.moe_draws).
`STEPMODEL_MOE_DRAWS=per-T` restores the old seeding for comparison. The effect on the development data (old
vs new draws, against the per-T Monte Carlo standard error) is reported before any score with it is used.

## Round 4 declaration (2026-12-18), written before any score with these changes
Development FPM cells only (sealed never opened); theta r3u physical-safe until the refit below.
1. DP prefill from idle carries one in-flight dummy forward. Mechanism (code): with DP > 1 the engine loop runs
   `execute_dummy_batch` (a 1-token uniform-decode `_dummy_run`, FULL graph, no logits/sampler) on every idle
   iteration while `engines_running` (V0.25.1 vllm/v1/engine/core.py:1925-1963; gpu_worker.py:1101-1103); the FPM
   harness's idle steps return empty outputs (model_executed False, has_requests True: DYN is_2d975ac5:1804-1807,
   1843-1880; core.py:1300-1317), and `_dummy_run` does not synchronize the device, only the previous input-prep
   event (gpu_model_runner.py:5721-6090). A prefill point's timing starts after the GO barrier (DYN:550-560) with
   the last dummy forward still on the GPU stream, so the measured step queues behind it. Priced: the dummy
   forward's launches (the recipe's own ops at the 1-token FULL geometry, head ops lm_head/logits/sampler/
   prepare excluded) added to the GPU time ahead of the step, prefill rows with dp > 1 only; count 1 (guessed:
   0-2 can be in flight). Decode steady steps are unaffected (the admission step absorbs it).
   Expected: dep2/dep4 prefill bias up from -0.105/-0.171 (small-T rows from about -0.5 toward 0); decode and
   non-DP rows unchanged; pooled median down.
2. Triton fused_moe per-tile serial prologue/epilogue. Mechanism (code, VLLM@v0.25.0 fused_moe.py:294-
   fused_moe_kernel): load num_tokens_post_padded -> early-exit branch; load sorted_token_ids / expert_ids ->
   expert -1 branch; A pointers depend on the loaded token ids, so the first pipeline stage lands one more
   round trip later; w2 (MUL_ROUTED_WEIGHT) loads topk weights before its store. 3 (w13) / 4 (w2) dependent
   global round trips per working tile, priced as u_gdep (lat each); none were counted (only per-k-block scale
   loads). Kernel-level evidence at r3u: vllm_fp8moe_triton_tritonexperts fp8_block log(pred/meas) -0.16 (256-1024
   tokens), -0.24 (1024-4096), larger for small I/tp (-0.48 at I/tp <= 128): a per-tile fixed term is missing.
   Expected: that family's large-M bias rises toward 0 most at small I/tp; theta refit (lat, t_chain, eps_fp8 may
   move); FPM pure-tp4 prefill 256-2048 and decode 256-1024 bias (-0.16..-0.20) rises toward 0.

## Round 4 results (2026-12-18), theta r3u physical-safe (no refit: no lowering changed)
1. DP in-flight dummy forward (step/shared.py fpm_dp_dummy, step/compose.py "|dummy:" ops, GPU time only).
   FPM dev, median |err| (fake giant-KV rows apart): decode .104 -> .104, prefill .102 -> .087, pooled .103 -> .091,
   log bias -.092 -> -.058. dep2 prefill .117/-.105 -> .094/+.024; dep4 .171/-.171 -> .084/-.025; T=1 dep2 rows
   -.597 -> +.025. Direction as declared. Residual: dep2 prefill 4-64 tokens now +.28 (G alone already exceeds the
   measurement there: the DP MoE on dp*T gathered tokens is over-priced at small T, a separate driver).
   (step/results/step-breadth-h200_sxm-r3u-r4a-dpdummy.csv, run_step-r4a-dpdummy.log)
2. Triton fused_moe: tested, NOT ADOPTED (no source change kept). Kernel level at r3u, vllm_fp8moe_triton_tritonexperts
   fp8_block, log(pred/meas) at 1024-4096 tokens: -.241 baseline; + per-tile prologue round trips (u_gdep +3/+4)
   -.231; + cp.async/wgmma smem traffic (_smem_tile, 1 WG) -.231; exposed wgmma k-step chain (u_mchain = k-blocks x
   BK/32) -.203 but small-M +.07 worse. At the MiniMax-M2.7 shape (H 3072, E 256, M >= 1024, ep 1) the bias is -.45;
   sensitivity: lat x10 -> x3.1, t_chain x10 -> x1.7, eps_fp8 x0.5 -> x1.19, l2bw x10 -> x0.91: the launch sits on
   its latency path, and the miss grows as I/tp shrinks (-.13 at I/tp > 8192, -.46 at <= 128). The missing term is
   per-tile/per-wave and not hidden by the 3 resident CTAs (they start a wave in phase); not found in code yet.
3. NCCL host term: not added. In the FPM window NCCL calls are graph-captured except dp_comm under PIECEWISE/eager,
   so the dev data do not identify a host API-call coefficient.
Next driver (data): piecewise prefill host in TP modes, T = 2..64: predicted H 14.2 ms (eager attention 8.8 ms =
41 framework ops/layer, piecewise glue 4.8 ms, replays 0.5 ms) vs 8.1 ms measured in total at pure-tp4 T=2
(bias +.22..+.25).

## Round 5 declaration (2026-12-18), written before any score with these changes
Triton fp8 block-quant fused_moe_kernel from its compiled cubin (lowering/cubin_facts.yaml jit.kernels.
moe_triton_fp8_block; sm_90a compile-only on the fork's CI through each engine's own launch code). Config the rows
select: MiniMax-M2.7 (E 256, I/tp 1536/768/384/192) has no H200 JSON at any vLLM tag (moe_triton_configs.json
snapshot), so get_default_config: BM64/BN128/BK128, 4 warps, 3 stages for M > 64 (BM16 below) - the config compiled.
Facts: 236-238 regs (vLLM), 187-196 (SGLang) -> 2 CTAs/SM (register-bound; smem allows 3); lower_moe.py's formula
64 + 1.5*BM*BN/threads = 160 -> 3. QGMMA (wgmma) x4 per k-step, wait 0 after it (no mma.sync); the k-loop is 262-271
SASS instructions per warp (vLLM; SGLang 170-178), of which 128 FP32 (FMUL+FFMA scale) - the lowering prices only
those 128 issue slots, not the other ~130 (address IADD3/ISETP/SEL, 12-14 LDGSTS, 11 LDS of scales, uniform ops).
1. Occupancy from the compiled registers and smem (fallback: the formula, for configs not compiled).
2. k-loop issue slots from the SASS loop length: CUDA-core ops per accumulator element per k-block =
   64 * warps * (loop instructions - MMA instructions) / (BM * BN) (an issue slot = one warp instruction = 64 ops
   at the FP32 rate, which on sm_90 is the issue rate); fallback: the promote expression (4 vLLM / 2 SGLang).
3. Config sweep compiled for every other tuned/default fp8 block config the breadth rows select (fork CI
   [moe-sweep]); their facts enter through the same lookup.
Expected: Triton fp8_block MoE kernel bias (vllm tritonexperts -.12, vllm_fused_moe -.09, sglang -.07 median; -.29
at the M2.7 shape M >= 1024, -.46 at I/tp <= 128) rises toward 0, most at large M and small I/tp (the waves become
latency-bound at 2 CTAs/SM); small-M rows (|bias| < .05 now) may overshoot. Refit (eps_fp8, lat, t_chain, eps_cc may
move); S2 rule picks the map. FPM: decode (MoE is the largest GPU term at 256-1024 tokens) bias rises from about -.10
toward 0, prefill too; pooled median |err| down from .091.

## Round 5 results (2026-12-18)
Facts: fork CI run 50395682447 (exp/kernel-compile 0b58e53ba, [moe-sweep]): 176 sm_90a compiles of fused_moe_kernel,
no spills; vLLM BM64/BN128 236-244 regs -> 2 CTAs/SM (formula: 3); BM8 and BK32 configs are mma.sync, all others
wgmma drained per k-step; k-loop non-MMA instructions per warp 2-4x the promote count (cubin_facts.yaml jit findings).
Kernel level, median log(pred/meas), Triton fp8_block (r3u theta, old -> new lowering; then r5a refit):
vllm tritonexperts -.122 -> -.071 -> -.069 (med|err| .139 -> .093); vllm_fused_moe -.085 -> -.031; sglang -.070 ->
-.010 (.120 -> .095). M2.7 shape (H 3072, I 1536, E 256, ep 1, M >= 1024): -.28 -> -.18. Ablation at r3u theta:
occupancy alone -.097, issue slots alone -.083, both -.071 (vllm tritonexperts). Direction as declared; small I/tp
large M still -.36..-.43 (I/tp <= 128: tp 16-32 rows at vLLM 0.30 refined g x g blocks, w2 one k-step per tile).
Refit: the live tree's audit/*.json EXCLUDE 10 comm_misc families that r3u still fitted (179 vs 189 families), so a
control refit with the old lowering on the same rows (r5ctl) is the baseline. S2 (pooled, median over families):
r5ctl .164, r5a physical-safe .163, r5a physical .164 -> S2 rule keeps physical-safe. MoE group S2 .160 -> .144.
FPM dev (uniform_random async, fake giant-KV apart), median |err| / bias, r5ctl -> r5a:
pure-tp2 decode .101/-.085 -> .083/-.059; pure-tp4 decode .125/-.125 -> .095/-.095; pure-tp4 prefill .140/-.124 ->
.122/-.105; tep2/tep4/dep2/dep4 unchanged (+-.003); pooled .094/-.060 -> .091/-.055 (r3u lowering at r3u theta: .091).
(breadth/results/*r5a*, *r5ctl*; step/results/run_step-r5a.log, run_step-r5ctl.log)
Next driver: decode under EP (tep2 .126/-.118, tep4 .096, dep2 .104, dep4 .089, all biased -.09..-.12 and untouched
here): those rows do not run the get_default_config BM64 Triton path at M >= 64 per local expert; then the residual
Triton small-I/tp tile cost (one k-step tiles: prologue + scattered epilogue per CTA).

## Round 6 declaration (2026-12-18), written before any score with this change
Attribution (r5a theta, FPM dev decode, matched rows (batch, KV, regime); /tmp scripts, not kept): the EP-minus-TP step
deltas are predicted: tep4 - pure-tp4 measured +0.4..+1.3 ms vs predicted +0.0..+1.1 (B <= 256); dep2 - tep2 +6.2..+8.4 vs
+5.7..+9.8; dep4 - tep4 +5.5..+10.7 vs +6.4..+10.0 (B <= 256). Only tep2 - pure-tp2 at B 32-256 is short (+5.0..+6.4
measured, +1.8..+2.6 predicted). So the EP deficit is mostly the deficit every mode shares: in all six modes the decode
residual flips from about +.1 to about -.1 when the MoE input rows (T per rank, dp*T gathered under DEP) cross 64
(tep/pure B 64 -> 80, dep2 B 32 -> 48, dep4 B 16 -> 24). Kernel level shows the same step: MiniMax-M2.7 shape
(H 3072, I 1536, E 256), balanced routing, vLLM 0.25.0: FlashInfer CUTLASS fp8_block ep2 469/473/477 us at T 32/48/64,
546 us at T 80 (predicted flat 475 -> 476); Triton tp2 433/436/439 -> 523 us (predicted +13 us).
Backend (step 2): the cells' resolved config (dep4, tep4, pure-tp4 provenance/resolved-config-*.json): moe_backend auto,
all2all_backend allgather_reducescatter, enable_eplb false, VLLM_IMAGE_TAG v0.25.1. At vllm@752a3a50 oracle/fp8.py
_get_priority_backends: sm90 + fp8 block (kFp8Dynamic128Sym / kFp8Static128BlockSym) -> FLASHINFER_CUTLASS first when
ep_size > 1, else TRITON; FlashInferExperts._supports_* accept sm90 fp8 block. The recipe prices exactly that (FI CUTLASS
in tep/dep, Triton in pure-tp; dep via MoEPrepareAndFinalizeNaiveDPEPModular). Unverifiable: a package
dynamo-sm90-moe-guard 0.1 is installed in every cell (no source, no log line names the backend chosen).
Mechanism (FlashInfer@v0.6.13, the version vLLM 0.25.1 pins): the DeepSeek block-scale runner's expected_m is the call's
num_rows (tokens), not tokens per expert: flashinfer_cutlass_fused_moe_binding.cu:378 getWorkspaceInfo(num_rows) ->
cutlass_fused_moe_kernels.cuh:2732-2735 blockscale_gemm_runner->getWorkspaceSize(num_rows, ...) ->
fp8_blockscale_gemm.cu:254 expected_m_ = shape_m; moeGemm passes expected_m_ (fp8_blockscale_gemm.cu:140-155; BlockScaleFC1
cutlass_fused_moe_kernels.cuh:2960 passes none). grouped_gemm_dispatch (fp8_blockscale_gemm_kernel.cuh:1463-1500):
expected_m >= 32 (132 SMs) -> GroupedWithOffset with get_best_gemm_config(expected_m, n, k, groups), tile_m 64 if
expected_m <= 64 else 128 (:1225/1291); else swapAB over expected_m tokens. lower_moe._dgjit_gemm takes expected_m =
cdiv(rows*k, E_global) (TRT-LLM's expected_tokens_per_expert, moe_kernels.cu:4188 at rc20, which TRT passes and FlashInfer
does not), so every decode row is priced swapAB with a 16-wide token tile. Change: FlashInfer rows (vLLM, SGLang) use
expected_m = num_rows; TRT-LLM rows unchanged.
Expected: kernel level, vllm_fp8moe_flashinfer_cutlass fp8_block (and sglang FI fp8_block if any) at T > 64 rises (128-row
token tile per expert: more tensor and smem work per tile), T 32-64 moves (swapAB 16 -> grouped tile 64), T < 32 small
change; the 64 -> 80 step appears in the prediction. Refit (S2 rule). FPM: tep2/tep4/dep2/dep4 decode at MoE rows > 64
bias rises from about -.1 toward 0 (EP decode medians down from .124/.095/.103/.087); pure-TP rows unchanged (Triton);
EP rows at MoE rows 32-64 may rise above their current +.1 (a risk). The Triton step at 64 (BM16 swap -> BM64, measured
+85 us vs +13 priced) is the next driver for pure-TP, not touched here.

## Round 6 results (2026-12-18)
Kernel level, vllm_fp8moe_flashinfer_cutlass fp8_block (r6a refit): median |err| in/S1/S2 .137/.143/.132 -> .131/.131/.118.
Bias +.106 -> +.095. M2.7 shape, ep2/ep4, T >= 256: the over-prediction falls from +.10 to +.05. T 32-64 rises to +.11..+.14.
At T 80, the predicted GEMMs barely move (+1 us): w13 is HBM-bound (281 us weights). The model's tile comp grows to only
~0.75 of HBM time (209 -> 209 us waves path). The measured +70 us step at T 64 -> 80 stays unexplained.
Refit S2 (median over 179 families): r6a physical-safe .163 (r5a .163); physical .165 (r5a .164). The S2 rule keeps
physical-safe. MoE group S2 .1643 -> .1639.
FPM dev, median |err| / bias, r5a -> r6a: tep2 decode .126/-.118 -> .117/-.108; tep4 .096/-.096 -> .082/-.081;
dep2 .104/-.096 -> .106/-.101; dep4 .089/-.086 -> .094/-.090. EP prefill: tep2 .078 -> .084, tep4 .079 -> .089,
dep2 .095 -> .098, dep4 .087 -> .089. Pure-TP: unchanged. Pooled .091/-.055 -> .094/-.058 (worse).
At fixed r5a theta (no refit) the numbers are the same within .001, so the movement comes from the lowering.
Direction vs declared: tep decode moved as declared. dep decode and pooled moved against it. The declared risk was
rows at MoE input 32-64 going further over (they did: dep2 B 8-32 +.14..+.19, tep2 B 32-64 +.13..+.15). Kept: the
change follows the source and improves the kernel family. The FPM worsening exposes an error that was compensating.
Attribution: the EP-minus-TP deltas are priced (tep4 - pure-tp4, dep - tep). Every mode has the same step instead:
the residual flips from about +.12 to about -.10 when the MoE input rows cross 64. Kernel data show the step in both
backends:
- FI ep2: 477 -> 546 us at 64 -> 80 (balanced routing).
- Triton tp2: 439 -> 523 us; priced +13 us.
Cause: both kernels widen their token tile at 64. Triton goes from BM16 + swap_ab to BM64; FlashInfer from tile_m 64
to 128 (2 math WGs). Neither change moves HBM bytes. The measured +15-18% says the per-tile serial path (WGMMA on the
padded token rows, per-k-block promotion, and the wait<0> drain) then exceeds the weight streaming. The waves form
prices that path at about 0.75 of HBM time.
Next driver: the per-tile cost at wide token tiles with few rows per expert, from the compiled kernels:
- FlashInfer sm90 DeepGEMM 1D2D, tile_m 128: whether the two math WGs drift or run in lockstep (the lowering's
  ilp = 2 assumes drift), and the stage count.
- Triton BM64 at vLLM 0.25.1.
Both sides of the step should improve together (EP and pure-TP decode at B <= 64 and B > 64).
(breadth/results/*r6a*; step/results/run_step-r6a.log, step-breadth-h200_sxm-r6a-physical-safe.csv)

## Round 7 declaration (2026-12-18), written before any refit or FPM score with these changes
Facts (lowering/cubin_facts.yaml jit: moe_fi_deepgemm_fp8_block + 2 findings; fork CI run 50404956492, exp/kernel-compile
1d1ebe11c): FlashInfer v0.6.13 deep_gemm fp8_gemm_kernel (GroupedWithOffset), MiniMax-M2.7 ep2/ep4 w13/w2, compiled the way
its JIT does (generateKernel source, compiler.cuh flags, nvcc 13.0, sm_90a). block_m 64: 1 math WG, 232 regs, 8 stages;
block_m 128: 2 math WGs, 168 regs (setmaxnreg 232/40), 5 stages; no spills. Per stage, the same code in each math WG:
full-barrier mbarrier wait, ARRIVE, 4 QGMMA.64x128x32, WARPGROUP.DEPBAR 0, empty arrive, 2 FMUL + 64 FFMA promotion; the
next QGMMA rewrites the promoted registers. Both WGs wait on the same barrier phase with identical work and re-align at the
per-tile NamedBarrier: lockstep, not drift. Triton fused_moe (existing SASS, all 176 sweep launches): every wgmma config
has 3 on-chip waits per k-step (BAR.SYNC after the cp.async wait, the wgmma drain, BAR.SYNC of the smem scale re-layout),
mma.sync configs 2; the lowering priced 1.
Changes (breadth/lower_moe.py; no theta term added, launch.py untouched):
1. FI / TRT-LLM deep_gemm (_dgjit_gemm): ilp 1 and the nk drains on u_chain at block_m 128 too (C_DG_LOCK). SGLang
   DeepGEMM (lower_deepep) unchanged.
2. Triton block-fp8 fused_moe: u_chain = 3 nk (wgmma) / 2 nk (mma.sync), was nk (C_TRI_WAITS).
Kernel check at r6a theta (before declaring; M2.7, balanced, vLLM 0.25.0, meas -> pred, us): FI ep2 T 64 -> 80 measured
477 -> 546, predicted 531 -> 629 (was 531 -> 537); FI ep4 254 -> 292, predicted 280 -> 328; Triton tp2 439 -> 523,
predicted 475 -> 536 (was 475 -> 503). T <= 64 unchanged. Both families now step at 64; FI overshoots the level at T >= 80.
Expected: kernel level, FI fp8_block bias at T > 64 rises (over-prediction grows before refit), TRT-LLM block-scale rows
at expected_m > 64 rise; Triton fp8_block at BM64 rows (M > 64, large tiles) rises from its -.07 bias. Refit (S2 rule)
should pull t_chain or eps down. FPM: decode in every mode at MoE rows > 64 rises from about -.10 toward 0 (bias and
median |err| down for tep2/tep4/dep2/dep4/pure-tp2/pure-tp4 decode); decode at MoE rows <= 64 unchanged except through
refit; prefill (MoE rows >> 64) rises: pure-tp4 prefill (-.105) and tep4 prefill (-.080) toward 0, tep2/dep2 prefill
(near 0 now) may go positive (a risk).

## Round 7 results (2026-12-18)
Refit (r7a, same rows/init/folds as r6a): S2 median over 179 families physical-safe .1623 (r6a .1631), physical .1671
(r6a .1652) -> S2 rule keeps physical-safe. MoE group S2 .164 -> .175 (worse). Fitted moves: lat e^-15.31 -> e^-15.55,
eps_fp8 .84 -> .81; t_chain unchanged. Kernel families, in/S2/bias: vllm FI CUTLASS fp8_block .131/.118/+.095 ->
.218/.212/+.195 (lockstep overshoots at every shape with T > 64, not only M2.7); vllm Triton fp8_block .108/.117/-.042
-> .100/.103/+.022.
FPM dev (uniform_random async), median |err| / bias, r6a -> r7a: decode tep2 .117/-.108 -> .033/-.002; tep4 .085/-.084
-> .026/+.003; dep2 .106/-.101 -> .032/-.009; dep4 .094/-.090 -> .058/-.043; pure-tp2 .083/-.059 -> .066/-.033; pure-tp4
.099/-.099 -> .076/-.075. Prefill tep2 .084/-.012 -> .089/+.066; tep4 .089/-.080 -> .062/-.022; dep2 .098/+.009 ->
.100/+.069; dep4 .089/-.034 -> .067/+.011; pure-tp4 .122/-.105 -> .113/-.088. Pooled .095/-.058 -> .076/-.002, p90 .185
-> .244 (tep2/dep2 prefill tails). Direction as declared, including the declared prefill risk (tep2/dep2 went positive).
Decode gate (<= .05): tep2, tep4, dep2 pass; dep4, pure-tp2, pure-tp4 do not.
(breadth/results/*r7a*; step/results/run_step-r7a.log, step-breadth-h200_sxm-r7a-physical-safe.csv)
Next driver: pure-TP decode (Triton BM64, still -.075 at tp4; the kernel step is priced +61 of +85 us) and the FI
fp8_block kernel family now over-predicting (+.195): the FPM gain rests on a lowering the kernel S2 rejects, so the
FI per-tile cost at T > 64 outside the M2.7 shape is the check before this round is kept.

## Round 8 declaration (2026-12-18), written before any refit or FPM score with this change
Check of r7a's FI deep_gemm lockstep lowering against the compiled k-loop (cubin_facts.yaml jit moe_fi_deepgemm_fp8_block):
- Promotion vs TMA: loads are issued by the producer warp ahead of the consumer (5/8 stages); neither the drain nor the
  promotion waits on a load once the stage is full, so TMA overlaps both (already the max with t_hbm). Promotion vs the
  other math WG: lockstep, both promote together with the tensor pipe idle -> ilp 1 stays (tc + cc add).
- Drain count: one WARPGROUP.DEPBAR.LE 0 per stage per WG (5 per 5-stage unroll, 8 per 8-stage) = per k-block. Correct.
- FFMA issue rate: 2 WGs x 4 warps x 64 FFMA over 4 sub-partitions = 128 issue cycles per k-block = 128x128 acc x 2 ops
  at the FP32 rate (cc_per_acc_k 2). Correct.
- Double count: yes. The drain returns when the WG's own QGMMAs have run on the tensor pipe; that time is the unit's tc
  (per_unit). r7a put the nk drains on u_chain (added, t_chain 131 ns each: 24 x 131 ns = 3.1 us per 128x128 tile on a
  ~10 us tile). Change (C_DG_DRAIN, lower_moe._dg_kchain lockstep path = FI and TRT-LLM deep_gemm): drains on u_mchain
  (max with pipe time), u_chain = 3 per-tile steps, ilp 1. block_m 64 (1 WG) gets the same reading. SGLang DeepGEMM
  unchanged. launch.py untouched.
Kernel check at r7a theta (no refit), vllm FI CUTLASS fp8_block, median log(pred/meas): all rows +.154 -> +.057;
T 32-64 +.104 -> +.081, T 64-80 +.169 -> +.045, T 128-256 +.157 -> +.039, T > 1024 +.107 -> +.008. M2.7 ep2 T 64 -> 80:
measured 477 -> 546, predicted 515 -> 554 (r7a 525 -> 627); ep4 254 -> 292, predicted 272 -> 290. The step is still
there (about half its size); the level at T >= 80 now matches. T <= 16 stays +.31 (swapAB, many-EP rows): 9 launches
priced at ~3.3-4.4 us each vs ~2.5-3 us measured (the shared small-launch floor, not this lowering).
Triton pure-TP (no lowering change): at r7a theta the M2.7 tp2 rows are -.01..-.03 at T >= 80 and +.06..+.08 at T 16-64
(tp1 the same). The "missing" step is the T 16-64 plateau priced high, not BM64 priced low: there w13/w2 comp is ~1/3 of
t_hbm (BM16 swap_ab, 4 CTAs/SM), so the launch is t_hbm (eta_hbm .896) + waves x c_cta + small-launch floor; the measured
plateau implies ~4.45 TB/s on the weight stream. The compiled facts give no per-tile term to add at BM16 or BM64.
Expected: kernel level, FI fp8_block bias falls from +.195 toward 0 at T > 32 (T <= 16 stays high), MoE group S2 back to
about .165 or below; refit may move t_chain/eps_fp8 back toward r6a. FPM: EP decode at MoE rows > 64 loses most of r7a's
gain (tep/dep decode bias goes negative again, about -.05..-.08), tep2/dep2 prefill positive bias falls toward 0, pooled
p90 falls; pure-TP unchanged except through refit. If the EP gain vanishes, r7a's gain was the FI over-prediction
compensating a component under-priced in every mode; named from residuals in the results.

## Round 8 results (2026-12-18)
Refit (r8a, same rows/init/folds as r7a): S2 median over 179 families physical-safe .1619 (r7a .1623), physical .1624 ->
S2 rule keeps physical-safe. MoE group S2 (summarize.py, median over its 30 families) .156 -> .145; in-sample .150 -> .136.
theta barely moves (eps_fp8 .812 -> .811, t_chain, lat, eta_hbm unchanged): the change is in the lowering. vllm FI CUTLASS
fp8_block in/S2/bias .218/.212/+.195 -> .128/.119/+.098; by T: <=16 +.31 (swapAB, small-launch floor), 16-64 +.08..+.10,
64-256 +.04..+.05, 256-1024 +.06, >1024 +.01. M2.7 ep2 T 64 -> 80 measured 477 -> 546, predicted 515 -> 554; ep4 254 -> 292
vs 272 -> 290: the step is reproduced at about half its size, the level above 64 matches. Triton fp8_block unchanged
(.101/+.022).
FPM dev (uniform_random async, giant-KV apart), median |err| / p90 / bias, r7a -> r8a (run_step-r7a.log, run_step-r8a.log):
decode tep2 .033/.165/-.002 -> .101/.149/-.090; tep4 .023/.067/+.005 -> .066/.112/-.065; dep2 .032/.144/-.009 ->
.094/.124/-.088; dep4 .058/.118/-.043 -> .089/.147/-.083; pure-tp2 .066/.127/-.033 and pure-tp4 .073/.153/-.073 unchanged.
Prefill tep2 .089/.284/+.066 -> .087/.199/+.001; tep4 .062/.187/-.022 -> .084/.173/-.073; dep2 .100/.352/+.069 ->
.102/.261/+.017; dep4 .067/.202/+.011 -> .086/.160/-.029; pure-tp4 .113/.194/-.088 unchanged. Pooled .075/.239/-.001 ->
.090/.185/-.046. Direction as declared: r7a's EP decode gain vanishes once the FI family is no longer over-predicted.
Kept: the kernel family and MoE S2 improve and the change follows the compiled loop; r7a's FPM gain was the FI
over-prediction compensating another component.
Residuals (r8a, decode, real KV): every mode is over at B <= 64 (+.07..+.15; the MoE kernel plateau at T 16-64 is +.07..+.10
at kernel level in both backends: t_hbm at eta_hbm .896 + waves x c_cta + the small-launch floor) and under at B > 64,
growing with B (-.05 at 64-128 to -.10..-.14 at 256-1024). The deficit at B > 64 does not depend on KV per request (bias by
KV quartile flat, smallest at the longest KV), so it is not attention; it is not the MoE kernels (kernel level at T 128-1024:
FI +.04..+.06, Triton tp1/tp2 -.02..+.02, tp4 -.08). The absolute gap grows about linearly with tokens, ~7-19 us per decode
token per step (tep2 3.2 -> 5.9 ms, dep2 3.0 -> 6.4, pure-tp2 -0.3 -> 5.1 from B ~96 to ~384). Under-priced: a per-token
cost outside the MoE GEMMs and attention, i.e. the per-token non-MoE ops of the step (router/top-k, ar_norm, qkv/o_proj,
sampler) or the gaps between them in the step composition. Next driver: that per-token term, from per-op step data.
(breadth/results/*r8a*; step/results/run_step-r8a.log, step-breadth-h200_sxm-r8a-physical-safe.csv)

## Round 9 analysis (2026-12-18): the decode "per-token" deficit. No pricing change; nothing scored.
Question: is the r8a decode deficit at B > 64 (~7-19 us per token) a per-request host cost or a missing per-token GPU
op? Data: FPM dev decode, real_kv, KV <= 1e6, r8a theta, per-op predictions (compose.price per op class; /tmp scripts).
1. Not one per-token term. Residual (meas - pred, ms) by B is flat between thresholds in tep: tep2 +4.6..+6.0 from
   B 144 to 512, tep4 +2.0..+2.3 from 136 to 336. It moves in steps that every mode shares:
   - B 64 -> 72: the MoE token-tile step (Round 8: priced at half size). tep2 -3.1 -> +2.1, pure-tp2 -1.9 -> +0.3.
   - B 128 -> 136 (capture size 136): tep2 +1.3, dep2 +1.5, dep4 +2.5. At dep4 the predicted dp_comm falls 0.65 ms
     at B 129 (NCCL tuning-model switch); the measurement rises.
   - tp4, B 336 -> 352: +1.4 ms in pure-tp4 and tep4 alike; predicted -0.4. Padded T 352 crosses the sm90 TP4
     FlashInfer AR+RMSNorm fusion ceiling (2 MiB, T 341). Prefill agrees: every tp4 prefill row is above the ceiling
     (bias tep4 -.073, pure-tp4 -.089); tp2 is always fused (tep2 +.001). So the unfused tp4 path (custom AR
     2-stage + Inductor add+RMSNorm) is under-priced by about 11-15 us per AR in the step. Kernel level,
     vLLM_custom_graph tp4 at 2-4 MB is under by only 2-3.5 us. The mechanism is not identified.
   A real slope exists only in the pure-TP modes (Triton; pure-tp2 about 17 us/token from B 136 to 512; pure-tp4
   about 8) and in the DEP modes (dep4 about 20 us/token above B 256; dep2 about 11 above B 336).
   A pooled fit "G + s*B + per-mode intercept" gives s = 10.4 us/token and 1.5% median error. That fit is an
   artefact of these steps and slopes, not evidence of a common term.
2. Not host. The pure-tp4 cell runs `--no-async-scheduling`: its provenance resolved-config shows async_scheduling
   false; tep4/dep4 are null, which resolves to true (V0.25.1 config/vllm.py:992-1040). The model prices pure-tp4
   with the async window: a wrong structure fact. So pure-tp4 serialises all host work, while tep4 hides it.
   Natural experiment: (meas - G)(pure-tp4) minus (meas - G)(tep4) on matched points is -0.5..+0.5 ms for B <= 192
   and +1.3..+1.6 at 256-512. That bounds the serial host at about 0.5 ms per step and 3-5 us per request.
   This is too small to make a 7-19 us/token additive term under async scheduling.
   It also means HOST_COUNTS overstate the host: (80 + 17B) + (27 + 7B) framework ops x t_pyop 2.95 us is about
   70 us per request. That is C2 (HOST_BOUNDARY.md section 4). It is harmless while hidden under G.
   No per-request host primitive is identified (amendment 8 not met).
3. Not a missing replicated GPU op. The per-token ops priced in every mode are: sampler 2.5 us/token
   (fp32 copy, temperature, softmax, exponential_, div, argmax over V 200064; source re-read at v0.25.1:
   forward_cuda -> forward_native -> compiled_random_sample, no generators, no logprobs), router SGEMM 1-2, and
   logits all_gather 0.8-1.1. None can supply the deficit, and tep would show any of them.
4. MoE in-step vs kernel level (M2.7 shape, r8a, T 128 -> 512, per layer). Triton tp2 balanced: measured +35 us,
   predicted +21 (under by 2.2 us/token over 62 layers). tp4: +24 vs +15 (1.6). FI ep2: +54 vs +81 (over by 4.4).
   The FPM pure-tp2 slope implies about +124 us per layer for the MoE. That exceeds every kernel-level routing
   distribution (balanced +35, power_law_1.01 +91, power_law_1.2 +119), so routing skew alone does not explain it.
Next drivers, in order of size:
(a) The MoE 64 -> 80 tile step (EP: tep2 about 5 ms, 10%).
(b) The tp4 unfused AR+norm path (decode B > 336 and all tp4 prefill).
(c) The pure-TP and DEP in-step MoE slope above B 128-256.
(d) The dep dp_comm switch at B 129.
(e) The pure-tp4 synchronous window. This is small by item 2.

## Round 10 declaration (2026-12-18), written before any refit or FPM score with these changes
(a) Config fact. The pure-tp4 dev cell logs `async_scheduling: false` (measurements/provenance/resolved-config-node0.json);
tep4 (both phase configs) and dep4 log null (-> True); pure-tp2/tep2/dep2 have no resolved config (collector default,
async). Fixed in the FPM scenario (step/scenarios/m27-h200-pure-tp4-fpm.yaml `async_scheduling: false`), read by the
recipe (`_async_of`, None -> True) and by compose.host_terms per mode. Synchronous window from the harness code: a steady
decode row is the period between consecutive update_from_output entries (DYN is_2d975ac5:12-14,1948-1960), so the
previous update tail, this step's schedule and the worker chain are all inside: t = chain + update + max(H, G).
The per-request host counts (FPM_HOST_OPS, 17 + 7 per request) are interpreted-Python statements (C2 unit,
HOST_BOUNDARY.md section 4), not framework ops; at t_pyop they price 71 us per request against Round 9's bound of
3-5 us. C2 is not admitted, so they are now priced 0 (counted, reported as an unpriced gap); per-step counts keep t_pyop.
e2e cells: every InferenceX dev server log (135/135) prints "Asynchronous scheduling is enabled"; CI cells state
nothing (default True at their tags). No e2e mismatch; derived_settings.yaml unchanged. stepir refuses async false
(no Go composition); no cell uses it, so the Go IR and fixtures are unchanged.
(b)/(c) NCCL selection from source. torch 2.11 (vLLM 0.20-0.25, the FPM cells) links NCCL 2.28.9; nccl-tests rows are
2.29.2. New breadth/nccl_tune.py ports tuning.cc/enqueue.cc/search.cc/nvls.cc at v2.28.9-1/v2.29.2-1 (cites in its
docstring; LOWER_comm_misc.md Round 10). The Round 3 port sent AR n=8 to NVLS at ~2 MiB and AG/RS n=4/8 to NVLS at
~3-4 MiB with NVLS priced below ring LL (no 0.85 efficiency, AG/RS NVLS bw n x 50): wrong direction at every switch.
Now: AR n=2 LL<=1.64 MiB then Simple; n=4 LL<=2.39, LL128<=8.97, Simple; n=8 LL<=1.10 then NVLS; AG/RS n=2 LL<=2.04,
n=4 LL<=3.03 then Simple, n=8 LL<=4.43, LL128<=22.2, Simple (NVLS never). CUDA-graph capture: NVLS AR/AG on
DIVUP(32, nHeads) CTAs (nvls.cc:891-907); nccl-tests is not captured (capture=False). Simple hop = 3 one-way
traversals (data, fence_acq_rel_sys ack, tail; prims_simple.h:173-179), was 2.
What runs above the tp4 AR+RMSNorm limit (T > 341, re-read at v0.25.1): FI AR off (VLLM_ALLREDUCE_USE_FLASHINFER 0),
custom AR 2-stage (36 x 512, registered in graphs) for S < 8 MiB, torch symm-mem multimem 8-32 MiB, pynccl above
(Ring Simple at n=4), then Inductor add+RMSNorm. This is what the lowering already prices; no repricing of (b).
Expected at r8a theta: NCCL half/int8 bias -.383/-.401 -> -.378/-.394, every predicted switch now a rise (as
measured); still low (host floor = t_rt candidate, pending; Simple/NVLS fixed cost ~5-9 us above NCCL's own model,
not explained by code). Refit: overall S2 within +-.003. FPM: pure-tp4 decode bias up by about +.01..+.02 (adds
107 x t_pyop = 0.32 ms serial per step); dep4 decode slightly more negative at B >= 136 (dp_comm now LL -> Simple
at 3.03 MiB, priced ~8 us lower per layer: the (c) direction is NOT fixed, Simple ring mid-size is priced ~2x low);
every other mode and all prefill within +-.005.

## Round 10 results (2026-12-18)
Refit r10a (r8a argv, warm start r8a,r3b): S2 median over 179 families physical-safe .1594 (r8a .1619), physical .1606
-> S2 rule keeps physical-safe. comm_misc group S2 .2714 -> .2742, in .2416 -> .2464; no coefficient at a bound.
Kernel comm families, median log(pred/meas) over all rows (/tmp script, same metric before and after): nccl-tests half
-.383 (r8a) -> -.378 (new lowering, r8a theta) -> -.360 (r10a); int8 -.401 -> -.394 -> -.379; torch.distributed
(excluded) -.491 -> -.481. Fit bias_in / S2: NCCL half -.379/.360 -> -.357/.355, int8 -.390/.348 -> -.368/.338; vLLM
custom graph +.016/.357 -> +.018/.373; TRT-LLM +.128/.179 -> +.158/.198. Every predicted protocol/algorithm switch now rises
like the measurement (AR n=8 1 -> 2 MiB 21.1 -> 15.4 us before, now a rise; AG n=4/8 no longer drop to NVLS); the
level stays low: the host floor (t_rt, COEFFICIENTS.md section 8, still pending: admitting it changes launch.py `_launch`
and the Go IR) and a Simple/NVLS fixed cost 5-9 us above NCCL's own model that no code step explains (AG n=4 4 MiB
35.9 measured vs 16.5 priced). The 10 excluded comm families stay excluded: eager host-bound floors and an
unbarriered c10d call whose rank skew is not hardware work; no coefficient is identified for them.
FPM dev (uniform_random async; run_step-r10a.log), median |err| / p90 / bias, r8a -> r10a: decode tep2 .101/.149/-.090 ->
.100/.148/-.089; tep4 .066/.112/-.065 -> .064/.110/-.063; dep2 .094/.124/-.088 -> .091/.124/-.086; dep4 .089/.147/-.083
-> .086/.142/-.079; pure-tp2 .066/.127/-.033 -> .063/.124/-.028; pure-tp4 .073/.153/-.073 -> .059/.141/-.054.
Prefill tep2 .087/.199/+.001 -> .086/.198/+.001; tep4 .084/.173/-.073 -> .083/.174/-.073; dep2 .102/.261/+.017 ->
.100/.261/+.019; dep4 .086/.160/-.029 -> .084/.160/-.026; pure-tp4 .113/.194/-.089 -> .112/.196/-.087. Pooled
.090/.185/-.046 -> .088/.185/-.044.
Direction vs declaration: pure-tp4 decode +.019 (declared +.01..+.02): as declared. dep4 decode moved +.004, not
negative as declared (the refit theta, not dp_comm, dominates). Other modes within +-.005: as declared.
Gates (S1 decode <= .05, S2 prefill <= .08): not met in any mode. (b) the unfused tp4 path is derived and priced as
it runs; the 11-15 us per AR in-step gap stays unexplained. (c) the NCCL switch at the dep4 B 129 is now NCCL's own
(AG/RS n=4 LL -> Simple at 3.03 MiB) but the Simple ring is priced ~2x low there, so the predicted dp_comm still falls.
(breadth/results/*r10a*; step/results/run_step-r10a.log)

## Round 11 declaration (2026-12-18), written before any refit or FPM score with these changes
(a) NCCL chunk loops, Simple slices and per-slice sync from the device code at v2.28.9-1/v2.29.2-1
(breadth/lower_comm_misc.py nccl_launch, nccl_loops). Ring Simple: per chunk loop a rank runs n (AG/RS) or 2n-1
(AR) primitives, each SlicePerChunk = CHUNKSTEPS/SLICESTEPS = 2 sync rounds, empty slices included
(prims_simple.h:186-318); a round is poll -> subBarrier -> reduceCopy (dependent first load) -> barrier -> postPeer
(fence_acq_rel_sys + tail, 3 traversals on sending rounds). Ranks run in lockstep, so rounds are serial: link_steps
= loops x 2 x sends x 3, u_gdep and u_chain 2 per round (was one 3-traversal hop per ring step, no loops, no
barriers). LL/LL128 hops x loops. NVLS: first loop the NVLS_STEPS chain, each further loop one 2-traversal FIFO
hand-off (all_reduce.h:388-456; guessed). Loops from nccl_tune.choose (busiest channel). No coefficient changes.
Fixed theta r10a, nccl-tests median log(pred/meas): ring Simple -.051 -> -.015, NVLS -.209 -> -.181, LL/LL128/p2p
unchanged; AG n=4 4 MiB 17.7 -> 23.8 us (35.9 measured): the slice rounds explain about a third of the mid-size
gap; the rest (a Simple fixed cost of ~6-10 us above LL that no code step shows) stays unexplained.
Expected after refit: link_bw rises (large Simple sizes are over-predicted +.1..+.2 at r10a because the fit traded
bandwidth for the missing per-round cost); NCCL half/int8 bias -.357/-.368 -> about -.30; comm_misc S2 down; overall
S2 within +-.003. FPM: dp_comm AG/RS n=4 Simple (dep4 B >= 129) up ~5 us per collective at fixed theta, so dep4
decode bias up +.003..+.01 and the B 129 drop shrinks; pure-tp4 prefill nearly unchanged (pynccl only above 32 MiB);
other modes within +-.005.
(b) t_rt (COEFFICIENTS.md section 8) re-tested as an amendment-8 case on top of (a): rt_calls = 4 per NCCL
collective (nccl-tests, torch.distributed and the step model's pynccl), host += rt_calls x t_rt. Admitted only if
the fitted value lands in 0.25-2.5 us, not at a bound, and S2 (unseen family) is not worse than the (a) refit;
expected 0.5-1.5 us, NCCL LL small-size bias -.37 -> about -.2, the 10 excluded host-bound comm families still
not priced (their floor is Python/c10d, not rt calls). If admitted, the Go evaluator (expstep waves.go) gains the
same term and EvaluatorDigest is re-issued.
(c) pure-tp4 prefill in-step AR gap: source read at vLLM v0.25.1 pending; priced only if the code shows the work.

## Round 11 declaration (2026-12-18), written before any refit or FPM score with these changes
The MoE token-tile step at 64 -> 80 (FI deep_gemm; Round 8: priced at half size). Kernel check at r10a theta (no refit),
M2.7 shape, balanced, vLLM 0.25.0, launch breakdown (/tmp script): at T 64 the two grouped GEMMs are priced 307.6 + 167.1
us against HBM 281.3 + 140.8; of the excess, 23.3 us per GEMM is waves x c_cta with waves = 24 tile rounds of a
persistent kernel. At T 80 the w13 tile path (tc + cc) is 0.92 of HBM time; measured GEMMs are ~1.03 x HBM at T 64 and
~1.17 x at T >= 80. Checked against the compiled facts (lowering/cubin_facts.yaml jit moe_fi_deepgemm_fp8_block):
- Stage count (8 -> 5): with the fitted lat the ring needs ~0.9 MB in flight; 5 stages x 16 KB B per SM is ~10 MB. Not
  binding under any existing term.
- TMA multicast / cluster: the kernels compile with cluster 1 (template arg kNumTMAMulticast 1); no change at 128.
- CTAs vs SMs: N 3072 / block_n 128 x 128 local experts = 3072 tiles on 132 SMs = 24 rounds at both block_m: no new
  wave quantization at the wider tile.
- Per-expert tile padding: 2.5 rows per expert at T 80; already priced (MMA runs the padded rows; TMA zero-fills).
- Promotion path per warpgroup: the k-loop per stage and math warp is 4 QGMMA + 119.8 other instructions at block_m 128
  (w13; 112.8 w2), 108.6 at block_m 64; FFMA is only 64 of them. Order in the loop: barrier wait, 2 LDS, ARRIVE, 4 QGMMA,
  DEPBAR 0, arrive, promotion and descriptor/address ops: none issues under the MMA batch. block_m 128 runs 2 math warps
  per sub-partition, so the serial issue per k-block is 240 slots, not the 128 FFMA cycles priced.
Changes (breadth/lower_moe.py; no theta term added, launch.py untouched):
(a) C_PERSIST: the DeepGEMM-family persistent GEMMs (FI / TRT-LLM deep_gemm `_dgjit_gemm`, SGLang DeepGEMM
    `lower_deepep`) are one unit per resident CTA running its busiest tile loop (ceil(tiles / CTAs) tiles; the per-tile
    steps of C_DG_TILE scale with it), so c_cta is paid once per CTA wave, not per tile round (gemm(pack=True)). Not
    applied to the CUTLASS ptr-array / Marlin persistent kernels: at r10a theta packing them moves already
    under-predicted families further under (FI modelopt fp8 -.16 -> -.46), so there c_cta per round is standing in for
    per-tile work the lowering does not state; not claimed here.
(b) C_DG_SLOTS: FI / TRT-LLM deep_gemm cc_per_acc_k = 64 x math warps x compiled non-MMA slots per k-block /
    (block_m x block_n) (3.74 at block_m 128, 3.39 at block_m 64; was 2), the Round 5 Triton rule. swapAB rows keep 2
    (not compiled).
Kernel check at r10a theta (no refit), vllm FI CUTLASS fp8_block, 400 rows: bias/median |err| +.065/.082 -> (a) +.027/.078
-> (a)+(b) +.079/.095. Step error (median over 373 shapes of the T 65-128 minus T 33-64 residual) -.037 -> (a) -.036
-> (a)+(b) +.014. M2.7 balanced ep2 T 32/64/80/128/512/2048, log(pred/meas): r10a +.079/+.078/+.015/+.021/+.072/+.008;
(a) -.013/-.012/-.069/-.061/.000/-.044; (a)+(b) -.012/-.011/-.005/+.001/+.052/-.013 (ep4 alike). TRT deep_gemm fp8_block
+.134/+.130 -> (a) +.071/+.023 -> (a)+(b) +.080/+.036; wideep +.078 -> +.033 -> +.043; deepep context +.057 -> +.026.
Expected after refit: MoE group S2 down with (a); (b) fixes the step shape but raises the family level at T > 64 outside
M2.7 (the many-EP shapes, already over), so it may cost kernel S2. FPM: (a) lowers EP decode at MoE rows <= 64 (over
now, +.07..+.15) and EP prefill slightly; alone it makes EP decode at B > 64 more negative. (b) raises EP decode at
B > 64 (tep2 bias -.089 toward 0, the ~5 ms at B 64 -> 72) and EP prefill (tep2/dep2 prefill may go positive: the risk).
Pure-TP (Triton) unchanged except through refit. Both refits (a) and (a)+(b) are run; each is kept only if it holds at
kernel S2 and at FPM.
Triton T 16-64 plateau (item 2), no change: at r10a theta the M2.7 tp2 T 32 row is +.081; the GEMMs are priced HBM
(eta_hbm .897) + 18 x c_cta (6 + 12 waves at 4 CTAs/SM, BM16 swap_ab) = 17.5 us. The measurement is ~HBM at ~4.45 TB/s
with no per-wave additive cost; the compiled BM16 loop adds no work. The per-wave c_cta added outside the HBM max for
multi-CTA-per-SM memory-bound launches is the launch form (launch.py), not this lowering.

## Round 11 results, NCCL slice rounds (2026-12-18)
Refit r11a (r10a argv, warm start r10a,r3b; lowering of f59adb5fd; the concurrent DeepGEMM change d738fca86 landed
after it started): S2 median over 179 families physical-safe .1571 (r10a .1594), physical .1596 (.1606) -> S2 rule
keeps physical-safe; no coefficient at a bound. link_bw 347 -> 336 GB/s (declared: up; it fell), link_alpha .335 ->
.329 us. NCCL fit bias_in / S2: half -.357/.355 -> -.345/.353, int8 -.368/.338 -> -.353/.336 (declared about -.30:
short; the small-size LL host floor dominates the stratified sample). Kernel rows at fixed r10a theta: ring Simple
-.051 -> -.015, NVLS -.209 -> -.181; AG n=4 4 MiB 17.7 -> 23.8 us vs 35.9 measured.
t_rt test (b) (snapshot with rt_calls = 4 per NCCL collective; r11b): t_rt 1.29 us physical-safe, 1.32 us physical
(inside 0.25-2.5, not at a bound); NCCL bias -.345 -> -.109, NCCL S2 .353/.336 -> .227/.212; but overall S2
physical-safe .1571 -> .1647 (43 families worse by > .005, 27 better), physical .1596 -> .1579; best-to-best .1571 ->
.1579. Amendment 8 test 4 fails again: NOT admitted; launch.py `_launch`, the Go evaluator and EvaluatorDigest are
unchanged (results r11b-* kept as evidence). The 10 excluded comm families stay excluded.
(c) pure-tp4 prefill AR, source read at vLLM v0.25.1: the eager custom-AR input copy (custom_all_reduce.cu:86), the
symm-mem copy in/out (symm_mem.py:133,154) and the size thresholds are already priced (step/shared.py allreduce);
no separate barrier kernel (barriers inside custom_all_reduce.cuh:342,348 and CUDASymmetricMemoryOps.cu:141,159);
no stream sync or .item(). The gap is not explained by code; nothing repriced.
FPM dev (uniform_random async; run_step-r11a.log), median |err| / p90 / bias, r10a -> r11a: decode tep2
.100/.148/-.089 -> .109/.149/-.105; tep4 .064/.110/-.063 -> .073/.118/-.073; dep2 .091/.124/-.086 -> .099/.121/-.096;
dep4 .086/.142/-.079 -> .083/.140/-.081; pure-tp2 .063/.124/-.028 -> .063/.124/-.026; pure-tp4 .059/.141/-.054 ->
.056/.138/-.051. Prefill tep2 .086/.198/+.001 -> .085/.169/-.012; tep4 .083/.174/-.073 -> .088/.176/-.080; dep2
.100/.261/+.019 -> .101/.239/+.009; dep4 .084/.160/-.026 -> .081/.155/-.022; pure-tp4 .112/.196/-.087 ->
.111/.196/-.085. Pooled .088/.185/-.044 -> .089/.173/-.049.
Direction vs declaration: dep4 decode bias -.002 (declared +.003..+.01: not as declared; the refit theta dominates);
pure-tp4 prefill as declared; tep2/tep4/dep2 decode moved -.010..-.016 (declared within +-.005: not as declared,
through the shared theta, not the comm lowering). Gates (decode <= .05, prefill <= .08): not met in any mode.

### Open items for round 4
1. NCCL Simple/NVLS fixed cost: after slice rounds the mid-size Simple ring is still ~12 us low (AG n=4 4 MiB 23.8
   vs 35.9 us); measured intercept ~12-14 us + ~1.5 us per slice round, NCCL's own model base 8.4 + 3.4/step. No code
   step found for the base; check kernel prologue/epilogue (ncclShmem work loading, Simple conn setup) and the
   large-size slope (busbw 250-265 GB/s at n=2 vs 320-410 at n=4/8, link_bw 336 single value).
2. t_rt: identified (1.3 us) but fails amendment-8 test 4 on the physical-safe map; the shared-theta shift (lat
   1.96 -> 1.77e-7) worsens unrelated families. Re-test once the FPM/breadth host units are unified; the moe_fi 27
   runtime calls still need a recount from source before they can move to t_rt.
3. pure-tp4 prefill 7-9% low above the fused AR+RMSNorm limit: every code path at v0.25.1 is priced; look at
   piecewise-graph replay host cost and the custom AR kernel's in-graph timing at T > 341 with a trace.
4. NCCL p2p alltoall (-.65 LL / -.32 Simple) and LL small-size floors (-.37): host enqueue of grouped send/recv,
   unpriced.
5. Decode bias -.05..-.10 in every mode remains the main gate gap (Round 9 analysis).

## Round 11 results, MoE token-tile step (2026-12-18); declaration d738fca86
Refit r11ab ((a) C_PERSIST + (b) C_DG_SLOTS, r10a argv, warm start r10a,r3b; lowering of d738fca86 = the comm lowering
of f59adb5fd plus this change). Baseline with the same comm lowering and none of this change: r11a (comm round 11).
Kernel (median over 179 families of the per-family S2): r11ab physical-safe .1614, physical .1657 -> physical-safe; r11a
.1571. MoE group .1328 (r11a .1291, r10a .1350). K2 15/179 (r11a 14). In-sample median .146 (r10a .150), S1 .1555 (.1564).
The S2 loss is fold theta: 45 families better, 57 worse, led by Marlin families whose S2 moved .07 -> .11..21 with in/S1
unchanged. FI fp8_block family improves (S2 -.030), TRT deep_gemm fp8_block -.041/-.071.
FPM dev (uniform_random async; run_step-r11ab.log), median |err| / p90 / bias, r10a -> r11ab: decode tep2 .100/.148/-.089
-> .108/.148/-.104; tep4 .064/.110/-.063 -> .073/.118/-.073; dep2 .091/.124/-.086 -> .098/.120/-.096; dep4 .086/.142/-.079
-> .082/.139/-.080; pure-tp2 .063/.124/-.028 -> .062/.122/-.023; pure-tp4 .059/.141/-.054 -> .055/.136/-.049. Prefill tep2
.086/.198/+.001 -> .085/.169/-.012; tep4 .083/.174/-.073 -> .088/.176/-.080; dep2 .100/.261/+.019 -> .101/.240/+.010; dep4
.084/.160/-.026 -> .080/.155/-.022; pure-tp4 .112/.196/-.087 -> .110/.195/-.084. Pooled .088/.185/-.044 -> .089/.173/-.048.
r11a's FPM table equals r11ab's within .001 in every cell.
Direction vs declaration: EP decode at B > 64 did not rise (tep2 bias -.089 -> -.104): with the kernel step now priced
(M2.7 ep2 T 64 -> 80 within .02 at r10a theta) and the T <= 64 plateau removed, EP decode loses at B <= 64 what the
plateau over-prediction was supplying. Compensating error, named: the FI plateau (+.08, waves x c_cta on 24 tile rounds)
was offsetting part of the in-step EP decode deficit, which is not the MoE kernel.
Not kept: kernel S2 is worse than r11a and FPM is unchanged. The code stays behind R11_PACK / R11_SLOTS = False (the
r10a lowering); theta of record is r11a. An (a)-only refit was not obtained: its tag collided with the comm round's r11a
(the run resumed that fit's checkpoints), so the (a)-only FPM run is discarded.
Round-4 drivers (logged in LEVERAGE.md): the in-step EP decode deficit at B > 64 (not the MoE kernel), c_cta per tile round
in persistent and multi-CTA memory-bound launches (launch form), vLLM 0.19 wna16 Triton k-loop (compiled, not priced),
the moe_wna16 CUDA path, mamba2 token-major conv SASS, mxfp4 matmul_ogs registers, DSA generation module.

## r4 joint fit (PREREG3 amendment 5), dev only — 2026-12-20

Harness r4fit/ (joint.py, run.py; tests mutation-checked); result r4fit/results/fit-r4-joint.json. Scoreable
layered dev cells: 57 (gpt-oss-120b 45: IX v0.20.2/v0.21.0/v0.22.0 + CI; DeepSeek-V4-Pro 12: IX v0.21.0/v0.25.1).
Free-set candidates (FREE_RULE): nvls_bw, t_host, t_pyop, t_frame; all others frozen at r11a. None kept:
t_host 6.81->8.26 us and t_pyop 2.96->2.52 us leave LOFO/LOVO mean4 unchanged (0.1397) and t_host worsens
kernel S2 0.157->0.164; nvls_bw (5.36e5 B/us) and t_frame (8.09 us) fall outside their bands, and t_frame
worsens LOFO (0.140->0.191). Primary θ = kernel-only h200-r11a (sha256 ede85c93fa61b6591e1273cf5f24df648eb3ad978d8954ebebacdd69e1b8e502). Residuals go to their layers:
gpt-oss ITL/TPOT +15-17% (Marlin MXFP4 experts at E128/K2880, FA3 decode at large B: L3/L4); DeepSeek-V4
TTFT 65%, tput 51% (L5/L6); MiniMax-M2.5 TP4 not like-for-like (DEEP_GEMM / FlashInfer block-scale env), EP not lowered.

## r4 residual triage and host-θ design (PREREG3 amendment 6), dev only — 2026-12-20

Branch exp/r4-hostid; lowering as of 37c904c21. Amendment 6 (host θ identification) was frozen in 065d4acf8
before any host fit; no host fit was run. Tool r4fit/triage.py: the Jacobian of 63 scoreable layered dev cells
(252 rows) in 25 L1 terms, by central difference ±0.1 log through Go overlays. Report attrib/RESIDUAL_TRIAGE_R4.md;
JSON r4fit/results/triage-r4.json.gz.
- Host-critical rows: 27 (DeepSeek-V4 26, MiniMax 1). gpt-oss host share 0 everywhere.
- No host shift is attributable to θ (one family reaches it). Host classes: κ 129 (t_host/t_frame corr .95);
  after the rule-5 tie t_frame := t_pyop, κ 4.8.
- Precondition (rule 9, X 5%): **does not hold.** Open: DeepSeek-V4 v0.25.1 TTFT +8.2%, c128 TPOT +17.4%,
  tput -17.8%; MiniMax TP8-EP c32 TTFT -54%.
- Rule 6 excluded DeepSeek-V4 on h200-cw (Xeon 8562Y+): host-critical median +48% vs +4.0% on dgxc (8468).
- Top lowering suspects: gpt-oss IX ITL +16.5..17.7% (A9 experts, all versions; exp/r4-gptoss); gpt-oss CI TTFT
  -67% (A10 queue, not step pricing); MiniMax TP8-EP TTFT -29..-37% (EP comm path; exp/r4-w4d); DeepSeek-V4
  v0.25.1 c128 ITL +31% (GPU-critical decode; exp/r4-w4d).
- SGLang: no layered L2, so it is not triageable against θ.

### r4 residual triage on r4-int (ec17844a2), MarlinStripes off and on — 2026-12-20

- 72 gated dev cells (288 rows) plus 12 MiniMax TP4 diagnostic cells; DeepSeek-V4 DP8-EP now scoreable. SGLang still untriageable (no layered L2).
- Precondition (amendment 6 rule 9): fails both. Off: one host-critical family (DeepSeek-V4) and v0.21.0 TPOT +5.1% open. On: one family. cw (8562Y+) DeepSeek-V4 host rows +34..38% vs dgxc +3%: excluded by rule 6.
- Identifiability now numerically fine (host-critical κ 5.3 / 4.1), but every column is one family.
- Suspects: gpt-oss IX ITL +18..20% (on +11..12%, Marlin MXFP4, r4-gptoss); DeepSeek-V4 side-stream overlap over-credit, masked by the stripes-off Marlin over-price, low-c ITL -18..-35% with stripes on (L6, r4-w4d); gpt-oss CI TTFT -62% (A10 queue); MiniMax TP8-EP TTFT -28..-37% (EP comm); MiniMax TP4 low-c ITL +68..84% host frames class (t_frame 0.6-1.1 µs or over-count); Kimi Humming Marlin stand-in is L2/L4 lowering by construction, not measurable on dev (held out).
- No host fit run. Report attrib/RESIDUAL_TRIAGE_R4.md.

### r4 triage at r4-int b7a0d34cb; host rows; cw clock test; amendment 7 — 2026-12-20

- 87 cells (300 rows), with SGLang Kimi TP8 layered (GPU-critical, within ±3.5%; a fourth GPU family). Precondition: (a) fails in both variants (DeepSeek-V4 only); (b) passes in both (off +4.9% margin).
- Public host rows (band check, not admitted under amendment 6 rule 3(a)/(b)): H2 (Xeon 8481C) is over-predicted by +24..27% at V0. Its frames-free B1/B32 contrast (ratio 1.31) puts the excess in frames, which bounds t_frame to 0.25-1.3 µs. The blis t_frame sweep closes MiniMax TP4 c2-c4 at 0.75-1.0 µs, inside that bound. Classification: a frames price, not a MiniMax count error. Nothing was fitted.
- cw vs dgxc: published clocks (8468 2.1/3.8 GHz, 8562Y+ 2.8/4.1 GHz) predict cw 0.75-0.93x; observed 1.37-1.42x slower. The 1/clock law is refuted for this contrast; the rows stay excluded.
- PREREG3 amendment 7 (tokenize HostCPU term, scope (host-CPU key, tokenizer), one-worker CI rows) committed before any fit.

### r4 precondition at r4-int b5306ae16 (r4-moe fixes), cw as a second key — 2026-12-21

- Sign audit: only the cw prose (§0.3) and the rate sign in clock_adjust/clock_law (now fixed with rate_sign, mutation-checked) were wrong. MiniMax TP4 c<=4 is revised: blis over-prices the host, and that hides a 12-26% small-M device under-price. The real decode is not host-bound (cw ITL = dgxc ITL at c2). The t_frame 0.75-1.0 match was a compensating error and is withdrawn.
- PREREG3 amendment 8: host θ in cycles at each key's published base clock; a key is admitted by the clock law within ±0.15 log; rule 9(a) still needs two families; a leave-one-key-out fold is added.
- b5306ae16: the clock law holds (cw 0.72 vs 0.75). 9(a) fails under both readings (DeepSeek-V4 only). With cw admitted, 9(b) also fails, on single cw high-concurrency cells. The host fit may not run. Nothing was fitted.
