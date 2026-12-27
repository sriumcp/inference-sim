# PREREG4: round 5 protocol (H200)

Committed before any round-5 data is opened. It is not edited afterwards. A change is an amendment
appended below, dated, stating whether any new data had been seen. PREREG3's rules carry over unless
this file overrides them: like-for-like classification, amendment 10 (invalid runs), the host-fit
rule 9, and amendment M's form. Plan: `../PLAN_R5.md`. Standing agent rules: `../BRIEF_R5.md`.

## 1. Model under test

The layered core at the frozen commit, with its default θ (named by file and sha256 at freeze). Today's
BLIS is the standard core at the same commit, and R10 holds for it: it matches the upstream base
`git merge-base origin/main <commit>` except for the entries in `testdata/bytegate/approved_drift.yaml`.

## 2. Data

- **Dev.** Every round-4 dev cell; every round-4 held-out cell (opened once in round 4, so dev from now
  on); and every new round-5 source not listed under held-out below.
- **Held-out (sealed; identities and hashes in `SEAL_R5.md`).**
  1. InferenceX DeepSeek-V4.1-Flash on vLLM v0.35.0 / H200, the 32 records in SEAL_R5.md, minus record
     449412, which round 4's survey may have exposed. That leaves 31 records.
  2. ConfigIQ revision 9a3f3cc45d7ae846e4613dabc9dcb9a3784a0106: the H200 pairs moonshotai/kimi-k2.5,
     openai/gpt-oss-120b, and both gemma-4-26B-A4B pairs (fp8-dynamic and bf16). The bf16 pair moves to
     held-out with its fp8 sibling, so that no dev work touches that model. This overrides SEAL_R5's
     dev assignment of the bf16 pair, and is decided before any value is opened.
- No held-out value is read before freeze. Metadata (identities, configuration, counts, hashes) may be read.

## 3. Metrics and floors

The gated metrics per source are as in PREREG3: median TTFT, ITL, TPOT and output throughput per GPU for
vLLM sources (InferenceX, vLLM CI, ConfigIQ); TTFT, latency and output throughput for SGLang static-batch
sources. Error is |sim/measured − 1| per cell, and the median is taken over the scored cells of a source.
The floor is the F1 same-commit floor where repeats exist, otherwise F2. A source with no floor is
reported with "no floor", and the floor clause of E2′ cannot pass for it.

## 4. Gates

- **E2′ (decides the round).** On held-out, for each source × gated metric: layered ≤ 0.8 × standard,
  or both ≤ floor.
- **E1.** On held-out, for each source × gated metric: layered ≤ 10%.
- **Coverage.** A held-out source with fewer than 6 like-for-like scored cells is reported as uncovered.
  It neither passes nor fails E2′/E1, and the report states it.
- **F1 (speed by construction).** Every lowerable family × step kind is under the layered fast-path laws
  (work-count flat, zero allocations). Every layered cell in the held-out scoring takes the delta path or
  a reason on the exemption list.
- **F2.** The median CPU of the layered bench twins is ≤ that of the standard twins, and G2 (≥2× main,
  byte-identical outside approved drift) still holds.
- **R10.** As in §1.

## 5. Fitting

θ is fitted only to kernel rows, or to e2e dev rows under a pre-registered amendment, and never to
held-out. Before a host fit, PREREG3 rule 9 must hold (identifiable, and no lowering error above 5% in
host-critical cells). Each fit declares beforehand its terms, rows, loss and bands, and its gates are
chosen before it runs. A lowering change never conditions on a model or architecture name in shared
layers; a repocheck enforces this.

## 6. Freeze and held-out

The freeze record names the commit, the θ file and sha, the cells files and every measured input with
its sha, the scorer commit, and the like-for-like rules. It is committed and pushed before held-out is
scored. Held-out is scored once, with `e2e/score_all.sh --split heldout --freeze <record>`. A run that
fails mechanically before producing a score may be repeated once, and the report says so. Nothing is
tuned after held-out opens.

## 7. Stop rule

Once E2′ holds on dev with margin on every covered source, the round starts no new investigation and
freezes.

## Amendment N (2026-12-21): Marlin block-8 decode form and balanced-routing harness, before any change or rescore

**Why.** Round-5 D1 (gpt-oss decode over-price, LEDGER_R5 #4) localized the error to the experts role. At
every dev decode cell vLLM picks `block_size_m = 8` (`experts/marlin_moe.py:317-319` @3b3ffc97), which runs
`mma_trans`, so a tile's tensor work is 8 rows (`csrc/moe/marlin_moe_wna16/marlin_template.h:270,1144-1146`).
The layered core prices 16. Round-4 A9 rejected the block-8 form only because `TestMarlinRowsHarness`
routes AISimulate's balanced rows binomially, while AISimulate's `balanced_logits`
(`collector/helper.py:2780-2796` @8ae6b658) activates exactly min(E, T·k) experts.

**Changes (lowering and harness; no model-name conditionals).**
1. The harness prices balanced rows with the exact balanced active-expert count. Rows marked as
   power-law keep their own routing.
2. L4 counts block-8 tiles as 8 rows of tensor work wherever the lowered `block_size_m` is 8. The rule comes
   from the vLLM and SGLang selection code; SGLang's own selection is read, not assumed.
3. eps_mma2 alone is refit by Amendment M's procedure, with the same rows, loss and band.

**Gates (unchanged from Amendment M, fixed now).** GM1, GM2 and GM3 as in PREREG3 Amendment M. The GM3
baseline is h200-r12m priced on the corrected harness (change 1 only), so the harness fix is not counted as
a gain. If GM1–GM3 hold and the value is in band, the refit θ becomes the layered default. If not, the
round keeps r12m, and changes 1–2 land only if GM3 holds at the r12m eps_mma2. The e2e dev score is
reported afterwards and is not a gate for this amendment.

## Amendment O (2026-12-21): FA4 sm90 head-dim-512 attention motif, lowering only

D2 found that the d512 motif applies no causal saving to prefill (8k causal priced as a 2k chunk on 32k
context, 1.7× the published rows) and under-prices decode at 128×8.7k by about 17%. The reference is the
H100 "main" (8dd9eae) timings in the vllm-flash-attn #223 PR body. The pin builds 8bfb5666, which runs the
same d512 FP8-KV path. The fix is to the motif's work and traffic counts, not to θ. Its test is checked
against those rows, carried as H100 rows priced at H100 θ-free ratios: the prefill causal/non-causal
ratio and decode scaling in context. A residual uniform under-price of about 25% in the rest of the
Gemma step (LEDGER_R5 #3) is not identified from found data and gets no term.

**Amendment N result (2026-12-23).** GM1, GM2 and GM3 all fail (Marlin S2 0.098 → 0.116; fitted eps_mma2 0.309;
SGLang families +0.03 to +0.11). r12m stays, and the 8-row change does not land by itself. By block size the
old form reads +4% to +15% at block 8 and the 8-row form −5% to −19%, while blocks of 16 or more rows, which
the change does not touch, read −7% to +8%. So the tensor count is right and another cost of the small
block is under-counted.

## Amendment P (2026-12-23): Marlin's k-slice from compiled instruction counts, before any pricing with it

**Why.** The dequantisation cost (11/2 operations per MXFP4 weight, 7/2 per int4) is a round-3 hand count, and
the motif adds it to the tensor time. The released kernels are now read: the compute_80 PTX of
`_moe_C_stable_libtorch.abi3.so` in the vllm 0.30.0 wheel (sha256 ef52ee58…66ac4), compiled for sm_90 by
ptxas 13.0 (what the driver does at load), disassembled by nvdisasm 13.5 (`lowering/marlin_issue.py`). In the
unrolled k-loop a warp issues about 130 instructions per 16-deep slice for MXFP4 (98 for int4) at block 8 and
at block 16, of which 4 and 8 are HMMA; at block 64 it issues 177 to 217 (141 to 184), of which 32 are HMMA.

**Changes (lowering only; no model-name conditionals, no new θ).**
1. Block 8 is 8 rows of tensor work (Amendment N, change 2).
2. Dequantisation operations are replaced by the warp's issued instructions, keyed by (weight type, thread
   configuration, thread_m_blocks, block 8 or not). An issue slot is one cycle of 32 lanes, which is 64
   operations at the FP32 peak (2 per lane per cycle); eps_cc applies as everywhere.
3. A CTA's issue time and tensor time overlap (the template orders its loops for this,
   `marlin_template.h` "encourage overlapping dequantization and matmul operations"): the unit takes the larger of the two
   (ILP 2, the value the other motifs use for overlapped pipes), not the sum.
4. SGLang's JIT kernel has the same structure and thread configurations; it uses vLLM's counts. Named deviation.
5. eps_mma2 alone is refit by Amendment M's procedure (same rows, loss, band).

**Gates.** GM1, GM2, GM3 as in Amendment N, against the same baseline (r12m, old form, corrected harness).
Adopted only if all hold and the value is inside the band.

**Amendment P result (2026-12-23).** All three gates fail (Marlin S2 0.098 → 0.144, fitted eps_mma2 0.269): with
overlap, blocks of 8 and 16 rows read 8% to 30% low and blocks of 64 rows 1% to 14% high. The overlap (change 3) is wrong.
A diagnostic on the same dev rows (`attrib/marlin_cycles.py`) divides each measured time by the instructions a
scheduler issues. The median over a block size is a line in the HMMA share of the issued instructions, the same
line for both engines and both weight types: about 1.36 cycles per instruction (1/eps_cc is 1.27) plus about 7.7
cycles per HMMA.16816.

## Amendment Q (2026-12-23): Amendment P with issue and tensor time added

Written after P's result and the diagnostic were seen, before any pricing with this form. It is the third form
tried on these rows (N, P, Q), so the gates on them are weaker evidence than a first try; the H100 check below
is the independent one.

**Changes.** P's changes 1, 2, 4 and 5; change 3 is dropped (ILP 1, the sum, as before P).

**Gates.** GM1, GM2, GM3 as in Amendments N and P, same baseline. In addition **GQ (nothing refit):** on
AISimulate's H100 rows of the same Marlin families (8ae6b658, `h100_sxm/moe`, balanced, moe_ep_size 1), priced
with the refit eps_mma2 and every other term of the H200 set, the mean over families of the median |log error|
does not exceed the old form's at r12m. Adopted only if GM1, GM3 and GQ hold and the value is in band; a GM2
failure alone is reported and does not block, because GM2 tested Amendment M's own mechanism.

**Amendment Q result (2026-12-23).** eps_mma2 refit 0.459. GM1 holds (0.0980 → 0.0834). GQ holds on 2,511 H100
rows with nothing refit (0.0892 → 0.0758; the worst family +0.004). GM2 fails (0.137 → 0.146; not blocking).
GM3 fails on two families: `vllm_gptossmxfp4moe_triton…monolithic` (+0.054) and SGLang
`sglang_marlin_moe_situ_as_silu/w4a16_mxfp4` (+0.033). Not adopted as it stands.

## Amendment R (2026-12-23): triton_kernels' MXFP4 matmul_ogs issues wgmma, before any pricing with it

The first GM3 failure is a family that should not read eps_mma2. On Hopper, matmul_ogs multiplies MXFP4 weights
transposed: `acc = tl.dot(w, x, acc.trans(), …)` (triton_kernels v3.5.1 `matmul_ogs_details/_matmul_ogs.py:334-342`),
so the dot's M is BLOCK_N (256), not BLOCK_M. Triton's rule (M a multiple of 64) then gives wgmma at every
BLOCK_M. The motif tests BLOCK_M and prices mma.sync below 64. The compiled k-loop agrees: at BLOCK_M 16, 32,
64 and 128 it holds 16 HGMMA and no HMMA (`lowering/triton_ogs_kloop.py`, Triton 3.5.0, sm_90).

**Change.** For MXFP4 weights MatmulOGS applies Triton's rule to the transposed dot (M = BLOCK_N, N = BLOCK_M).
No count or θ changes. The round-3 evaluator's sample rows of this family get the same correction.
**Gate GR.** At r12m the family's median |log error| does not worsen by more than 0.01. If GR holds the change
lands, eps_mma2 is refit without this family (it no longer reads the term), and Q's gates are rerun as written.

**Amendment R result (2026-12-23).** GR fails: 0.225 → 0.343 (signed −0.225 → −0.343). The instruction type is
right by source and by compile, so it exposes a cost the wrong type was hiding.

## Amendment S (2026-12-23): the same kernel's decode from its compiled instruction count, before pricing with it

The motif's decode cost for this kernel is "2 operations per weight (round 3, guessed)". The compiled k-loop
(Amendment R) issues 920, 1001, 1152 and 1455 instructions per 128-deep step at BLOCK_M 16, 32, 64 and 128, for
128 weights per thread. The change is R's plus these counts at 2 operations per issue slot, the convention of
Amendment P. **Gate GS**, as GR: the family's median |log error| at r12m does not worsen by more than 0.01 against 0.225.

**Amendment S result (2026-12-23).** GS fails: 0.225 → 0.354 (signed +0.299).

## Amendment T (2026-12-23): S with asynchronous overlap, last form tried for this kernel, declared before pricing

wgmma is asynchronous: the warps issue the next step's decode while the tensor cores run, unlike Marlin's
synchronous mma.sync (Amendment P's overlap failed there). Change: S with the unit's tensor and issue time
overlapped (ILP 2). **Gate GT**, as GR. If GT fails, the kernel keeps its r12m form and the amendment line for it
ends; it is then a known gap in the paper's table, not a term.

**Amendment T result (2026-12-23).** GT holds: 0.225 → 0.230 (limit 0.235), signed −0.225 → +0.090. The kernel's
inputs are now read, not guessed. eps_mma2 no longer reaches it.

**Refit and Q's gates rerun as written (2026-12-23).** eps_mma2 0.502.

| Gate | Result |
|---|---|
| GM1, Marlin leave-one-family-out | holds, 0.0980 → 0.0714 |
| GM2, TP trend | holds, narrowly (TP1−TP8 0.1368 → 0.1358; slope −0.0449 → −0.0447) |
| GQ, H100 with nothing refit | holds, 0.0892 → 0.0644 |
| GM3, no reached family worse by > 0.01 | **fails** on two: SGLang 0.5.14 `sglang_marlin_moe_situ_as_silu` MXFP4 +0.025 (on H100 +0.007), `kda/flashkda_fwd` +0.015 |

By the declared rule r12m stays the default. The refit value is scored end to end as a candidate and reported beside
it, never in its place. The H100 rows were not used by any fit but share the H200 rows' shapes.

## Amendment U (2026-12-23): T on the end-to-end development cells, and the reported candidate

T passed its kernel comparison and failed end to end: on the gpt-oss cells of vLLM CI its asynchronous overlap makes
ITL worse than S without it. The OGS MXFP4 pricing therefore stays as it was before R to T. The reported candidate
("r13", `theta/r13/`) is the r12m set with two changes, the Marlin instruction count of P/Q and the frame price from the
development traces. **It still fails gate GM3** (no family worse by more than 1 point): two kernel families are worse. It
is reported as a candidate, beside the default, whatever the sealed tests say; the rule for adopting it is rule 4 of
SEAL_R5_H100.md. `theta/r13/.../h100-r13.yaml` repeats the H200 values scoped to H100; nothing in it is fitted.

## Amendment V (2026-12-23): how unevenly a model uses its experts, a layer-7 fact measured from the weights

BLIS assumed that each token picks experts uniformly. Published weights say otherwise: a step touches fewer distinct
experts, and the grouped GEMM's time follows that number. The fact is one number per model and kind of text,
`routing_spread` in the model's graph: the chance p that a token picks a given expert is Beta(a, a(E/k - 1))
distributed over experts, so a -> infinity is the old uniform rule. A graph that states none keeps the uniform rule.

*How it is measured.* On a CPU, with no timing: the published weights are run on a batch of token sequences and the
router's choices recorded; a is the value whose expected number of distinct experts equals the measured mean over layers
for steps of 16 requests. The script is `routing_spread.py`. **The values measured here for gpt-oss-120b are wrong; see Amendment LL.**

*Which text.* The InferenceX client sends consecutive token ids from a random offset, at temperature 0 with ignore_eos.
Expert use depends on the text, so the InferenceX cells take the value measured on that workload: positions of the
continuation, not the prompt. The continuations are written by gpt-oss-20b (same family and tokenizer), because 120b
cannot generate on the machine we have. This replaces an earlier plan to use ordinary text (a about 0.55 over the layers
seen then); the switch was made on 2026-12-23, before any sealed cell was opened, on the reasoning that the workload is an
input that a user states. Cells with ordinary text use the ordinary-text value.

*Disclosure.* The development cells had been scored with a in {2, 1, 0.5, 0.35, 0.25} before this measurement finished,
so the development gain is not held-out evidence. The sealed H100 and B200 gpt-oss cells are.

## Amendment W (2026-12-23): the final sealed opening, declared before any metric value of these records is read

Cells: every cell of `cells_bw.yaml` on vLLM v0.22.0, v0.24.0, v0.25.0 and SGLang v0.5.14, v0.5.16 (330). Predictions, hashed
in `FREEZE_R5_BW_FINAL.json`:
- `bw-final.jsonl`: today's core, uniform expert use, no constant changed since the settings check. A cell it cannot price is listed.
- `ais-final.jsonl`: AISimulate `predict` on the same cells, its own B200 and H200 kernel tables. No ITL where the server streams
  in bursts (it does not model the setting).
- `chg-final.jsonl`: change prediction across a GPU generation (`change_from_h200.py`): the H200 measurement of the same model,
  engine, parallelism, lengths and concurrency, times the predicted ratio. Newest-equal release first, else the oldest H200 one.

Claims, each reported as holding or failing (median |error|; intervals resample configurations):
1. W1: today's core is below AISimulate on TPOT and on throughput over shared cells, 95% interval of the difference below zero.
2. W2: change prediction is below reuse of the H200 measurement on TPOT and on throughput, interval below zero.
3. W3: today's core on these cells is within 3 points of its settings-check medians on TPOT and throughput. BLIS prices these
   releases alike, so a larger gap measures drift between engine releases that its lowering does not have.
Seen on the opened cells before declaring: W1 8.5 against 13.7% and 7.5 against 14.1% (223 cells); W2 8.4 against 37.6% and 7.7
against 29.7% (92 cells), where predicting B200/B300 directly gives 8.0 and 6.8%.

## Amendment X (2026-12-23): how unevenly experts load the ranks (MiniMax-M2.5), development only

`routing_rank_profile.py` measures, from the published weights, the busiest expert-parallel rank's share. A cell names the profile
through the scenario's existing `routing` block. No constant changes and no result is a gate. H100 cells rerun with it are labelled
as made after the opening. A serial CPU/GPU prefill step would fit the remaining TTFT gap but has no cause in the engine's source
(no per-layer synchronization on the Triton path at v0.22.0), so it is not adopted.

## Amendment Y (2026-12-23): the layered core on Blackwell with vLLM, development on opened cells

**What changed.** (1) A kernel with no `sm_100a` row borrows the Hopper build's structure and says so in the row it returns. (2) The
constants are one set fitted on B200 kernel rows (`theta/family_bw`), used for every Blackwell GPU. (3) The routed experts on
compute capability 10 are FlashInfer's TRT-LLM kernels, read from FlashInfer v0.7.6.post1: the tile rule, the tile grid and the
instruction shape come from its source and its cubins' names; four rates per operand format are fitted on the B200 rows of vLLM
0.25.0 (`theta/family_bw/fit/trt4.py`). (4) vLLM runs FlashInfer's autotuner at start-up; the tuned kernel has no public
measurement and is priced at the tensor pipe's datasheet rate, an assumption.

**Not declared before the data.** The form of (3) was written while looking at B200 rows, and the B300, GB200 and GB300 errors were
printed during that work. No constant was fitted to them. (4) was adopted after the opened B200 v0.21 cells showed prefill 51% too
slow at 8192 tokens. All of this is development. The test is the 330 sealed newer-release cells, predicted by a frozen version.

## Amendment Z (2026-12-23): what the engine's own release runs, and the host's cheap actions, development on opened cells

**What changed.** (1) *Attention on compute capability 10* is TRT-LLM's generated kernel over the stated cache (FlashInfer selects
it for vLLM's FLASHINFER backend), its work per unit fitted on B200 rows of AISimulate only (`motif/trtform`). (2) *MiniMax-M2's
layer follows the run's release*, read from vLLM's tags: up to v0.22.1 the q/k norm is two Inductor kernels around an all-reduce,
and up to v0.25.0 the fp32 gate is a full fp32 GEMM (every token count up to v0.22.1, above 32 tokens from v0.23.0). The pin's
kernels (Lamport norm, bf16x3 gate) came later. No constant was added. (3) *A tensor binding or view on the host costs less than an
operation*: `t_view` 0.36 us, measured with a microbenchmark on this machine's CPU (`theta/r14/hostcpu.py`), not fitted. Before, both
were priced as operations. (4) *FP8 experts use FlashInfer's default configuration*; the tuned one stays for MXFP4 weights.

**Not declared before the data.** (1)-(3) were looked for because opened H200 and B200 v0.21 MiniMax-M2.5 cells were off, and (4) was
chosen from the opened B200 cells: the source gives the autotuner for both formats, so (4) is an empirical choice. A first count of the
fp32 gate matched the measured prefill by rereading the tokens once per expert column; that is not how a tiled GEMM reads, so it was
corrected before any scoring run, though the correction fits worse on the one configuration tried.

**Known gap.** FlashInfer's FP8 expert rows on B200 fall in two groups about three times apart in time per tile. Its default choice
among kernels depends on a list shipped as binaries, so the group cannot be derived; MiniMax-M2.5's shapes are in the slow one and are
priced 20-30% low above 4096 tokens.

The sealed newer-release cells are untouched. H100 results opened under the frozen version are not restated with these changes.

## Amendment AA (2026-12-23): the final opening also scores the one-set-per-family version, declared before any sealed value is read

**What changed since Z, development on opened v0.21 cells.** DeepSeek-V4-Pro's experts on compute capability 10 run TRT-LLM with
MXFP4 weights and MXFP8 activations, as vLLM selects; they had been priced on Hopper's kernel. B300 reports `sm_103a`, which the
selection rules did not recognise, so B300 cells had been priced on Hopper kernels too. V4's host counts are split into operations,
metadata reads and Python frames. The NVFP4 MiniMax-M2.5 checkpoint is refused, not priced as FP8.

**Added predictions.** `fam-final.jsonl`: the layered core with one constant set fitted on B200 kernel rows (`theta/family_bw`), every
vLLM cell of Amendment W it lowers: gpt-oss-120b, MiniMax-M2.5 (FP8) and DeepSeek-V4-Pro, on B200 and B300. The expert-use values are
`catalog_bw`: gpt-oss-120b 0.20, measured from the weights; MiniMax-M2.5 0.6, measured on its first 32 of 62 layers. DeepSeek-V4-Pro
uses even expert use (not measured). Cells it refuses stay on today's core and are counted.

**Claims,** on the cells both cores price, same rules as Amendment W:
4. AA1: the family version is below today's core on TPOT and on throughput, 95% interval of the difference below zero.
5. AA2: on B300, whose rows and runs fitted no constant, its TPOT median is within 3 points of its B200 median for the same models.
6. AA3: it is below AISimulate on TPOT and on throughput over shared cells, interval below zero.
Seen on opened v0.21 cells before declaring (TTFT, ITL, TPOT, throughput, %): gpt-oss-120b on B200 8.0/4.9/4.3/4.7 against today's
15.7/8.7/3.8/3.5; MiniMax-M2.5 on B200 10.5/6.2/6.1/8.2 against 10.1/11.1/10.6/7.5; DeepSeek-V4-Pro on both, 35 cells,
15.2/10.9/11.9/13.4 against 25.4/15.9/19.2/25.2. It prices MiniMax-M2.5 and DeepSeek-V4-Pro about 10% too fast on every metric; no
cause was found in the source.

**Left out of every score.** Three SGLang DeepSeek-R1 cells (`tp1dp4ep`, 8192x1024) ran one GPU per rank with four data-parallel ranks.
BLIS's SGLang engine does not take data-parallel attention and simulated four-GPU tensor parallelism, which is not the same run. This
was found from settings alone. `bw-final.jsonl` holds the other 327 cells.

## Amendment BB (2026-12-23): set N, declared before any metric value of it is read

Cells: `cells_n.yaml` (SEAL_R5_N.md). Predictions: today's core with uniform expert use (`n-final.jsonl`) and AISimulate where it has
the model and GPU (`n-ais.jsonl`; its 4-bit Qwen3.5 entry serves both 4-bit checkpoints). The layered core does not cover these models
yet. Same rules as amendment W:
7. N1: median TPOT and throughput error of today's core over the set are within 3 points of its settings-check medians (8.1 and 7.4%).
8. N2: today's core is below AISimulate on TPOT and on throughput over shared cells, 95% interval below zero.
No result of the 330-cell opening may change these predictions: both sets are frozen before either is opened, or set N's hashes are
committed with the binary and constants that produced the 330-cell file.


**Openings of the 330 cells and of set N (2026-12-23).** W1, W2, W3, AA1, AA2, AA3 hold; five DeepSeek-V4-Pro cells (tp8 with expert parallelism on
one data-parallel rank) are refused by the layered core. Set N: N1 holds; N2 holds on TPOT and fails on throughput (10.5 against 11.9%,
[-4.1, +1.0]). Six AISimulate runs of the 330 and 112 of set N were rerun before the openings because the host had run out of memory.
## Amendment CC (2026-12-23): set A, agentic MiniMax-M3, declared before any speed value is read

**Runs.** 93 InferenceX agentic records (`cells_agentic.json`) of MiniMax-M3 with EAGLE3 speculation, aggregated serving, no KV offload, on official vLLM
builds (v0.27.1 or a nightly by commit), on H100, H200, B200, B300 and GB200. The client replays the public Weka corpus
(sha256 29b6a19e...) for 3600 s with aiperf's `inferencex-agentx-mvp` scenario. Each BLIS scenario is generated from the run's logged
launch command or engine arguments; `blis replay` runs the same corpus, scenario, concurrency and window.
**Inputs read from the records besides settings:** the forced acceptance length (a launch argument) and the ratio of generated to
expected output tokens, which is a property of the traffic, not of speed. Nothing else was read.
**Known differences.** Mono-replica frontends (Dynamo) are simulated as plain vLLM. BLIS runs the vLLM pin, not the run's commit.
The all-reduce backend variable, `use_local_argmax_reduction`, FlashInfer autotuning and the draft model's attention backend
have no BLIS setting.
**Left out, from settings alone:** 42 H200 nightly records that select vLLM's Humming kernels for linear layers (`linear_backend`), a
setting BLIS refuses.
**Split.** The 6 remaining H200 nightly records are a settings check, opened first: only a wrong setting, or a count traceable to source, may be
fixed there, never a constant. The other 87 (v0.27.1 everywhere, all H100, B200, B300 and GB200) stay sealed until their predictions'
hash is committed.
**Claims,** median |error| over the 87: C1 output throughput per GPU below 15%; C2 median interactivity (tokens/s per user) below 15%;
C3 median TTFT below 30%; C4 no GPU's median throughput error is more than twice that of H200. Each is reported as holding or failing.

**CC, settings check (6 H200 nightly records, opened 2026-12-23, `open_agentic.py ... check`).** Median |error|: output throughput per GPU
28.3%, interactivity 412%, TTFT 54.0%. The six runs share one engine configuration, which the scenario matches. Predicted time per token stays
near 4 ms from 1 to 10 sessions; measured time grows from 9 to 30 ms while the GPUs average 203-299 W of 700 W, so the missing time is not
GPU work. No wrong setting and no source-traceable count was found, so nothing was changed: the predictions of the 87 held-out records are
frozen and scored as they are. C2 and C3 are expected to fail.

**CC, opening (87 records, 2026-12-23, `FREEZE_R5_AG.json`).** Median |error|: throughput per GPU 46.7% (C1 fails), interactivity 14.5% (C2 holds),
TTFT 46.4% (C3 fails); H200 throughput 29.8% against 61.6% on B200 (C4 fails).
**Correction after the opening, no longer a sealed result.** Two inputs of the replay were not the run's. (a) The recorded client commands state
`--trajectory-start-min-ratio 0.25 --trajectory-start-max-ratio 0.75 --warmup-requests-per-lane 10 --trace-idle-gap-cap-seconds 300`; the
replay used the scenario defaults of aiperf 0.12.0 (0 to 1, synthesized primers, no per-trace cap). (b) The replay shortened every answer by
the record's actual/expected length ratio, although the scenario locks `ignore_eos`, so the server generates the recorded length. Found from
request counts and token counts, not from speeds. No constant and no engine setting changes. Reported next to the sealed numbers, never instead.
After the correction (all 93 records; held-out 87): see `results/e2e_agentic.csv` of the paper archive. Median |error| by GPU, throughput / interactivity / TTFT:
B200 3.9/11.1/48.4, B300 1.6/14.6/32.0, GB200 9.9/21.5/38.3, H100 17.6/18.3/59.4, H200 (12 runs) 90.4/294/52.2.

## Amendment DD (2026-12-24): set B, agentic MiniMax-M3.1-Flash, declared before any speed value is read

**Runs.** 23 InferenceX records (`cells_agentic_b.json`): 7 on H100, 16 on H200, official nightlies 8ca76632 and 89994346, DSpark speculation, no
offload. Client inputs as corrected in amendment CC: `agentic/inferencex-client.yaml`, no output-length ratio. Settings from the logged launch command.
**Left out, from settings alone,** of 45 records on builds whose commit is public: 19 that select vLLM's `latency_specialized` decode backend or
MiniMax-specific kernel switches, and 3 on B300 with a 4-bit index cache; BLIS has neither. A further 122 single-server records run builds whose commit is not public.
**Known differences.** BLIS has no setting for the drafter's KV data type (fp8 here) or its attention backend.
**Claims,** median |error| over the 23: D1 output throughput per GPU below 15%; D2 median interactivity below 20%. D3: H200's median interactivity
error is below 50%, that is, the unexplained gap of set A on H200 does not recur. Set A gives no reason to expect D3.

**DD, opening (23 records, 2026-12-24, `FREEZE_R5_AGB.json`).** Median |error|: throughput per GPU 5.1% (D1 holds), interactivity 26.8% (D2 fails),
H200 interactivity 25.7% (D3 holds: the H200 gap of set A does not recur); TTFT 64.6% low, end-to-end latency 6.5%.
**After the opening.** (a) TTFT. `host_admission_per_token` was an assumed 0.35 us/token for tokenizers without their own entry, and 1.28 (a desktop
timing) for MiniMax-M3's. The median prompt here is about 300,000 tokens. `tokenizer_rate.py` times the three models' own
tokenizers on one core of an Intel Xeon at 2.1 GHz: 2.4 to 3.0 us/token at 90,000 to 290,000 tokens. With 2.8 in both entries, nothing else changed and nothing fitted to
a serving time, the replays' median TTFT moves to within about 15% of the measured one (`agentic_tokenizer.txt`). (b) Time per output token stays 25-40% too high; a decode step without drafts is already
priced as long as the measured step with drafts. Cause not found. It offset the missing TTFT in (a), so the 6.5% of end-to-end latency was partly luck.

## Amendment EE (2026-12-24): set C, agentic SGLang on Blackwell, declared before any speed value is read

**Runs.** 67 InferenceX records of Qwen3.5-397B-A17B (`cells_agentic_c.json`): B200 fp8 on SGLang v0.5.21 and v0.5.22 (40), B200 fp4 on v0.5.19 (20), B300 fp4 on
nightly 7224fce1 (7). 47 distinct setups, because BLIS runs one SGLang version. Corpus `semianalysis_cc_traces_weka_062126_256k`, sha256 e39cd2ff..., client inputs of amendment CC.
**Left out, from settings alone,** of 217 records: 136 that do not state the client command or the forced acceptance length; 8 of GLM-5.2 with decode context
parallelism; 6 with a FlashInfer linear-attention prefill, a per-path state cap or a replayed recurrent state for drafts. BLIS has none of these.
**Settings BLIS does not have, left at its default:** `enable_symm_mem`, `fp4_gemm_runner_backend`, `cuda_graph_bs_decode`, `flashinfer_allreduce_fusion_backend`.
**Two variants, same runs:** `pc` with the registry as it is, `pct` with the measured 2.8 us/token of DD (a).
**Claims,** median |error| over the 67, for `pct`: E1 output throughput per GPU below 15%; E2 median interactivity below 20%; E3 median TTFT below 30%;
E4 `pct` has a lower median TTFT error than `pc`. Nothing about SGLang's agentic runs has been compared with BLIS before, and SGLang prefill of this model
was about 2x too fast on H100 and H200, so E3 is a real risk.

**After opening set C (sealed result, reported as it stands).** 67 runs, `pct`: throughput 4.7% (E1 holds), interactivity 14.1% (E2 holds), TTFT 49.0% and late
(E3 fails), and `pc` is better at 17.6% (E4 fails). Source gives the reason: SGLang v0.5.22 added `entrypoints/openai/parallel_prompt_encode.py` (absent in v0.5.21, 404
at that tag), which cuts a long prompt at message boundaries and encodes the pieces on all cores. The same 20 B200 setups were run on v0.5.21 and on v0.5.22, and measured
median TTFT drops by 141 ms (103 to 253) between them. So a one-thread price is right only before v0.5.22. By version, `pc` against `pct`: v0.5.22 5.9% against 86.6%; v0.5.21
26.3% (early) against 29.8% (late); v0.5.19 16.7% against 51.7%. On v0.5.21 the gap is half of our one-thread price, so the B200 hosts' cores encode about twice as fast as the 2.1 GHz core we timed.

## Amendment FF (2026-12-24): set D, agentic SGLang on six GPUs, declared before any speed value is read

**Runs.** 110 InferenceX records of GLM-5.3-Flash (`cells_agentic_d.json`), 7 to 23 December: H100, H200, B200, B300, GB200 NVL72, GB300, fp8 and nvfp4, SGLang v0.5.22 to v1.0.1 and
nightlies, 1 to 48 sessions. 55 distinct setups. Client inputs of amendment CC. **Left out from settings alone:** 16 B300 records with a cap on recurrent states per path and
a replayed recurrent state for drafts, neither of which BLIS has.
**New code, from source alone:** the lowering of `Glm5NextForConditionalGeneration` (Kimi delta attention, pooled sparse MLA, hyper-connections) for SGLang; no speed of this model has been
read for any engine. No constant is new or refitted.
Also from source: under `extra_buffer_lazy` a checkpoint that needs a slot first drops the request's lock on the state it copied (components/mamba.py:850-868); BLIS refused this case,
and 24 of the 55 replays reached it. They were run after the fix; the other 31 never reach that line, so the fix cannot change them.
**Tokenizer.** Every image is v0.5.22 or later, so prompts are encoded in parallel: the registry's price (0.35 us/token) stands, the one-thread price does not apply.
**Settings BLIS does not have, left at its default:** as in EE.
**Claims,** median |error| over the 110: F1 throughput per GPU below 15%; F2 median interactivity below 20%; F3 median TTFT below 30%; F4 throughput below 20% on each of the six GPUs.
31 setups were run more than once (dates and images differ); the spread among repeats is reported beside the errors as the noise floor.

## Amendment GG (2026-12-24): predictions registered for runs that do not exist yet

InferenceX repeats its agentic recipes every one to three weeks. The frozen files predict **every public record dated 2026-12-25 or later** whose launch settings, session count, corpus and forced
acceptance length equal those of a setup already replayed: GLM-5.3-Flash on SGLang (`pd.jsonl`, 55 setups, six GPUs), Qwen3.5-397B-A17B on SGLang v0.5.22 or later (`pc.jsonl`, 47 setups)
and MiniMax-M3.1-Flash on vLLM (`pbt.jsonl` and `pbt23.jsonl`, 23 setups, measured tokenizer price). A new release of the engine is not a new setup; it is what the test is about. A record with a changed setting is scored
only after a replay with that setting, listed apart.
**Claims,** if at least 20 such records appear by 2027-01-08: G1 median |error| of throughput per GPU below 10%; G2 of median interactivity below 25%; G3 of median TTFT below 30%.
With fewer than 20 records the errors are listed and no claim is judged. Scored once, on 2027-01-08 or when the paper freezes, whichever is first.

### Result of set D (opened once, 2026-12-24, frozen in `FREEZE_R5_AGD.json`)

110 scored. Median |error|: throughput per GPU 4.7%, interactivity 13.8%, TTFT 45.2%, end-to-end latency 10.8%. By GPU, throughput: H100 7.2, H200 10.6, B200 4.1, B300 12.4, GB200 4.0, GB300 3.8%.
F1 **holds**, F2 **holds**, F3 **fails**, F4 **holds**. Repeats of one setup differ by a median of 0.4% (throughput), 1.9% (interactivity) and 3.3% (TTFT).
**After opening:** measured minus predicted TTFT is nearly one constant per type of server: -71 ms on B200, +55 GB200, +81 H100, +208 B300, +230 H200, +270 GB300. Launch settings
differ only in GPU count and precision. Taking the constant from the other setups on the same type of server leaves a TTFT error of 10.9%. The constant is not derived from anything; nothing in BLIS changes.

## Amendment HH (2026-12-24): changes made after every sealed set was opened

Nothing here is a blind result. Every number below is labelled "after opening" wherever it is reported.
**Causes read from source (SGLang):** tokenizer passes per release; the client's idle-cap timers; host issue of prefills that run outside a captured graph, cost max(host, GPU); recurrent-state
checkpoints at every chunk before v1.0.0; no bigram keys in a tree with recurrent state; the multi-head form of a dense MLA prefill (`fit_mla_multihead_prefill.py`, `fit_eager_issue.py`).
**Busiest GPU:** a step under expert parallelism ends with its busiest rank, for every engine (`substrate/kernel/step.go`).
**Source-derived core:** (1) MiniMax-M2.5's NVFP4 checkpoint lowers on vLLM; its experts' form is fitted on B200 kernel rows (`theta/family_bw/fit/trt_nvfp4.py`). (2) A TRT-LLM prefill's clocks per score
split into the exponential unit's and the rest, from B200 and B300 rows together; the exponential unit comes out at 15.6 per clock and SM and twice that on compute capability 10.3
(`ultra_fit.py`). B300 kernel rows are therefore no longer held out for this kernel; GB200 and GB300 are. (3) `t_admit`, the fixed host time before a request is scheduled: 9.05 ms on B200, from 8 gpt-oss-120b
records; B300's is B200's times 0.35, a ratio measured on SGLang (`admission.py`). It replaces, for this core, a 16 ms constant fitted against the other core's prefill price.
**Expert use:** MiniMax-M2.5's spread is 0.47, computed from its weights over 62 layers on the benchmark's own continuations; no speed was read to choose it. It replaces a preliminary 0.6.
**A correction to the analysis scripts:** the B300 has 148 SMs, as the catalog says; `att.py`, `trt.py` and `family.py` used 160 (and `family.py` 160 for GB300, which has 152). BLIS itself used the catalog's counts.
**Known failing check:** `TestFittedEntriesWithoutKernelImplsOnlyGoDown`: the 24 MLA prefill entries state no kernel implementation because no SGLang implementation table exists. The limit was not raised.

## Amendment II (2026-12-24): opening ConfigIQ's gpt-oss-120b and Kimi-K2.5 pairs, a blind test from a second lab

**Set.** ConfigIQ revision 9a3f3cc: `openai_gpt_oss_120b__h200` and `moonshotai_kimi_k2_5__h200` (sealed in SEAL_R5.md) and `openai_gpt_oss_120b__b200` (out of that seal's scope, never
fetched or read). Measured by Red Hat with GuideLLM on vLLM, a lab, client and release range none of our fits used. The two gemma-4-26B-A4B pairs stay sealed: the open gemma-4-31B pair shows
BLIS prices that family's batched decode 50-90% too slow, which must be fixed first. DeepSeek-V4.1-Flash stays sealed.
**Order.** (1) This amendment, the constants and the code are committed. (2) The files are fetched and only their configuration columns are read, plus the client's own counts of prompt and output
tokens; `successful_requests` and `measured concurrency` are not read, because with a fixed run time they reveal throughput. (3) Every cell is predicted and the predictions' hash committed.
(4) The four measured columns are read, once.
**Like for like, fixed before (2).** One cell per summary row. Kept: one turn, no shared prefix, no speculative decoding, constant lengths (the p99 of prompt and of output tokens within 1% of
their means). Prompt and output lengths are the client's mean token counts, which include the chat template, not the nominal ones. Every recorded launch argument must translate to a BLIS
setting or be shown irrelevant; a row with one that does not is excluded and counted. Closed loop, ten requests per client. GuideLLM's run time, warm-up and ramp-up are not recorded.
Rows of one configuration at one concurrency are scored together against their median, and their spread is the noise floor.
**Versions of BLIS.** Source-derived: the layered core with `theta/r13` on H200, `theta/family_bw` on B200 and expert use 0.20 (`catalog_ix`, `catalog_bw`). Fitted: the standard core. Where the
source-derived core refuses a cell, the refusal is counted.
**Claims,** median |error| of the source-derived core on gpt-oss-120b: I1 H200: TPOT, ITL and throughput each below 10%; I2 B200: the same; I3 TTFT below 20% on H200 and on B200, at
concurrency 64 or less. Kimi-K2.5 is reported for the fitted core without a claim. No claim is made against the fitted core.

### Result of the ConfigIQ test (opened once, 2026-12-24, frozen in `FREEZE_R5_CIQ.json`)

437 rows, 283 distinct simulations per core. Median |error| of the source-derived core on gpt-oss-120b, TTFT / ITL / TPOT / throughput: H200 (241 rows) 31.3 / 33.1 / 29.9 / 51.6%; B200 (110 rows)
213.4 / 21.5 / 18.3 / 32.3%. At concurrency 64 or less TTFT is 26.9% (H200) and 195.4% (B200). I1 **fails**, I2 **fails**, I3 **fails**. The source-derived core refused 49 rows (vLLM v0.11 to v0.13,
synchronous scheduling). Fitted core: H200 119.9 / 25.0 / 19.9 / 32.2, B200 75.5 / 40.4 / 37.7 / 79.9; Kimi-K2.5 on H200 (37 rows) 92.2 / 133.0 / 7.0 / 4.6.
The errors have a sign: BLIS is too fast (ITL -33% on H200, -21% on B200), and only under load.

### After opening the ConfigIQ test: what differed (2026-12-24)

Nothing below is blind, and nothing is fitted to a ConfigIQ value. Each cause was read from a source and applies to every row it names.
1. **Experts' kernel (H200).** InferenceX sets `VLLM_MXFP4_USE_MARLIN=1`; ConfigIQ's servers run vLLM's default, triton_kernels' `matmul_ogs`. BLIS chose the right kernel, but its price held a guess (2 operations per
expanded weight). Two constants now come from public H200 kernel rows (`theta/r13/fit/triton_ogs.py`: 4.0%; H100 3.1% and skewed routing 5.5%, not fitted).
2. **Client.** GuideLLM stops at a time and counts the requests that finished. The stop time is `successful_requests / measured rps` (275, 450 or 600 s); GuideLLM 0.8.1 runs start streams over 35 s
(openshift-psap/performance-dashboard, `_render_testing_methodology`). Rows where more than 5% of requests failed (49) are left out.
3. **Sampling.** InferenceX asks for temperature 0. GuideLLM states none, so the server samples at temperature 1 (generation_config.json: `do_sample`). Expert use is therefore measured again, on GuideLLM's own prompts
(`faker.text`) continued at temperature 1. **Declared before that measurement:** the value it gives is used for every row, whatever error results; on three cells 0.5 was seen to fit best, and it is not to be chosen for that.

## Amendment KK (2026-12-24): a second ConfigIQ test, on rows no speed of which has been scored

**Set.** The gpt-oss-120b rows of the 512 x 2048 profile, H200 and B200, which amendment II left out for their variable lengths: 123 rows, built by `make_cells_r5_cih.py --normal` from settings only. One further
row (H200, v0.11.2, one GPU, 50 streams) is left out because its measured columns were printed while the client was studied. Same model, servers and releases as the opened rows; what is new is the workload.
**Client,** from the sources named above: a stop time of 275 s with a 35 s ramp-up on GuideLLM 0.8.1, 450 s otherwise, 600 s up to vLLM v0.13; finished requests only; normal lengths, 512 +- 128 and 2048 +- 512.
**Version.** The source-derived core with the triton_kernels form and, for expert use, the value measured on sampled text (above). No constant is fitted to a ConfigIQ value.
**Order.** The predictions' hash is committed; then the four measured columns, `successful_requests` and `errored_requests` are read, once. Rows where more than 5% of requests failed are dropped, as before.
**Claims,** median |error| over the rows with a prediction, H200 and B200 together: KK1 ITL, TPOT and throughput each below 10%; KK2 TTFT below 25%. Each GPU is reported apart.

### Expert use on sampled text (measured 2026-12-24, after KK's claims and before its predictions)

16 GuideLLM prompts (256 tokens of `faker.text`) continued for 192 tokens at temperature 1 by gpt-oss-20b, run through gpt-oss-120b's published weights. By the convention used so far (16 tokens, one per
request) the spread is **0.29**; on InferenceX's greedy text it was 0.20. The curve over more tokens (`routing_spread_curve.py`) shows that convention reads low: layers differ, so the spread that matches rises
with the batch, to 0.40 (sampled) and 0.25 (greedy) at 128 tokens. One spread fitted to the whole curve, 4 to 256 tokens, is **0.37** (sampled) and 0.23 (greedy), within 10% at every size.
This change of convention was made after 0.5 was seen to fit three opened cells, so KK is predicted with both: **0.37 is the version its claims are judged on**, 0.29 is reported beside it.

### KK opened (2026-12-24, once, after commit 819119cd)

123 rows: 2 dropped (more than 5% failed), 38 without a source-derived prediction (vLLM up to v0.13, synchronous scheduler), 83 scored. Median |error| TTFT/ITL/TPOT/throughput: **16.0/11.4/11.4/9.9%**
(B200 14 rows 19.9/13.9/13.8/15.1; H200 69 rows 14.9/11.2/11.3/9.3). **KK1 fails** (ITL and TPOT are above 10%; throughput is not). **KK2 holds.** With spread 0.29: 17.7/15.1/15.0/14.3. Fitted BLIS, 121 rows:
17.4/24.8/24.9/30.6. One server shape and load varies by 3.5/5.9/5.6/7.4% across releases. Signed errors: about 11% too fast at 50 streams and above; vLLM v0.20.0 is the outlier (27%).

### Expert use over a full answer (declared 2026-12-24 after KK opened, before the measurement)

KK is about 11% too fast at 50 streams and above. The expert-use measurement read only the first 192 sampled tokens of an answer; the runs sample 1,000 to 2,048 (end-of-text ignored). In the picks at hand
the spread grows along the answer: 0.25, 0.35, 0.37, 0.41 over successive 48-token windows. It is measured again over 1,024 sampled tokens of 12 answers, positions 256 to 1,280, and fitted the same way (one
spread over the curve from 4 to 256 tokens). Whatever value comes out replaces 0.37 on ConfigIQ rows; results with it are after opening, no refit.

Correction before any result: 8 sampled answers instead of 12 (the generator's memory), and, in the same pass, 8 greedy answers of 1,024 tokens to InferenceX's own prompts, whose 0.20 came from the same
short window. If the greedy value moves, InferenceX's gpt-oss-120b rows are rescored with it, after opening; the sealed numbers stand as they are.

**Result** (`routing_spread_full.py`). Sampled answers, 1,024 tokens: **0.44** (0.35 over the first 192 tokens, 0.42, then 0.45). InferenceX's greedy text: 0.18 at every position, against the 0.20 in use, so
nothing changes there. ConfigIQ's rows are rescored with 0.44, after opening.

### triton_kernels by release (declared 2026-12-24, after KK opened, before any row is rescored with it)

KK's slow releases, vLLM v0.18 to v0.21 on H200, share one source fact: `cmake/external_projects/triton_kernels.cmake` pins triton_kernels **v3.6.0** there, v3.5.1 before (v0.17) and after (v0.22 on). The public
H200 kernel rows of vLLM 0.19.0 (AISimulate, 216 balanced rows) show it: 20.6 us more per expert layer, that is per two launches, and 1.109 times the rest; median error 5.2%, 13.7% with v3.5.1's numbers. BLIS now
takes the version from the release (`vllm_build: triton-kernels-v3.6.0`); no ConfigIQ value enters the fit. The rule applies where matmul_ogs runs (Hopper, no Marlin). v0.20 and v0.21 also moved to torch 2.11, for
which there are no public kernel rows, so part of their gap is expected to stay. All rows of those releases are rescored, whatever comes out.

**Result.** KK's 12 rows of v0.18.0 and v0.19.0: 13/11% on ITL before, 2.3/4.2% now (throughput 5.3/7.3%). (This note and the rule above were committed together, after that run; the constants are the fit script's.)
v0.20.0 stays 22% too fast on ITL. Its source differs in one more way: `gpt_oss_triton_kernels_moe.py` at v0.20 and v0.21 takes triton_kernels' top-k and then always builds the routing data again
(`make_routing_data`: casts, a new bitmatrix, its column sums and sort), nine more launches per layer. vLLM's own fix (pull request 43135, v0.22) names both causes, the library and the routing rewrite. Priced from
the launch list, no constant fitted: v0.20.0 goes from 21.0/22.3/22.9/25.9 to 18.7/14.3/14.3/14.6 (10 rows). What is left grows with the batch: matmul_ogs compiled by torch 2.11's Triton, no public kernel rows.

### Synchronous scheduler: what one request costs (after KK opened)

vLLM up to v0.13 schedules in series with the step, and with the pin's per-request counts (20 + 6 framework actions, 2.95 us each) BLIS is 34% too slow there. Those counts have the wrong unit. Read at v0.13.0, one
decoded token with one cache group is **29 + 14 Python frames** (`schedule`, `allocate_slots`, `_make_cached_request_data`, `_update_states`; `update_from_output`, the block hasher, `check_stop`, properties), at
the frame price fitted long before (0.75 us), and no framework action. The error of the old counts was seen first (about 55 us per request too much), the reading came second, and the count was fixed before its
first replay. No constant is fitted.

## Amendment JJ (2026-12-24): updated predictions for agentic runs that do not exist yet

Amendment GG's predictions for the two SGLang models were made before the causes of the first-token error were read from source (amendment HH). The files `predictions_jj_d.jsonl` (GLM-5.3-Flash) and
`predictions_jj_c.jsonl` (Qwen3.5-397B-A17B) replace them for the test's claims; GG's errors are reported beside them. They cover every setup already replayed with the corrected client and host rules; setups still running are
added before 2026-12-25 00:00 UTC, and none after. MiniMax-M3.1-Flash on vLLM keeps GG's file. The tokenizer price follows the run's SGLang release: `theta/agentic/reg21` up to v0.5.21, `reg22` for v0.5.22, `reg23` after it.
**Set.** As in GG: every public InferenceX record **dated 2026-12-25 or later** whose launch settings, sessions, corpus and forced acceptance length equal those of a listed setup.
**Claims,** if at least 20 such records appear: J1 median |error| of throughput per GPU below 10%; J2 of median interactivity below 25%; J3 of median TTFT below 20%; J4 of median end-to-end latency below 20%.
With fewer than 20 records the errors are listed and no claim is judged. Scored once, on 2027-01-08 or when the paper freezes, whichever is first.

## Amendment LL (2026-12-24): gpt-oss-120b's expert use was measured with a wrong forward pass

**The error.** `routing_spread.py` (Amendment V) and its later variants wrote gpt-oss's forward pass by hand and left out two things: the factor 1.702 inside the experts' activation, and the extra attention-sink term in every
head's softmax. Every spread measured for gpt-oss-120b is wrong: 0.20 (InferenceX's text; catalog_ix, catalog_bw), 0.18, and 0.29 to 0.44 (ConfigIQ's). The loss the script printed, 6 to 12 nats, showed it and was not acted on.
It was found on 2026-12-24 by running real chat text through the script, a check planned for the paper. MiniMax-M2.5's 0.47 comes from another script whose loss is normal; it stands.

**The new measurement.** `routing_spread.py` now runs transformers' own attention, norms, router and activation; only the 4-bit weight decoding is ours. Two checks: on gpt-oss-20b it picks llama.cpp's greedy token at 98.3% of 3,072
positions; on gpt-oss-120b it reproduces the reference outputs published with transformers. Same texts and positions as before. **0.33** on InferenceX's greedy continuations (34.5 experts for 16 requests, was 29.9), **0.57** over full
sampled answers (ConfigIQ), 0.50 over their first 192 tokens, 0.25 on greedy answers to ordinary prompts.

**What it touches.** The sealed predictions that used 0.20 (H100, the 330 and 402 Blackwell cells with gpt-oss-120b) and the sealed ConfigIQ predictions stay as they were made and scored, and the paper says they used a wrong input. All
after-opening results are rescored with the new values. The value comes from the weights and a text; no speed enters it. But it was measured after the speeds were open, so nothing scored with it is blind.
**Results, no refit.** H100, 88 cells, TTFT/ITL/TPOT/throughput: 9.5/4.8/3.4/3.7 before, 8.5/2.3/2.5/2.7 now. H200 development, 62 cells: 8.8/4.4/2.7/3.1 before, 7.3/2.0/3.5/3.5 now.

### Two Blackwell prices the wrong value was hiding

B200 got worse with the right value (54 cells: 12.4/5.2/4.8/4.8 before, 11.2/10.6/8.2/7.1), always too slow. Kernel rows, not end-to-end times, then showed two errors, both fixed on public kernel rows only:
1. *cuBLAS at small batch.* The rule that splits a small matrix product along K was recorded on Hopper and was used on Blackwell. Over 10,186 bf16 shapes with at most 64 rows (AISimulate, vLLM 0.25.0) its median error is 13.4% on
   B200 and 14.0% on B300; the general rule (least predicted time) gives 10.4% on both. Capability 10 now takes the general rule. No constant.
2. *Decode attention.* The heads' work and the cache read were added; they overlap, as in every other kernel of the cost model. Refitted on the same 21,122 B200 rows with the overlap (`theta/family_bw/fit/att4.py`): B200 8.0 to 6.8%, and,
   not fitted, B300 7.8 to 6.6, GB200 10.0 to 8.7, GB300 8.9 to 7.9.

**Result.** The 54 cells: 11.3/6.9/6.1/6.4. One GPU stays 8 to 24% too slow. One known reason: the records of v0.22.0 say FlashInfer's autotuner ran at start-up, those of v0.21.0 say it was skipped, and v0.22.0 is up to 17% faster on
the same setup; no public kernel row times a tuned kernel. No constant was fitted to these cells.

**ConfigIQ's first set and TTFT.** With equal answer lengths the simulator has two states. B200, vLLM v0.31, 25 to 300 users: median TTFT 52 to 133 ms when users start evenly over the client's 35 s ramp-up, and 486 to 1,250 ms when all start
at once; varying the ramp-up from 15 to 45 s changes nothing. The five measured releases (v0.28 to v0.33) lie between the two at every load. The simulator has no timing noise that would mix the states, and none was added.

## Amendment MM (2026-12-24): Qwen3.5's expert use, declared before it is measured

**State.** Source-derived pricing of Qwen3.5-397B (4-bit, SGLang v0.5.12 and v0.5.14, B200 and B300, 76 opened setups up to 128 users) assumes uniform expert use, 10 of 512. Median errors on TTFT/ITL/TPOT/throughput are
6.9/16.8/11.1/9.0. The signed ITL error grows with the load, from about -2% at 4 users to about +37% at 64, and falls at 128. That is the shape that concentrated expert use would leave.

**What is declared.** `qw/stream.py` runs the published weights through transformers' own layers on the texts of Amendment LL; 27 of 60 layers are done and their picks have not been fitted. The spread will be fitted to the picks at the
continuation positions, over 4 to 256 tokens, as in `routing_spread_fit.py`, and applied as it comes out to every Qwen3.5 setup of these two engines and GPUs, whatever it does to the errors. No speed enters it. The speeds are
already open, so the result is labelled after opening, no refit. We expect the ITL error at 16 to 64 users to fall by at least half.

**Result.** `routing_spread_stream.py`, 60 layers, 2,560 continuation tokens: spread **0.37**. Active experts of 512 for 4 to 256 tokens: 35, 62, 103, 157, 219, 280, 332 (uniform: 39, 75, 139, 240, 367, 471, 509). The median loss of the
16 texts, which gpt-oss-20b wrote, is 0.02 to 0.74 nats per token, so the forward pass is sound. Applied as declared (`catalog_bw`), TTFT/ITL/TPOT/throughput, no refit:
| | uniform | measured |
|---|---|---|
| 4-bit, 76 setups | 6.9/16.8/11.1/9.0 | 5.1/3.8/3.3/3.5 |
| bf16, 40 setups | 7.7/11.4/6.4/6.7 | 6.5/4.3/5.7/6.1 |
| all 116 | 7.2/15.5/8.5/7.8 | 5.6/4.0/4.0/3.9 |

Signed ITL error of the 4-bit setups at 4, 8, 16, 32, 64, 128 users: -2, +6, +14, +24, +37, +29 before; -4, -0, +2, +2, +4, +4 now. **The expectation holds.**

## Amendment NN (2026-12-24): the front end's work per prompt token, declared before it is applied

**State.** At 1,024-token prompts the source-derived core's first-token time is right to a few ms. At 8,192 it is short by about the same time at every load: gpt-oss-120b on H100 4, 10 and 20 ms on 2, 4 and 8 GPUs; on B200 8, 14, 13
and 30 ms on 1, 2, 4 and 8. The time does not shrink with more GPUs, so it is not GPU work. The core still charged the registry's 0.35 us per prompt token, a guess for ordinary text and one pass.

**What the source says.** vLLM encodes the prompt text once and passes over its ids four times (`hostAdmission`). It also decodes the prompt when the first token goes out: `DecodeStream(ids=prompt_token_ids)`
(`vllm/v1/engine/detokenizer.py:183-186` at v0.22.0). The benchmark client sends decoded random ids, which cost more per token to encode than ordinary text.

**The price, no benchmark speed used.** `e2e/tokenizer_cost.py` times both passes on one core for four public tokenizers: the client's text costs 1.21, 1.56, 1.19 and 1.53 times ordinary text (median 1.37), the detokenizer 0.25, 0.19,
0.17 and 0.18 times (median 0.185). The registry's pass over ordinary text on these servers is 1.40 us per token. So `t_tok` = 1.40 x (1.37 + 0.185) = **2.18 us per token**, and `t_pyelem` stays at its prior, 0.022 us. The fixed
delay `t_admit` was the residual at 1,024 tokens, so it falls by what those prompts now pay, 950 x (2.18 + 0.088 - 0.35) us = 1.8 ms: 7,230 us on B200, 6,980 on H200 and H100, 2,530 on B300 (0.35 x B200's, as before).

**What is declared.** The values are applied as they are to every vLLM setup, whatever they do to the errors. The speeds are open, so: after opening, no refit. We expect the first-token error at 8,192 tokens to fall for gpt-oss-120b and
MiniMax-M2.5, and to rise for DeepSeek-V4-Pro, whose prefill is already priced too slow.

**Kernel form, same amendment.** The fused experts' traffic over the token rows was fixed at the bytes the source names. Left free on the same B200 kernel rows (`theta/family_bw/fit/trt4.py`) it is 2.68 for MXFP4 weights and 0.35 for
fp8, and 1.04 (kept at 1) for MXFP4 with fp8 activations. gpt-oss-120b's form falls from 7.2 to 6.4% on B200 and, not fitted, from 8.7, 7.6 and 8.4 to 6.4, 5.9 and 7.3% on B300, GB200 and GB300. No end-to-end speed enters it.

**Result.** gpt-oss-120b, B200, 8,192-token prompts, first-token error on 1, 2, 4 and 8 GPUs: 8.0, 16.6, 17.9 and 45.3% before; 3.5, 3.2, 1.8 and 29.0% now (13 setups). MiniMax-M2.5 on 2 GPUs 20.7 to 16.7, on 4 7.9 to 6.0. DeepSeek-V4-Pro
rises on 4 GPUs from 6.6 to 11.1, as expected.

## Amendment OO (2026-12-24): two numbers no kernel table can give, a small refit declared before it is fitted

**State.** vLLM v0.22 and later on Blackwell, gpt-oss-120b: decode steps are 6 to 20% too slow on 1 to 4 GPUs, and MiniMax-M2.5 5 to 9% too fast on 4 and 8. Two things in the source have no public timing. (1) FlashInfer's autotuner
runs at start-up on rank 0 from v0.22.0 and its choice is broadcast; every public kernel row times the untuned kernel. (2) In a fused all-reduce each GPU waits for the slowest; the public rows time GPUs that arrive together.

**What is fitted.** On capability 10, vLLM v0.22 and later: `tuned`, a factor on the experts' clocks per step for MXFP4 weights with bf16 activations, and `wait`, extra link round trips per fused all-reduce. Both are fitted together, by
least squares on the log error of ITL and TPOT, on the gpt-oss-120b B200 v0.22.0 setups at 4 and 8 users with 1, 2 and 4 GPUs (12 setups). **What is checked.** Every other setup of v0.22 and later on B200 and B300: other loads,
8 GPUs, MiniMax-M2.5 in fp8 and 4-bit, DeepSeek-V4-Pro. The two numbers are kept only if the median ITL error over the checked setups falls. The result carries the label "small refit".

**Result.** `tuned` came out at zero: the closer the factor to 0, the smaller the error on the 12 setups (ITL/TPOT rms 10.8% at 1, 5.0% at 0.5, 3.6% at 0.3, 2.7% at 0.1 and at 0.01). At zero nothing is left but the tensor pipe's datasheet rate
and the cost per work tile, so it is a rule, not a number: a tuned configuration runs at the chip's rated limit. With it `wait` is **0.64** round trips (parabola through 0, 0.5 and 1), about 1 us per fused all-reduce. On the 79 checked
setups the median error on ITL/TPOT/throughput falls from 4.5/4.7/4.8 at `wait` 0 to 4.0/4.0/3.9 at 0.5 and 3.7/3.4/3.1 at 1, so it is kept, at the fitted 0.64. v0.21.0 runs an older FlashInfer (0.6.8.post1, v0.22.0 has 0.6.11.post2);
its setups on 2 to 8 GPUs agree with the untuned rate and not with the limit, so the build `flashinfer-0.6.8` keeps the rate. That choice was made on the v0.21.0 speeds.

**The same number on Hopper, declared before it is fitted.** `wait` on compute capability 9: parabola through 0, 0.5 and 1 round trips on the log errors of ITL and TPOT, on the H200 gpt-oss-120b v0.22.0 setups at 4 and 8 users with more
than one GPU. Checked on the other H200 setups and on all of H100, which is not fitted. Kept only if the median ITL error over the checked setups falls.

**Result on Hopper: no wait.** The parabola's minimum is at -0.48, below zero, so `wait` stays 0 on compute capability 9. The six H200 setups are already at 0.7% on ITL and 0.6% on TPOT.

**`t_admit`, refitted by its own rule.** The fixed delay is the median, over the family's gpt-oss-120b setups with 1,024-token prompts at 4 and 8 users, of measured TTFT less the prediction without it. Kernel prices have changed since it was
fitted, so the rule is run again: 13.5 ms on H200 (14 records, was 8.8), 9.6 ms on B200 (16 records, was 9.05). H100 takes H200's and B300 0.35 of B200's, 3.35 ms, as before; neither is fitted. H100's own median would be 10.2 ms.

## Amendment PP (2026-12-24): expert use of Kimi-K2.5, DeepSeek-R1, GLM-5, GLM-5.3-Flash and MiniMax-M3, declared before it is measured

**State.** The source-derived core now runs all 153 opened Kimi-K2.5 setups on vLLM (4-bit integer and NVFP4, B200 and B300). It assumes uniform expert use, 8 of 384. Median errors on TTFT/ITL/TPOT/throughput are 8.4/10.8/8.9/8.4, and the signed ITL error
grows with the load, from about -3% at 4 users to about +30% at 64 on four B300s: the shape that Amendment MM found for Qwen3.5. The other four models have not been run on this core with these engines.

**What is declared.** `routing_spread_stream.py`, unchanged in method, on each model's published weights (the 4-bit release where there is one), on the same 16 texts; the spread that `routing_spread_stream_fit.py` gives over 4 to 256 tokens is applied as it comes out to
every setup of the model, whatever it does to the errors. A model whose layers transformers does not carry, or whose weights cannot be streamed here, keeps uniform use and is listed as such. No speed enters. The speeds of these setups are already open, so results are
labelled after opening, no refit; on unopened setups the same numbers count as fixed beforehand. Expectation for Kimi-K2.5: the ITL error at 16 to 64 users falls by at least half.

## Amendment QQ (2026-12-24): a faster measurement of expert use, declared before any run of it

**Cost today.** Nearly all of it is downloading expert weights, because over 16 texts every expert is picked by some token.

**Rule (short track).** In each layer the router runs first on the current hidden state and its picks are recorded. The experts are sorted by the total router weight they receive over all positions, and the smallest set that holds 90% of that weight is fetched. A token's skipped experts are left out and its remaining router weights are scaled up to their old total; a token with no fetched expert gets zero from the experts. The next layer sees the approximate hidden state. Texts, positions and the fit are those of amendment PP.

**Validation.** The full track (amendment PP) and the short track run side by side on GLM-5 and MiniMax-M3, on the same downloads, and neither touches the other. Values the simulator uses come from the full track only.

**Pass, on both models.** (1) The mean number of distinct experts at 32 tokens is within 3% of the full track's. (2) At most 65% of the expert bytes are fetched. A second share, 95%, is tried only if the first fails, and then counts as after opening. The result is reported whatever it is. Known negatives, from the Qwen3.5 picks: the first 10 or 20 layers alone give 17% too many experts at 32 tokens, and fewer texts bias the fit low.

## After opening: DeepSeek-R1 and GLM-5 on SGLang, Blackwell (2026-12-24)

These setups were opened under amendments W and N. Everything here is after opening; no constant was fitted to an end-to-end
result.

- New on the source-derived path: latent attention (TRT-LLM, FlashAttention 4), sparse latent attention, the NVFP4, INT4 and
  block-FP8 linears. Their constants are fitted on public kernel timings of one Blackwell GPU and checked on the others
  (`theta/family_bw/fit/`).
- Specification correction. InferenceX's records leave out which kernel runs the block-FP8 linears. Its scripts state it, by
  environment variable or by flag, and differ by GPU: FlashInfer's TRT-LLM kernel (DeepSeek-R1; GLM-5 on B300) and SGLang's
  CUTLASS kernel (GLM-5 on B200). `cells_resolved.yaml` now states it for 60 setups, with the script at the commit in force on
  the day of the run. The vLLM setups were compared with their scripts the same way: 561 setups, no setting missing from them
  beyond the variables that select the kernels BLIS already resolves to.
- Median error (first token, inter-token, per-token, throughput) before and after that correction:
  DeepSeek-R1 FP8, 32 setups: 20.5/7.9/7.2/8.1 to 5.4/6.7/6.8/6.7%.
  GLM-5 FP8 on B200, 14 setups: 8.4/15.8/13.8/19.7 to 5.7/6.7/6.0/6.1%.
  GLM-5 FP8 on B300, 14 setups: 11.2/8.8/8.2/9.5 to 16.5/5.3/4.8/4.6%.

## After opening: MiniMax-M3 on vLLM, Blackwell (2026-12-24)

- New on the source-derived path: block-sparse attention (index scores, top-k, attention over the chosen blocks) in two forms, for
  vLLM up to v0.24.0 and for later releases, and the MXFP8 linear on CuTe DSL. Their constants are fitted on public kernel timings
  of B200 and checked on B300, GB200 and GB300 (`theta/family_bw/fit/msa.py`, `mxfp8_linear.py`). None is fitted to an end-to-end
  result, and experts are taken as used evenly.
- Specification correction: 32 setups of the nightly 4080263 set `--attention_config.indexer_kv_dtype fp8` in InferenceX's script
  (commit 7a428f81), which the records leave out.
- 62 trial setups, median error (first token, inter-token, per-token, throughput): 9.2/6.1/6.8/7.9%.
- Known gap: the nightly 93d8f834 is 11 to 14% too fast at one user, about 1 ms a step at every tensor-parallel size. Its script
  sets `VLLM_FLASHINFER_ALLREDUCE_BACKEND=trtllm` and later scripts do not. No public timing separates the two all-reduce backends,
  so nothing was changed for it.

## After opening: Qwen3.5 in block FP8 and in the second NVFP4 checkpoint on SGLang, Blackwell (2026-12-24)

- New on the source-derived path: SGLang's block-FP8 linears and experts of Qwen3.5. No constant is added or refitted.
- The expert use measured on the bf16 checkpoint (0.37, amendment MM) is taken for the same model's other checkpoints.
- FP8, 46 setups on B200 and B300, median error (first token, inter-token, per-token, throughput): 10.5/4.4/8.6/10.0%.
  Second NVFP4 checkpoint, 19 setups on v0.5.14: 11.0/8.5/5.8/5.1%. Seven setups on v0.5.19 are refused (prefill graphs).
- Known gap: the FP8 prefill is priced too fast (first token about 9% low). The cause is not found.

## After opening: expert use of DeepSeek-R1, and speculative decoding on the source-derived path (2026-12-24)

- Amendment PP on DeepSeek-R1 gives a spread of 0.943, close to even use. It is applied to the four DeepSeek-R1-0528 checkpoints
  and to nothing else. Median error (first token, inter-token, per-token, throughput), even use then measured use:
  FP8, 32 setups on B200 and B300: 5.4/6.7/6.8/6.7 to 5.0/4.3/3.7/4.4%.
  4-bit on B200, 35 setups: 9.7/4.7/4.3/4.6 to 10.7/2.7/3.4/4.1%. 4-bit on B300, 29 setups: 7.8/5.0/4.6/4.4 to 8.7/3.1/2.7/2.7%.
- New on the source-derived path: Qwen3.5's own drafter layer on SGLang with the commit of the verified recurrent state, and the
  EAGLE-3 drafter of MiniMax-M3 on vLLM with the target's projection of its auxiliary states. A verify's rows run on TRT-LLM's
  generation kernels, as the engine sends them. SGLang's piecewise prefill graphs of Qwen3.5 are lowered. No constant is fitted.
- Acceptance rates are the ones the records state, as for the fitted core.
- An operator now prices verifies stated by totals as the same requests listed, in every attention form (tests in `op/forward`).

## After opening: Qwen3.5 and DeepSeek-R1 on Hopper with SGLang (2026-12-24)

- New on the source-derived path: SGLang's Triton experts over block-FP8 weights on compute capability 9 (its tuned configurations,
  its always-aligned launch sequence, and experts split over the ranks), and FlashInfer's attention there. No constant is added or
  refitted, to a kernel timing or to an end-to-end result.
- Two stand-ins, stated: the compiled facts of the experts' kernel come from vLLM's build of the kernel both engines descend from;
  FlashInfer's attention is priced as FlashAttention 3's (over an fp8 cache, with half the cache bytes). For latent attention, the
  1,028 shapes that AISimulate times for both on H200 (commit 8ae6b658, sglang 0.5.10) differ by 3% in the median.
- Specification correction: SGLang to v0.5.15 captures a latent-attention prefill only up to 2,048 tokens
  (server_args.py:1514-1521@v0.5.12); the pin's default follows the chunk. Above it the prefill runs multi-head attention.
- Median error (first token, inter-token, per-token, throughput): Qwen3.5 FP8 on H100 and H200, 64 setups,
  12.0/5.4/6.9/6.5%. DeepSeek-R1 FP8 on H200, 10 setups,
  17.1/10.1/10.3/8.7%, all too slow.

## After opening: expert use of Kimi-K2.5 and MiniMax-M3, older vLLM releases, and launch flags (2026-12-24)

- Amendment PP gives a spread of 0.51 for Kimi-K2.5 (16 tokens touch 83.6 of 384 experts, 109.8 under even use) and 0.46 for
  MiniMax-M3. Median error (first token, inter-token, per-token, throughput), even use then measured use:
  Kimi-K2.5 on vLLM, B200 and B300, 153 setups: 8.4/10.8/8.9/8.4 to 9.0/6.9/6.4/7.6%.
  MiniMax-M3 on vLLM, B200 and B300: 9.9/7.6/7.0/7.4 (160 setups) to 9.5/5.9/5.6/7.0% (165).
- Specification corrections, from the engines' source and the servers' own start-up logs: vLLM up to v0.16.0 does not fuse the
  all-reduce with the normalization; the MiniMax-M2 query-key normalization is fused only behind a launch flag; v0.17.0 runs
  MiniMax-M2.5's 8-bit experts in Triton on Blackwell; DeepSeek-V4-Pro's run on Marlin on Hopper up to v0.25. The cells now carry
  launch flags that `make_cells_bw.py` used to drop (the recurrent state's type and backend, among others).
- Known gaps: the nightly 93d8f834 (above) and Kimi-K2.5's INT4 checkpoint on v0.21 and v0.22, 10 to 17% too fast. The all-reduce
  backends of FlashInfer (`trtllm`, `mnnvl`) share one price.

## Amendment RR (2026-12-24): a blind test on set P, declared before any of its speeds is read

Set P is SEAL_R5_P.md: 2,107 setups, 16 of which repeat an opened setup and are left out of every claim. Tripod is the source-derived path (`pricing: {core: layered}`) at the commit that carries
FREEZE_R5_P.json, for every setup, with no fallback to the fitted coefficients. BLIS is the fitted path on the same setups.
AISimulate (commit 8ae6b658) runs on a third of the setups without speculation, at most 512 users, drawn by the SHA-256 of the setup's
name (`cells_p_ais.yaml`, 510 setups), because it takes 6 s a setup.

Median absolute relative error over the setups Tripod runs. Claims:
1. All setups: inter-token, per-token and throughput below 8% each, first token below 13%.
2. Below fitted BLIS on all four, with the 95% interval of the difference excluding zero (bootstrap over server setups).
3. Below AISimulate on per-token and throughput on the setups both answer, same interval.
4. Per-token and throughput below 10% on each of H100, H200, B200 and B300.
5. Per-token and throughput below 10% on each of vLLM and SGLang.
6. With speculative decoding: per-token and throughput below 12%.
7. Fewer than 2% of the setups refused.

Expected errors (first token/inter-token/per-token/throughput, %), from opened runs of the same model, engine and GPU family:

| Group | Expected | Weakness known beforehand |
|---|---|---|
| gpt-oss-120b, vLLM, Hopper | 9/3/3/3 | releases before v0.18 never scored on this path |
| gpt-oss-120b, vLLM, Blackwell | 10/6/5/5 | kernels before start-up tuning; v0.15.1 never scored |
| MiniMax-M2.5, vLLM, Hopper | 10/6/5/5 | |
| MiniMax-M2.5, 8-bit, vLLM, Blackwell | 9/7/6/7 | v0.17.0's Triton experts have no public timing on Blackwell |
| MiniMax-M2.5, 4-bit, vLLM, Blackwell | 5/4/4/4 | |
| MiniMax-M3, vLLM, Blackwell | 10/7/7/8 | nightly 93d8f834 is 10 to 15% too fast at low load |
| Kimi-K2.5, vLLM | 10/9/8/9 | INT4 on v0.20 to v0.22; H200 never scored on this path |
| DeepSeek-V4-Pro, vLLM | 12/9/9/10 | |
| Qwen3.5-397B, SGLang, Blackwell | 9/4/4/4 | v0.5.9 to v0.5.11 never scored |
| Qwen3.5-397B, SGLang, Hopper | 12/6/7/7 | |
| DeepSeek-R1, SGLang, Blackwell | 9/4/4/4 | |
| DeepSeek-R1, SGLang, Hopper | 17/10/10/9 | too slow on the 10 opened setups |
| GLM-5, SGLang, Blackwell | 11/9/8/7 | expert use not measured, taken as even |

Before the freeze (2026-12-24, no speed of set P read), tracing an opened agentic run request by request led to an error in the SGLang port that made
speculative runs at low load ten times too slow. SGLang captures its decode graphs by batch size, in requests, and the kernel compared the largest size with the pass's
tokens, four per verifying request. The kernel now compares requests (`Kernel.pastCapture`), for both paths; all 403 speculative SGLang setups were run again on both. The same rule
prices the opposite case, which only agentic runs reach: a decode of more requests than `cuda_graph_max_bs` runs with no graph, its kernels issued one by one at
the price measured for text models (`host_issue_eager_decode_per_kernel`). The GB200 gets the B200 constants (`gb200-family.yaml`), for the agentic runs of
MiniMax-M3; set P has no GB200 setup. Refused at the freeze: 18 setups (17 on five servers whose expert dispatch across data-parallel ranks is not lowered, and
one speculative Qwen3.5 run on SGLang v0.5.9).

## Amendment SS (2026-12-24): set P opened once; what held, and the corrections made afterwards

Set P was opened once, at 21:49Z, after the commit that carries FREEZE_R5_P.json was pushed. 2,091 setups count, 18 refused. Median absolute errors
(first token/inter-token/per-token/throughput, %): Tripod 12.4/11.3/9.2/9.6, fitted BLIS 14.1/15.1/10.5/10.1. Interval of the difference: [-3.3, -0.2],
[-6.2, -1.7], [-2.7, 0.2], [-2.3, 1.0]. On the 478 setups AISimulate also answers: Tripod 13.2/-/9.3/9.8, AISimulate 30.4/-/9.3/9.7 (its inter-token
latency ignores the stream interval and is not compared).

| Claim | Outcome |
|---|---|
| 1. below 8% on inter-token, per-token, throughput; first token below 13% | failed, but for the first token |
| 2. below BLIS on all four, intervals excluding zero | failed on per-token and throughput |
| 3. below AISimulate on per-token and throughput | failed (a tie) |
| 4. per-token and throughput below 10% on each GPU | failed on B200 (11.2, 11.8) |
| 5. the same on each engine | failed for SGLang (10.1, 11.1) |
| 6. below 12% with speculative decoding | held (10.3, 10.3) |
| 7. fewer than 2% refused | held (0.9%) |

**Corrections after opening.** Each is a fact of the engine's source, the client or the servers' logs. No constant was fitted, to a kernel timing or to a run.

1. SGLang streams only when a request's token count is an exact multiple of the interval (`StreamExact`); speculative runs step over some.
2. `prompt_token_scale` states that the server counted about five times the client's tokens for DeepSeek-R1 on v0.5.10 and v0.5.11.
3. GLM-5's expert use, 0.68, measured from its weights on a CPU (amendment PP's rule); the frozen predictions had assumed even use.
4. TRT-LLM experts of vLLM up to v0.20 (MiniMax-M2), v0.21 (DeepSeek-V4) and in MiniMax-M3 are the modular class: a separate top-k launch, a pack of its result, and
   for 8-bit block formats a copy of the output. Priced by motifs that existed, with their frozen constants. MiniMax-M3 became 2 to 3 points worse by it; the
   server logs name the modular class, so it stays.
5. FlashInfer's start-up tuning runs in every vLLM release whose log was read (v0.15.1, v0.20.2, v0.22.0) but v0.21.0, which logs that it is disabled.
   The slower experts formerly put down to FlashInfer v0.6.8 were untuned ones.
6. Kimi-K2.5's 4-bit integer experts: Marlin up to v0.15 and from v0.23, FlashInfer between. All-reduces up to v0.16 are unfused. MiniMax-M2 before v0.17 on Hopper without
   expert parallelism runs FlashInfer's CUTLASS experts.

**Result, after opening, no refit.** Set P 11.1/7.8/7.7/7.7; fitted BLIS with corrections 1 and 2 13.9/11.9/10.1/9.8, all four intervals excluding zero. All 3,242
public single-server setups the core prices, set P and those opened before: 10.3/6.6/6.7/6.9.

**Known and unexplained.** Qwen3.5 8-bit on SGLang v0.5.9 to v0.5.12 on H200 and v0.5.9 on B200, 15 to 33% too fast (BLIS too); DeepSeek-V4-Pro on v0.20 and v0.21, 8 to 17% too
fast; MiniMax-M2.5 on Hopper, about 6 to 9% too fast. Correction 5 makes the ConfigIQ runs of gpt-oss-120b on B200 about 15% too fast where untuned prices were within 5%: that source
publishes no server log, so nothing was changed for it.

## Amendment TT (2026-12-25): the fp32 router gate, a server setting the records omit, and a refit that was tried and not kept

After opening. Items 1 and 8 are fitted to kernel timings, and items 9 and 13 to opened runs outside set P (small refits); item 15 lists every fit.

1. **The gate's kernel.** MiniMax-M2.5, and MiniMax-M3 above 32 tokens, run the router gate as torch's `F.linear` over fp32 weights in the releases that
   InferenceX served. cuBLAS's fp32 GEMM takes a time that is flat up to about 64 tokens, which the form did not charge. One number (`trtform.SGEMMCall`, SM clocks per
   call) is fitted on 60 public H200 timings of six router shapes (vllm-project/vllm issue 63650): median error 5.4%, 51% without it. The same number predicts that
   issue's ten H100 timings at 4.7%. It is a kernel price fitted on kernel timings, on Hopper only; Blackwell takes it unchanged.
2. **The setting.** From 2026-04-21 InferenceX's server scripts export `VLLM_FLOAT32_MATMUL_PRECISION=high` for these models, which lets torch round fp32 products to TF32,
   another kernel. The published records do not carry exported variables. The cells now take them from the script each run used, at its commit. It is a
   specification correction. Runs of one release a week apart, without and with the variable, differ in the direction and by the amount the two prices do.
3. **Expert use under expert parallelism.** Marlin's MXFP4 experts lost the model's `routing_spread` when spread over ranks; they now keep it (a coding error).
4. **Tried and not kept.** TRT-LLM's fp8 and nvfp4 experts were refitted on B200 kernel rows with a step for each tile size (`theta/family_bw/fit/trt_tile.py`). On
   kernel rows the median error falls from 13.0 to 10.8% (fp8) and from 17.4 to 8.3% (nvfp4), and as much on the three Blackwell chips not fitted. End to end, on
   a first 230 Blackwell setups, the errors rose: some time a server spends under load is missing elsewhere, and the old prices hid part of it. The frozen
   constants stay, so the results remain "no refit". The compensation is disclosed.

5. **DeepSeek-V4-Pro's expert use.** Measured on a CPU by the rule of amendment MM, from the published weights, on the same 16 texts (prompt 256, last 320 tokens,
   checkpoint revision b5968e91), over all 61 layers: 0.327 (score-routed layers alone 0.315). One value fits this model less well than the others: 236 distinct experts
   at 256 tokens against 221 fitted. The early-stopping rule was never met, so every layer was run. The value is applied as it came out, before any
   run was priced with it; `deepseek-v4-pro-0813` is another checkpoint and keeps none.
6. **The masked verify of older SGLang releases.** Qwen3.5's speculative verify passes its whole attention mask to FlashInfer. FlashAttention 3 takes no such mask, so on Hopper
   FlashInfer up to 0.6.15 (SGLang up to v0.5.17) runs a FlashAttention 2 kernel that converts the fp8 cache in registers and reads the mask one byte a score. No public
   timing exists. An iteration's clocks and dependent loads are counted in the kernel compiled for sm_90a (`motifs.MaskedVerify`); no constant is fitted. TPOT error of the
   speculative 8-bit Qwen3.5 runs on H200, before and after: v0.5.9 -23/-21, v0.5.10 -31/-28, v0.5.11 -28/-22, v0.5.12 -24/-20, v0.5.14 -13/-11 (percent, median). The rest is unexplained.
7. **SGLang's prefill delayer** follows the pin's rule in every release. Three DeepSeek-R1 runs at 256 users move; that v0.5.12 to v0.5.19 use the pin's rule is an assumption.
8. **Two FP8 expert kernels, not one.** Written before any end-to-end run was priced with it. FlashInfer has one TRT-LLM experts kernel for fp8 weights with a scale per block
   (`trtllm_fp8_block_scale_moe`: the layout of every fp8 checkpoint lowered here) and one for a scale per tensor (`trtllm_fp8_per_tensor_scale_moe`), up to three times faster. The
   fit pooled the rows of both (their labels are `vllm_fp8moe_...` and `vllm_modeloptfp8moe_...`), and the "known gap" of amendment AA took the two groups for a choice hidden in a binary. The
   block kernel is refitted on its own 1,269 B200 kernel rows: a step's clocks are proportional to the tile's rows, so three numbers replace five (`theta/family_bw/fit/trt_row.py`).
   Median kernel error 15.2 -> 7.5% on B200 and, not fitted, 7.7, 8.1 and 8.2% on B300, GB200 and GB300, and 8.1 to 8.6% on SGLang's 5,076 rows of the same kernel. No end-to-end speed enters. The change is
   kept whatever it does to the runs, since the old number described the wrong kernel. It supersedes item 4 for fp8; nvfp4 keeps the frozen numbers.
9. **SGLang's host time was BLIS's.** Under the layered core, SGLang's fixed admission time (40 ms; 69.5 ms for Qwen3.5) and its time to issue one kernel outside a captured
   graph still came from the standard core's registry entries, fitted against that core's kernel prices. The layered core now reads its own. Admission is `t_admit`, the value
   of vLLM's runs on the same server type. The rest is refitted by the same rule on the same 117 light setups (v0.5.12 to v0.5.16, at most 4 users, median TTFT): `t_issue`, 101.9 us
   a kernel on B200 for every model; `t_eager_multimodal`, one wait of 107 ms before an uncaptured prefill of a multimodal model; and a processor speed for each other
   server type (B300 0.511, H200 1.114, H100 1.186). Five numbers replace seven. An uncaptured step now lasts as long as the longer of the host's issue and the GPU's work;
   before, it could fall short of the issue. TTFT error: 4.4% on the 117, 6.5% on 236 other light setups that took no part. This is a small refit, on development runs, after opening.
   `t_admit` on B300 follows the new speed ratio (3.35 to 4.90 ms). GB300 takes B300's prices times 1.06, by two agentic runs.
   Two choices were made by looking at these runs. (a) A first form (commit 02f25f74) charged a multimodal model twice the issue time a kernel and no wait: 7.4% and 8.4%. It was
   replaced because its error grew with the prompt. (b) The wait holds the scheduler, so running requests stall. The other reading, a delay that only the new request sees, was tried on
   82 Qwen3.5 setups at 16 users or more: TTFT/ITL/TPOT/throughput errors 10.5/12.5/11.2/13.1% against 8.6/7.4/6.3/7.7% when held. BLIS's constants gave 8.2/6.9/5.9/7.1% there, so
   the change helps light load and not these. No line of SGLang's source that explains the wait was found. It is an empirical term, and is absent from v0.5.19 on, whose prefill is captured.
10. **A count changed without being declared.** Commit f25c6be9 (2026-12-25 00:10Z) cut the dependent waits of one sinkhorn round of the hyper-connection kernel from 4 to 1, and its message
   did not say so. It lowers a DeepSeek-V4-Pro step under vLLM by about 0.5 ms, and it was made after those runs were opened. Re-read from the source for this entry: a round stays inside one warp and
   has no block-wide barrier, only two reductions of four values by warp shuffles and two divisions, some 200 cycles, about one unit of `t_chain`. The count of 1 stays. A frozen-price test found the change.
11. **The BLIS baseline undercharged DeepSeek-R1 and Kimi-K2.5 prefills.** An error of ours in the standard core, found by its own coverage test and present since commit 425c64bc
   (2026-12-24 04:05Z), which gave dense latent attention a measured prefill form (`attention_prefill_*_mla`). The branch for sparse latent attention, which comes first, took these layers
   too and counted the top-k records they do not have, so the terms per query head and per byte attended were never charged: a prefill paid the floor and the term per token only. A prefill in
   the absorbed form lost its attention work the same way. BLIS's main branch has no such entries and is not affected. The branch now takes sparse layers only. On 20 of these setups (R1 on SGLang, K2.5 on
   vLLM; B200, B300, H200) BLIS's median TTFT rises by 0 to 1% in 14 and by 1.1 to 23.5% in six, those at 8K prompts or on B300; TPOT rises by at most 5.6%, ITL does not move.
   The layered core is identical on the same 20. The BLIS numbers it touches are those of these two model families computed from that commit on: the 379 such setups of set P (BLIS was fixed at 099b03c2), the
   37 Kimi-K2.5 rows of amendment II, and the results after opening. Sets N, AG to AGD, H100 and the Blackwell sets were frozen before it. The blind BLIS numbers stay as reported; the rerun is reported beside them.
12. **MiniMax-M3's MXFP8 experts ran on the wrong kernel's price.** MXFP8 has an 8-bit scale per 32 elements. vLLM passes it to FlashInfer as `Fp8QuantizationType.MxFp8`
   (`trtllm_fp8_moe.py:338@3b3ffc97`), not as the DeepSeek layout with an fp32 scale per block, and the tensor cores apply its scales themselves. The lowering treated both as one kernel, so item 8's refit
   of the block kernel moved MiniMax-M3's 115 MXFP8 runs too. No public row times MXFP8 experts. They are now priced by NVFP4's form with half the depth per step: a step then moves
   the same bytes and takes the tensor cores as long. No constant is fitted. A first form, which took the steps of MXFP4 weights under MXFP8 activations, was tried on 22 of
   the runs and dropped because its weights move half the bytes; both forms were chosen after these runs were opened. Median
   TTFT/ITL/TPOT/throughput error on the 115 runs: 19.0/10.4/10.3/8.1% before, 13.6/6.6/5.2/4.7% after.

13. **SGLang's tokenizer before v0.5.23, and on Grace.** Tripod now charges a pool that names a release up to v0.5.22 for tokenizing the whole prompt of every request; v0.5.23 caches each message
    (`parallel_prompt_encode.py`). The registries of amendment JJ stated this by release; the merged registry had lost it, and first tokens of GLM-5.3-Flash on GB300 under v0.5.22 were 45 to 65% too early.
    The tokenizer's price per token on Grace is again 1.27 times that of the x86 hosts, a ratio estimated from the opened agentic runs of set D (a small refit). No single-turn run was expected to change: none repeats a
    prompt, and none ran on Grace. Rechecked on 25 December: in four full-length single-turn runs, throughput or TTFT moved by up to 0.06%.
14. **Data-parallel expert groups wait for their busiest rank.** Without a stated routing, the standard core prices a data-parallel expert group as evenly loaded, because its fitted costs were not validated
    there. The layered core had taken that over; it now prices the expected busiest rank, as it did without data parallelism. No constant is fitted. Found on opened DeepSeek-V4-Pro runs that were 15 to 30% too fast.
15. **Which results are free of refits.** An audit of every constant between the freeze (01330530) and today found four fits after opening: SGLang's sparse-attention top-k (`trtform.TopK`, two numbers,
    refitted on 1,572 B200 kernel rows with distinct scores in f25c6be9, whose message did not say so), and items 1, 8 and 9. Build 45d6f246 holds the first two, so results of that build were wrongly called "no
    refit". Build 45d6f246 with both put back as frozen was run on the 753 MiniMax and GLM-5 setups of set P that they can touch. Set P (the 2,073 runs the frozen version predicted), analysis corrected, no refit: 10.7/7.0/6.0/6.2%; difference from BLIS
    [-4.3, -0.9], [-6.4, -3.4], [-5.4, -2.7], [-4.9, -2.2]. The final version, a small refit: 9.7/6.4/5.4/5.5%.
    A second audit at af7ae121 adds two items. FlashInfer's recurrent-state kernels on Blackwell (`trtform.CuteChunk` and `CuteDecode`, eight constants, f8661baf) are new and fitted on 4,756 B200 kernel rows; no
    result called "no refit" uses them. And t_admit on B300 went from 3.35 to 4.9 ms in 4e5d2d8e, because it is b200's value times the ratio of t_issue, which item 9 refitted.

## Amendment UU (2026-12-25): a second blind test on the corrected version (set U), declared before the freeze

**State.** Set U is SEAL_R5_U.md: 679 setups, no speed read. This part fixes what will be reported. The commit, the predictions' hashes, the numeric claims and the expected errors are added at
the freeze, before the speeds are read.

**Simulators.** Tripod (`pricing: {core: layered}`) with no fallback; BLIS (the standard core) on the same setups. A setup that either refuses is counted and listed.

**Outcomes, all reported whatever they show.**
1. Median absolute relative error of TTFT, ITL, TPOT and throughput per GPU, over runs and as the median of model-architecture medians, with 95% bootstrap intervals over groups that share model, GPU,
   engine release and layout, and paired intervals of Tripod minus BLIS.
2. The signed tail: how many throughput errors above 20% are too high and how many too low. On set P they were almost all too high (427 of 441).
3. Choosing a configuration, by the rule of `choose_all.py`: one question for each model, GPU, engine release, prompt and output length and TPOT limit (10, 15, 20, 30, 50 ms) with at least four measured
   candidates; the pick is the highest predicted throughput among those predicted within the limit. Reported: how often the pick breaks the limit, and how often it is feasible and within 5% of the best.
4. The same numbers for the speculative runs and for the others. The acceptance length is read from the run's own log, so the speculative predictions are conditional on it.

No constant is fitted to set U. A change made after opening is reported as such.

**Frozen.** Tripod and BLIS at commit b6fb29ef27786608f06db539c81d1c870f9e76fa, one binary. The hashes of the predictions for sets U and V1, of their inputs and of the scoring scripts are in FREEZE_R5_U.json; V2's are added in FREEZE_R5_V2.json before that part is read. The scripts were written and tried on random numbers in place of measured speeds. Of the 679 setups of set U, Tripod refuses 6 (DeepSeek-R1 FP4 v2 with attention data parallelism and its draft layer, 8,192-token prompts), and BLIS refuses 6.

**Set V, added before the freeze.** The prospective set (SEAL_R5_V.md) has three parts, reported apart from set U and from each other: (V1) 164 rows of vLLM's nightly benchmark of 11 to 24 December, 111 cells
of seven setups; (V2) 56 public agentic InferenceX runs of GLM-5.3-Flash under SGLang v0.5.22; (V3) every run found by the daily listing script and made after the frozen commit's date, added daily until the
paper is submitted, each day's batch predicted and pushed before it is read, and read once. Runs made before the frozen commit and runs made after it are never pooled.
All seven setups of V1 were opened in round 4 on older builds, and 24 setups of V2 repeat one of set D on another day or release. V1 therefore has seven distinct predictions; it tests whether accuracy
holds on newer builds, not on new setups.

**Known differences of set V, stated before reading.** B200 rows of V1 are one run of 512 prompts on a server that has just started, so MiniMax-M3's may include the compilation of kernels; no term prices it.
Set D's scenarios for GB300, B300 and GB200 did not state checkpoint level 3 for v0.5.22; set V states it, as the source requires. V2's servers tokenize every prompt whole (amendment TT, item 13), and
Tripod's tokenizer price on Grace was estimated from set D.

**Claims.** Medians of the absolute relative error, over the runs that both simulators express for UU5 and over all that Tripod expresses for the others.
- UU1: TTFT below 15% on set U. UU2: ITL below 12%. UU3: TPOT below 10%. UU4: throughput below 10%.
- UU5: Tripod below BLIS on all four metrics on set U, with the paired 95% interval below zero on TTFT and ITL.
- UU6: Tripod's picks break the TPOT limit less often than BLIS's on set U.
- VV1: on V1, TPOT and throughput below 8% over the seven setups (one value a setup, the median over its builds).
- VV2: on V2, throughput below 6%, interactivity below 12%, TTFT below 20%, end-to-end latency below 15%.

**Expected errors** (TTFT/ITL/TPOT/throughput). Set U: 12/9/8/8%. Its largest part is DeepSeek-V4-Pro with its draft layer (209 runs), and without it that model is at 13.7/7.6/9.3/9.7% after opening, mostly too
fast. DeepSeek-R1 and GLM-5 with draft layers under SGLang: 10/8/7/7%. V1: 10/6/5/5%. V2: 10% on TTFT, 8% on interactivity, 4% on throughput.

**Outcome, set U.** 673 runs scored for each simulator (6 refused by each, 667 shared). TTFT/ITL/TPOT/throughput, median: Tripod 16.1/11.0/9.1/11.1%, BLIS 18.6/17.0/13.8/16.7%. Paired 95% intervals of the
difference: ITL -8.1 to -3.5, TPOT -6.3 to -2.5, throughput -7.8 to -3.7; on TTFT the interval includes zero. UU1 failed (16.1), UU2 held, UU3 held, UU4 failed (11.1), UU5 failed in part (TTFT). UU6 held in
name only: 125 against 126 of 340 picks break the limit.
**Outcome, V1.** Seven setups, one value each: TPOT 7.5% held, throughput 11.4% failed. TTFT 45.0%, ITL 9.0%. BLIS: 41.7/19.3/20.0/24.7%.
**Outcome, V2.** 56 runs: throughput 5.2% held, interactivity 4.7% held, end-to-end latency 7.3% held, TTFT 22.9% failed; every first token is predicted too early. SGLang v0.5.22 encodes and decodes the whole prompt
of every request. The time per token of that encoding on a server's CPU (host_tokenize_per_token) was assumed, not timed, and runs of set D on the same release show the same gap. An estimation error; not refitted.

**After opening: setup errors.** `make_cells_bw.py` had not carried five logged engine flags into the cells of sets P and U, and had not applied the prompt lengths of set P's correction (2) to set U.
`setup_repair.py` repairs the cells and leaves the simulator at the frozen commit; `make_cells_bw.py` now carries the flags. The one with a large effect is `--fp8-gemm-runner-backend`: DeepSeek-R1 FP8 with its
draft layer had been priced on Triton's kernel and not on FlashInfer's.

**After opening: code repaired, DeepSeek-V4-Pro on vLLM v0.20 and v0.21 (a0971a7f).** Four differences stated by the releases' sources, no constant fitted: v0.21 leaves FlashInfer's start-up tuning off, so its
experts on Blackwell run the default configuration; v0.20's FlashInfer 0.6.8 tunes powers of two and rounds a step down; v0.21's indexer layers use two streams; both pad FlashMLA's query in launches of their own.
Over 147 opened runs (TTFT/ITL/TPOT/throughput): v0.20 from 16.4/14.6/12.3/21.3% to 12.9/12.8/9.5/16.2%, v0.21 from 23.9/16.6/15.9/23.2% to 20.5/13.9/12.8/18.5%; 366 other setups did not move. The rest of
the gap is not explained: on Blackwell, steps above about 64 tokens cost more than simulated.

**After opening: code repaired, SGLang up to v0.5.13 with draft layers (04508e92).** Four causes read from the releases' sources, no constant fitted. (1) Up to v0.5.12 the overlap scheduler waits for the verify before it
prepares the next pass (`ScheduleBatch.maybe_wait_verify_done`, managers/schedule_batch.py). (2) Up to v0.5.13 FlashInfer's attention has no captured graph for the pass that extends the drafter
(speculative/eagle_worker_v2.py `supports_cuda_draft_extend_graph`), so the host issues it kernel by kernel after the verify. (3) v0.5.8 and v0.5.9 copy Qwen3.5's accepted recurrent states element by element
(hybrid_linear_attn_backend.py). (4) Up to v0.5.12 a server without the overlap scheduler runs `EAGLEWorker`, whose host work beyond a forward pass was missing; its count per step is made by hand.
Not explained: Qwen3.5 on v0.5.9 (B200) and v0.5.10 (H200), and a gap on DeepSeek-R1 that grows with the number of requests.

**The final version (04508e92) on every public run.** Set U with its setup and code repaired, nothing refitted (TTFT/ITL/TPOT/throughput): 10.9/8.8/6.6/8.0%; BLIS with the same setup repairs 18.3/16.7/13.7/16.5%
(neither code repair moves its predictions). Set P (2,073 runs) with the code repaired and every fitted constant as frozen: 10.4/6.5/5.5/5.5%; with the small refits: 9.3/6.1/5.0/5.0%. All 3,973 runs: 8.6/5.8/5.0/5.0%.

## Amendment WW (2026-12-25): a third blind test (set W), declared before any of its speeds is read

**State.** Set W is SEAL_R5_W.md: 2,211 setups, every public fixed-length InferenceX run on NVIDIA GPUs that no version of this work had scored. No speed has been read. Five of the largest (DeepSeek-V4-Pro under SGLang
on B300, 20,480 to 81,920 requests) are still being simulated by Tripod; their speeds are not read here. They get their own hash (FREEZE_R5_W5.json) first. This opening covers the other 2,206 setups, 2,314 records.

**Simulators.** Tripod (`pricing: {core: layered}`) and BLIS (the standard core) on all setups; AISimulate on the 1,685 vLLM and SGLang setups its command line can state, of which it answers 1,271 and has no data for 414.
A setup that a simulator refuses is counted and listed: 16 for both Tripod and BLIS (Qwen3.5 NVFP4 on RTX PRO 6000, a kernel choice neither has).

**Outcomes, all reported whatever they show.** Those of amendment UU, items 1 to 4, computed by `score_w.py`, with AISimulate beside the other two on the setups it answers. The rows stay apart from sets P and U.
No constant is fitted to set W. A change made after opening is reported as such, in the four slices used for the earlier tests: blind, setup repaired, code repaired, small refit.

**Claims.** Medians of the absolute relative error.
- WW1: Tripod's TTFT below 15%. WW2: ITL below 11%. WW3: TPOT below 10%. WW4: throughput below 10%.
- WW5: Tripod below BLIS on ITL, TPOT and throughput, with the paired 95% interval below zero on each. No claim on TTFT.
- WW6: Tripod below AISimulate on TTFT, TPOT and throughput on the setups both answer, with the paired 95% interval below zero.
- WW7: Tripod's picks break the TPOT limit less often than BLIS's.

**Expected errors** (TTFT/ITL/TPOT/throughput): 13/9/8/8%. Larger where the image has no release number, because those builds are simulated as the nearest release.

**Weak spots stated before reading.** (1) MiniMax-M3 on vLLM (791 setups) comes mostly from images named by a commit. Tripod is about 20% faster than BLIS there. (2) Older vLLM releases size the KV cache by their own rule; both
simulators use the pinned release's. (3) Under SGLang on B200, DeepSeek-V4-Pro's first token is 2 to 3 times BLIS's, because the host time per kernel launch fitted on that server is twice B300's. (4) Llama 3.3 70B on H100 and H200:
Tripod's throughput is 1.3 to 1.4 times BLIS's and near AISimulate's.

**Changed after comparing the predictions with each other, before any speed was read.** Tripod, BLIS and AISimulate disagreed most on Llama 3.3 70B FP8 on B200 under vLLM v0.10.2. Tripod had priced its linear layers on TensorRT-LLM's
kernel; the release calls FlashInfer's CUTLASS kernel with its default, untuned configuration. The source was read, the kernel corrected (640a8307), and 60 setups predicted again. No other prediction was changed after that comparison.

**Frozen.** The predictions were computed over the day by several builds, as missing kernels were lowered from source: db78ea2b, dd80e7f1 and the two after it, each with its own hash in FREEZE_R5_W.json. The final commit, c053fe547, gives the
same prediction as the frozen files on all 71 setups of a sample with one setup for each model, GPU, engine, release and drafter. The scripts were tried on random numbers in place of measured speeds.

**Opened once, 2026-12-25 17:33Z, after `FREEZE_R5_W.json` was pushed (3581a773e).** 2,190 setups scored, 16 refused by Tripod and BLIS as stated above. Medians in percent, TTFT/ITL/TPOT/throughput: Tripod 14.9/10.3/9.8/12.3, BLIS
14.9/13.0/11.2/12.6, AISimulate on its 1,266 setups 25.1/9.2/9.7/11.6 (its ITL on the 843 where the server does not group tokens; `score_w.py` prints 17.1 because it leaves that rule of the earlier sets out). On the shared setups
Tripod has 12.3/7.7/8.8/10.0. Differences, 95% intervals in points: Tripod less BLIS [-2.4, 1.8], [-5.0, -0.5], [-3.3, 0.5], [-2.9, 2.6]; Tripod less AISimulate [-20.4, -7.9], [-4.0, 0.2], [-2.8, 0.6], [-4.0, 0.2].

| Claim | Outcome |
|---|---|
| WW1, WW2, WW3 | held: 14.9, 10.3, 9.8 |
| WW4 | failed: 12.3 |
| WW5 | held on ITL only |
| WW6 | held on TTFT only |
| WW7 | failed: Tripod's picks break the limit 116 times in 549, BLIS's 94 |

115 setups carry the name of one that an earlier set had opened; their records, dates and mostly their images differ. Without them the medians move by at most 0.2 and the same intervals exclude zero.

**After opening: MiniMax-M3's preview images (code repair, nothing refitted).** Tripod's throughput was 26% too high on MiniMax-M3 on B200 and B300 and within 5% on H100 and H200. InferenceX ran images built before v0.24.0; their source was
read from the public images. The image of 2026-06-11 runs the experts on Marlin, scores a prefill's blocks in Triton and reduces across ranks apart from the next norm; that of 2026-06-18 fuses the reduction. Both are now builds of
their own (`minimax-m3-0611`, `minimax-m3-0618`). `blis score` had dropped the stated Marlin backend without a message. Predicted again, the 671 Blackwell setups go from 18.4/15.4/14.6/25.8 to 13.0/14.9/13.9/19.6 and all of set W to
13.5/10.2/9.8/11.9; BLIS does not move. The second image became worse by about 5 points, and the first is now too slow with one GPU a rank: the repairs follow the code, not the residuals. Both images use a CUTLASS kernel for the 8-bit linears
that no public table times; it keeps the price of the kernel that replaced it.

**After opening: SGLang's log holds the chunk of a rank (setup repair, both simulators).** Under attention data parallelism SGLang divides `chunked_prefill_size` by the ranks and multiplies `schedule_conservativeness` by 0.3, then logs its
arguments (`_handle_data_parallelism`, server_args.py:2933-2936@v0.5.11). The cells hold that log and `blis score` gave its values to the engine as launch arguments, so both were applied twice. It now turns a log back into the launch.
This concerns 29 setups of set W, all DeepSeek-V4-Pro, and 15 of DeepSeek-R1 in earlier sets. On the 29, Tripod goes from 259/26/83/45 to 13/11/11/11.

**The five largest setups** (`cells_w_b.yaml`, all data-parallel DeepSeek-V4-Pro) were not predicted before set W was opened. They are predicted with the repaired chunk, which we learned of from the other 29; their own speeds stay unread
until `FREEZE_R5_W5.json` is pushed. They are reported apart from set W.
Frozen 2026-12-25 in `FREEZE_R5_W5.json`, with no claims: five setups are too few to test one.
Opened once, 2026-12-25 19:50Z, after dcf2e014b was pushed. Median errors, TTFT/ITL/TPOT/throughput: Tripod 95/26/45/14, BLIS 94/30/53/22. At 8,192 clients with 1,024-token prompts both make requests queue for minutes before their
first token, and the servers did not (measured first tokens are 35 times sooner); throughput is 37 to 41% too low. With 8,192-token prompts Tripod's throughput is within 14%. Neither simulator should be used for first-token times
at such loads on this layout. Nothing was changed.

## Amendment XX (2026-12-25): the agentic part of the third blind test

**Runs.** Every public InferenceX agentic record on one server that no earlier set had opened and whose settings both simulators can express. Each model is frozen, pushed and opened once, on its own. First: Qwen3.8-Flash-Next under
SGLang, 212 records predicted by 118 replays, on H100, H200, B200, B300 and GB300, with and without KV offload to the host. DeepSeek-V4.1-Flash is left out while `SEAL_R5.md` holds: its public listing carries the sealed records.

**Inputs read.** Launch command or logged arguments, sessions, corpus and the forced accept length; no speed. Where a record names no corpus, the one InferenceX used that week is replayed.

**Binary.** Tripod and BLIS are two cores of one build. (Corrected after opening: the text first named 573a815c; the 236 Qwen3.8 replays ran on c053fe54, the first build that starts this model.) BLIS has no setting for SGLang's choice of recurrent-state kernel, so that line is dropped for it. AISimulate is not run: it has no replay of these sessions.

**Claims for each model** (median absolute error; Tripod less BLIS, 95% interval over server setups):
- XX1: Tripod's error on output throughput is at most 10%. XX2: on TPOT at most 10%. XX3: on TTFT at most 25%.
- XX4: Tripod is below BLIS on TPOT and on throughput, both intervals below zero.

**Weak spots stated before reading.** Tripod is slower than BLIS on H200 and H100 (TPOT by 10 to 25%), and with two H200s and 12 to 16 sessions, near the edge of the KV cache, its TTFT is many times higher. One of the two will be wrong there.

**Outcome, Qwen3.8-Flash-Next (212 records, opened once).** TTFT / TPOT / interactivity / end-to-end latency / output throughput: Tripod 47.0 / 9.3 / 8.9 / 12.7 / 5.0%, BLIS 50.2 / 12.8 / 13.0 / 19.1 / 7.9%. XX1 and XX2 hold. XX3 fails. XX4
holds on throughput (interval -4.6 to -1.1) and not on TPOT (-6.9 to 0.7).

**Repairs after opening, no refit.** All three concern the tokenizer in SGLang's frontend, and both simulators get them.
1. Our replays did not state the SGLang release, so every server ran as the pin. The release is now read from the image each record names.
2. Releases up to v0.5.21 tokenize a chat to a multimodal model twice: once in the chat endpoint and once in the engine's tokenizer manager.
3. From v0.5.23 on, the per-message token cache serves only checkpoints with a Python chat template (GLM-5.3 and GLM-5.3-Flash). A Jinja template's prompt is tokenized whole on every request. We had given the cache to every model.

**The models still unopened.** These repairs were made before the speeds of any other agentic record were read. The replays of GLM-5.2, GLM-5.3, GLM-5.3-Flash, Qwen3.5, Muse Spark and MiniMax-M3.1-Flash are rerun with them, then frozen, so they stay blind.
XX1 to XX4 apply to each unchanged.

**After the repairs, Qwen3.8 (211 records; one BLIS replay did not fit in memory).** Tripod 17.1 / 9.0 / 8.8 / 11.4 / 4.6%, BLIS 23.4 / 12.5 / 13.1 / 14.8 / 7.3%. The lead on TTFT is now significant (-9.4 to -3.9).

**Freeze of the five models (GLM-5.2, GLM-5.3, GLM-5.3-Flash, Qwen3.5-397B, Muse Spark; 869 records on six GPUs).** `FREEZE_R5_A1.json`. Every replay states the release that its image names. Two replays, of records 450028, 450029, 450465, 450468, did not fit in memory and are left
out for both simulators. Predictions come from builds 75898405 and 8c0dad8d, which differ only in repair 3 and were run where it matters with the later one. The five are opened together, once, with `score_a.py`.
Weak spots stated before reading: Tripod's TPOT is 24 to 41% above BLIS's for GLM-5.2 and GLM-5.3 on B200 and B300, and about 20% below it for Muse Spark; one of the two is wrong. The GB200 runs of Muse Spark and GLM-5.3-Flash may
pass through a front end that neither simulator models.

**Outcome, the five models (865 records scored; opened once, 25 December, after commit 190d1760d).** TTFT / TPOT / interactivity / end-to-end latency / output throughput: Tripod 18.9 / 27.6 / 24.6 / 18.8 / 6.3%, BLIS 28.4 / 36.4 / 30.7 / 33.7 / 10.9%;
intervals of the difference -15.6 to -4.1, -12.9 to -3.7, -11.8 to -1.8, -19.0 to -11.3, -6.0 to -3.1. By model (Tripod, then BLIS):
- GLM-5.2 (117): 40.1 / 33.3 / 25.0 / 20.6 / 5.6; 40.1 / 7.7 / 7.2 / 10.4 / 3.5.
- GLM-5.3 (20): 54.1 / 58.6 / 36.9 / 44.9 / 8.2; 79.1 / 9.0 / 8.2 / 17.0 / 1.5.
- GLM-5.3-Flash (116): 7.9 / 6.7 / 6.5 / 10.7 / 4.0; 13.7 / 10.0 / 9.1 / 11.3 / 4.3.
- Muse Spark (291): 23.6 / 38.6 / 28.2 / 23.6 / 6.3; 57.4 / 73.1 / 42.4 / 65.7 / 15.0.
- Qwen3.5-397B (321): 14.8 / 19.5 / 20.4 / 17.2 / 9.7; 26.0 / 36.6 / 35.9 / 32.7 / 13.3.

XX1 holds for all five. XX2 holds for GLM-5.3-Flash only. XX3 fails for GLM-5.2 and GLM-5.3. XX4 holds for Qwen3.5 and Muse Spark, on TPOT only for GLM-5.3-Flash, and not for GLM-5.2 or GLM-5.3, where BLIS is closer on TPOT.
Of the two weak spots stated above, Tripod was the wrong one on GLM-5.2 and GLM-5.3, and BLIS the more wrong one on Muse Spark. The excess of Tripod's decode step on GLM-5.2, GLM-5.3 and Muse Spark grows with the tokens in the step. No cause in the code was found and nothing was changed.

**Freeze of the last model, MiniMax-M3.1-Flash (255 records on B200, B300, GB200 and GB300, all with DSpark drafts and the server told to accept 4.04 tokens a step; 144 replays).** `FREEZE_R5_A2.json`, build 8c0dad8d for both simulators. The replay of records 447156 and 450308
did not fit in memory for BLIS, so 253 are scored. XX1 to XX4 apply unchanged. Weak spots stated before reading: the two simulators agree closely here (Tripod is 2% above BLIS on TPOT and 2% below on throughput, in the median), so XX4 is unlikely to hold; and forced acceptance gave steps that were too long on three earlier models.

**Outcome, MiniMax-M3.1-Flash (253 records; opened once, 25 December, after commit b00a27a53).** Tripod 10.4 / 74.5 / 42.4 / 59.5 / 10.3%, BLIS 9.4 / 68.2 / 40.2 / 50.6 / 8.7%. XX1 (10.3%), XX2 and XX4 fail, XX3 holds. BLIS is closer on end-to-end latency (interval 4.6 to 17.1); the other intervals include zero.
Both simulators price its decode steps 1.3 times too long with one session and about twice too long with 16 to 32. The benchmark commits draft tokens whether or not the model agrees (`SGLANG_SIMULATE_ACC_TOKEN_MODE` real-draft-token), and such text may use fewer distinct experts than assumed; this is a guess, not tested, and nothing was changed.

**All seven models (1,330 records, pooled after opening).** Tripod 20.5 / 30.5 / 25.7 / 22.8 / 6.6%, BLIS 26.1 / 37.6 / 31.4 / 34.9 / 9.5%; every interval of the difference is below zero.

## Amendment YY (2026-12-25): SGLang's nightly and weekly benchmarks, third blind test

**Runs.** SGLang's own benchmark of one static batch (1, 8 or 16 requests of 8,192 input and 512 output tokens, sent together) on GLM-5.2, gpt-oss-120b, MiniMax-M2.5 and Qwen3.5 on H200, B200 and GB300, 27 September to 23
December: 264 setups. A setup is one server configuration, one batch size and one release. A commit of the main branch is predicted as the nearest release; the measured value of a setup is the median over its commits.

**Inputs read.** The test files, the variants' names, the commits and the logged accept lengths (allowed by the owner's rule of 24 December); no latency and no throughput. The accept length of a setup is the median over its commits.

**Simulators.** Tripod and BLIS, build 8c0dad8d. AISimulate with its newest tables (SGLang 0.5.21, the nearest it has), its own policy for the rest. It answers 132 setups and refuses the others: data parallelism for GLM-5.2 and
Qwen3.5, and draft layers on GB300.

**Outcomes.** The time at which the last request of the batch gets its first token (TTFT), the time per token after it (TPOT), and the time of the whole batch (latency). Median absolute errors; intervals resample servers.
- YY1: Tripod's error on TPOT is at most 10%. YY2: on latency at most 10%. YY3: on TTFT at most 25%.
- YY4: Tripod is below BLIS on TPOT and on latency, both intervals below zero. YY5: the same against AISimulate, on the setups that it answers.

**Weak spots stated before reading.** Tripod's prefill is slower than BLIS's by 20 to 40% on H200 for GLM-5.2, and on MiniMax-M2.5 by 25 to 70% on both GPUs. One of the two is wrong there. Few servers (24) make the intervals wide.

**Freeze.** `FREEZE_R5_S.json` holds the hashes of the setups and of the three sets of predictions. `score_s.py` was written before the speeds were read. The files are opened once, after this commit is pushed.

**Outcome (opened once, 25 December, after commit 15c0b2573).** TTFT / TPOT / latency: Tripod 13.6 / 16.4 / 14.3%, BLIS 17.6 / 18.7 / 14.9%; intervals of the difference -11.0 to 3.5, -9.9 to 3.2, -6.3 to 4.6. On AISimulate's 132 setups:
Tripod 18.7 / 16.6 / 15.1%, AISimulate 19.7 / 21.4 / 20.4%; intervals -13.3 to 7.0, -10.5 to 3.3, -11.2 to -0.2. YY3 holds. YY1, YY2 and YY4 fail. YY5 fails on TPOT.

## Amendment ZZ (2026-12-26): the accuracy track, after every opening

The blind results above stay as they were opened. From here the aim is the smallest error on the public runs, and every number is "after opening". Each change is listed as a code repair (it follows the source of the release that ran) or a
small refit (a constant moved toward measured end-to-end runs).

**The floor.** On 6,163 public runs, a run and its neighbours on the same load curve disagree by about 1.5% in TPOT, 1.5% in throughput and 3.9% in TTFT once a smooth curve is removed. No simulator can be asked for less than that.

**Code repairs.**
1. SGLang's custom all-reduce follows the release: which of the one-stage, pushed and pulled exchanges runs at which size, and the tuning table of the wheel that the release installs (the SGLang engine's release table, `AllReduceBuild`).
2. SGLang v0.5.8 to v0.5.11 (4-bit linears) and MiniMax-M3's preview vLLM images (8-bit linears) run FlashInfer's CUTLASS linear on Blackwell, which grows with depth and hardly with rows; the CuTe DSL one came later. Its form is fitted on
   20,128 public TensorRT-LLM kernel timings on B200 (`theta/family_bw/fit/nvfp4_linear_cutlass.py`; median 7.9%, 12.6% on B300, 8.6% on GB200, 13.0% on GB300) and on no end-to-end run. The 8-bit one is timed nowhere: it takes the difference that
   the two instructions show in the later kernel.
3. vLLM v0.22.0 to v0.26.0 and the nightly 3f0a91b route the padding rows of a data-parallel rank through the experts on DeepSeek-V4-Pro (`VLLM_MOE_SKIP_PADDING`, absent before v0.25.0, 0 until v0.27.0). BLIS gets the same repair.
4. SGLang from v0.5.15 (decode) and v0.5.19 (prefill) picks the top blocks of GLM-5's sparse attention with the kernel that DeepSeek-V4 uses, not with one block a row (the SGLang engine's release table, `OneCTATopK` and `OneCTAPrefillTopK`).
5. MiniMax-M3's gate on SGLang runs on 16-bit weights (`SGLANG_OPT_USE_BF16_ROUTER_GEMM`, on in every release that has the model); Tripod had priced it on 32-bit ones, 0.65 ms a step.
6. From v0.5.13 the overlap scheduler of a speculating SGLang server waits for the last verify only where an attention backend reads the sequence lengths on the host (`needs_cpu_seq_lens`, `FutureMap.resolve_seq_lens_cpu`): FlashInfer's on every release, others up
   to v0.5.15 (`LengthsOnGPU`). The host then prepares the next step beside the drafter's first pass alone. Tripod had dropped the wait for every backend. Light speculative Qwen3.5 runs, median TPOT error, with the refit below in both: H100 11.0% to 4.1% (12 runs), H200 12.2%
   to 6.2% (8); DeepSeek-R1 on H200 3.8% to 8.1% (4). MiniMax-M3's block-sparse backend also reads the lengths; its steps are already priced too long, and the wait is not applied to them.
7. From v0.5.22 SGLang cuts a long chat prompt into up to 64 pieces and encodes them on all of the tokenizer's threads (`entrypoints/openai/parallel_prompt_encode.py`), where the build had one thread encode it end to end. It holds for GLM's text-only classes. A multimodal class sets `TOKENIZERS_PARALLELISM=false` and stays on one thread, and prompts under 32,768 characters are not cut. GLM-5.2 and GLM-5.3 at one session: time to first token 658 to 681 ms before, 319 to 333 ms after, 291 to 335 ms measured. The repair is in the frontend that Tripod and BLIS share, so it applies to both.
8. `blis score` named a run's SGLang release only for Qwen3.5, GLM-5 and DeepSeek-R1, so DeepSeek-V4-Pro on v0.5.11 to v0.5.14 ran as the pin, without the repairs its release calls for (`PadsAllHeads` and the rest were in the table, unused); and v0.5.3 to v0.5.7 were not in the table, so 163 DeepSeek-R1 runs on them ran as the pin too, and took its launch share of the refit below in place of 1.27. Every run now names its release. Median TPOT of one run each: DeepSeek-R1 on v0.5.5 25.0% to 15.4% short, DeepSeek-V4-Pro on v0.5.11 15.3% to 6.9% short. Found because the refit had made these runs worse. The 212 agentic records of Qwen3.8 had the same omission in their setup: 55 ran on v0.5.21, v0.5.22 or the launch image `qwen38flashnext` (first run on 2026-08-27, taken as v0.5.18, released on 2026-08-21) and were priced as v1.0.0. They are predicted again with their release. SGLang also rewrote this model between v0.5.21 and v0.5.22 (models/qwen4_exp.py, layers/attention/qsa); that older code is not modelled, so its steps stay too short.

**CPU measurements, no serving run read.**
1. Expert use of GLM-5.2 (spread 0.717, median loss 0.035) and GLM-5.3 (0.637, 0.038), 2,560 answer tokens each (`cpu_measure/measure.py`). They had none, so every expert was taken as equally likely. MiniMax-M3.1-Flash was measured too (0.755), but the model's
   loss on the texts is 4.4, against 0.4 to 1.5 for MiniMax-M3, so the pass fails its check and the value is not used.
2. Tokens that a request verifies in a row pick alike. Over the picks of six models, g consecutive tokens of an answer (4 to 8) reach as many experts as g to the power 0.82 to 0.86 random ones (`cpu_measure/runs.py`). All models take 0.84
   (`plan.IndependentOfRun`), which was fixed before the seventh, GLM-5.3, was counted (0.82). BLIS does not get it.
3. A model nobody has counted takes the median spread of the eleven base models counted, 0.51 (`model.TypicalSpread`; range 0.33 to 0.94), instead of equal use, and the result says so. It touches Muse Spark (its weights are behind a license gate), MiniMax-M3.1-Flash and
   Qwen3.8-Flash-Next. The value reads no serving run. The decision to use it was taken after looking at eleven agentic replays, whose median TPOT error it took from 18% to 10%. BLIS keeps equal use, which its coefficients were fitted with.

**Small refit (SGLang on every server, five numbers).** Pairs of public runs of one setup on two SGLang releases show that a newer release takes a few tenths of a millisecond less a step, about as much on every setup, where no kernel change
that Tripod prices explains it. The gap grows with the number of kernel launches of a step.
1. `LaunchShare` (the SGLang engine's release table; since moved, unchanged, to coefficients/layered/sglang-builds.yaml): the device's time to start one launch, as a share of the kernel timings' own. 1.27 for v0.5.8 to v0.5.10 (images of CUDA 12.9 and PyTorch 2.9; v0.5.11 moves to CUDA 13.0 and PyTorch 2.11),
   1 for v0.5.11 to v0.5.13, 0.89 for v0.5.14 and v0.5.15, 0.68 from v0.5.16 (from 11 runs; carried to v0.5.23, which no run of the fit used). Fitted on 161 light runs of Qwen3.5-397B without speculation (at most 8 clients), median time per token.
   The cause is not proven: the steps after v0.5.11 have no single change of image to go with them.
2. `t_settle`, 550 us a speculative step on B200 and B300: what a step takes beside its passes. Fitted after item 1 on 117 light speculative runs of Qwen3.5-397B. H100 and H200 have no value: the runs there disagree.
   It is charged to drafters that run one pass a token alone: a block drafter's head samples inside its captured pass and one fused kernel accepts the block (`dflash_worker_v2.py`).

DeepSeek-R1 and GLM-5 took no part. Median TPOT error at 32 clients or fewer, without the refit and with it: DeepSeek-R1 speculative on Blackwell 6.6% to 4.5% (96 runs), GLM-5 speculative 5.9% to 3.8% (92), GLM-5 without speculation 9.4% to 8.0% (82), DeepSeek-R1
without speculation 3.5% to 3.6% (201). Worse: Qwen3.5 speculative on H100 and H200, 11.1% to 12.4% (52), before repair 6. All 1,108 light runs: 5.0% to 3.6%.

**Ruled out.** The benchmark forces the accepted length of its agentic runs, but keeps the real draft tokens (`SGLANG_SIMULATE_ACC_TOKEN_MODE=real-draft-token` in every recorded launch), so the forcing does not repeat one token. GLM-5.2 and Qwen3.5 runs without the forcing, on the same GPU and release, show the same excess (33.3% against 32.2% on B300, SGLang v0.5.20).

**Open: Qwen3.5 agentic sessions.** Its decode steps are 0.5 to 1 ms too short on B200 and B300 and 2 to 3.7 ms on H100 and H200, only in agentic runs (contexts near 100,000 tokens); single-turn runs on the same servers are within 3 to 9%. Long answers show it as much as short ones, so it is paid per step.
Clues: the gap is larger with fewer GPUs to a server (B300: 1.3 ms on two, 0.8 ms on four), it is about 1.4 times as large on H100 as on H200, which is the ratio of their memory bandwidths, and it grows with the context only in part. The models it touches, Qwen3.5, Qwen3.8 and GLM-5.3-Flash, are the ones that keep a recurrent state; their single-turn servers ran with the prefix cache off, and so never tracked that state for reuse. The operations SGLang adds to a verify for tracking account for about 0.15 ms.
Ruled out: host caching (as large without it), the accepted length (runs that force it take as long), FlashInfer's kernel choice for an 8-bit cache (FlashAttention 2, which splits the cache, in v0.6.11 to v0.7.6), the 4-bit cache's dequantized workspace, the multimodal positions.

**Tested and rejected: t_settle for models with recurrent state only.** SGLang rolls recurrent state back after a verify and other models have none to roll back, so the constant, fitted on Qwen3.5, might have been Qwen3.5's own. On 226 speculative runs of DeepSeek-R1 and GLM-5 on Blackwell (concurrency up to 64, none in the fit), removing it takes the median error of the time per token from 4.9% to 5.8%, and at concurrency up to 8 from 3.4% to 4.9%. It stays for every drafter of one pass a token.

**Open: GLM-5.2 and GLM-5.3 agentic steps.** At one to four sessions they are priced about 0.5 ms too long (GLM-5.2) and 1.2 to 1.6 ms (GLM-5.3). DeepSeek-R1 and GLM-5 show no such excess; sparse attention is what sets these two apart.

**Known and left alone.** 79 MiniMax-M3 runs on the vLLM nightly 93d8f834 miss 0.7 to 1.0 ms a step, as they would with repair 2, but that nightly's source puts the later kernel first. DeepSeek-V4-Pro on vLLM v0.20 and v0.21 stalls for about
90 ms once per request while decoding; the scheduler, cache, core and model-runner changes up to v0.22.0 do not explain it. Kimi-K2.5 INT4 on vLLM v0.16 to v0.22 runs FlashInfer's MXINT4 kernel, which costs about 1.3 times our price there, though the same price agrees with SGLang's public timings of it.

**Code repair 9, no refit: gpt-oss on vLLM v0.10 and v0.11 on H100 and H200 runs Marlin's experts.** The image installs `triton_kernels` only from v0.12.0 (`setup.py`), and without it `quantization/mxfp4.py` turns to Marlin. We had priced Triton's experts there. On the 214 public runs it touches, the median error of the
time per token goes from 11.2% to 5.6% and of the throughput from 11.8% to 5.6%; the time to the first token goes from 11.7% to 14.6% (it was too short on 8,192-token prompts, and is now too long by about the same share as on v0.13 to v0.18, where Marlin was already priced).

**Small refit 1: Marlin's experts on Hopper, and the admission time.** (a) Two constants of vLLM's Marlin expert kernel on Hopper (its tensor-core rate, and the output write that moves while no tensor work runs) are fitted on 492 public H200 kernel timings. On those the median error goes from 4.8% to 0.9% (tiles of 8 rows) and from 7.9% to 2.9% (above); on 492 H100 timings that took no part, from 4.9% to 3.6% and from 7.9% to 2.7%. (b) `t_admit` on H200, used unchanged on H100, is fitted again by its own rule after (a): 13.5 ms becomes 9.3 ms (7 light gpt-oss runs). Over the 1,169 public H100 and H200 runs under vLLM the median error goes from 12.4% to 8.9% on the time to the first token, from 6.0% to 5.4% on the time per token and from 6.0% to 5.5% on throughput. gpt-oss-120b gains (TTFT 14.0% to 8.5% on H100, 12.5% to 5.4% on H200); Kimi-K2.5 and MiniMax-M2.5 lose 2 to 4 points on TTFT, and Kimi-K2.5 2 points on the time per token, because the old price of the kernel, too high by 5%, had hidden time missing elsewhere. The kernel price is right on Kimi's own shapes, so the repair stays (a compensating error is not kept) and the missing time is open.

**Finding, server types: DeepSeek-V4-Pro on H200 under vLLM.** The public server logs show two types of server (weights on NFS, or on VIRTIOFS in a virtual machine), which the run records do not distinguish. With 512-token prefill chunks launched from Python, one chunk takes about 150 to 165 ms on the first type and about 230 ms on the second, for 1,024 and 8,192 tokens, TP 8 and DP 8. The simulated step is bound by the host. One processor speed per type (0.90 and 1.36 times `t_host`, `t_pyop` and `t_frame`), fitted on the 11 runs with at most 2 clients and 8,192 tokens, lowers the median error on the other 99 from 20.9% to 5.0% (TTFT), 16.0% to 5.9% (time per token) and 17.6% to 5.5% (throughput). The registry keeps its single value: the type is a property of the server that a run used, and enters as a registry overlay. Other models on the same servers show no such gap, as their prefills are not bound by the host.

**CPU measurement, no refit to any speed: a vLLM pass that replays no recorded graph.** vLLM records piecewise graphs up to a token limit. A longer prompt replays none, so the host issues every operation of the pass from Python and the GPU waits. The cost of one such operation (`t_unrecorded`) is read from server start-up, where vLLM logs the time it takes to record each graph before a request is served: 52.4 us on B200 (97 logs), 24.1 us on B300 (79 logs), and the two models agree once their operation counts are divided out (43.2 and 61.6; 27.2 and 21.1). Hopper keeps no such term (see the entry on default graph sizes below). On 108 B200 runs with 8,192-token prompts, MiniMax-M3's median errors (first token, time per token, throughput) go from 32.5/20.6/25.3% to 10.6/11.7/14.4% under load and from 35.8/16.9/23.2% to 8.7/15.9/19.9% at light load, MiniMax-M2.5's stay (11.6/5.7/5.9 to 10.9/5.8/5.9 and 14.7/3.2/2.9 to 14.4/4.6/3.9). Kimi and gpt-oss have no eager counts yet, so the term does not reach them.

**Known and left alone: DeepGEMM's experts for MiniMax-M3.** The first MiniMax-M3 image runs DeepGEMM's grouped kernel under expert parallelism (106 public runs; the server logs say "Using 'DEEPGEMM' MxFp8 MoE backend"). vLLM's DeepGEMM experts are not lowered for Blackwell, and Marlin's price stands in for them: the first token is 35 to 59% too long there.

**Default graph sizes by release (setup repair) and Kimi-K2.5's host work (code repair), 2026-12-26, after opening, no refit.** 285 Blackwell runs state no graph sizes, and they had been simulated with the pin's default, which records prompts of up to 8,192 tokens. Releases up to v0.27 record at most min(2 x max_num_seqs, 512) tokens and v0.28 to v0.33 at most 1,024 (vllm/config/vllm.py), as the servers' start-up logs show (record 96005: 8 tokens). Kimi's servers derive a small max_num_seqs, so every one of their prompts ran outside a graph, and the Kimi layer had no count of the Python work of such a pass; it has one now, summed from the same per-call counts as DeepSeek-V4's. Signed median error of the first token, 1,024-token prompts, before to after: MiniMax-M2.5 v0.17.0 on B200 -30.0 to +9.3%; Kimi on B200 v0.15.1 -13.2 to -4.1%, v0.17.0 -50.6 to -26.8%, v0.20.2 -33.1 to -7.0%; on B300 v0.19.0 -13.2 to +1.1%, v0.20.0 +15.9 to +17.2% (worse). 8,192-token prompts barely move.
Rejected: the same start-up measurement on Hopper. 89 H100 and 101 H200 MiniMax-M2.5 logs give 133.4 and 108.4 us an operation, but with them 1,024-token first tokens come out 50 to 176% too long on 161 runs, so the time per recorded size there is not the time of a served pass. Hopper keeps no such term.
Also rejected: charging every kernel launch in place of every counted operation. On 224 light Blackwell runs it helped MiniMax-M2.5 (17.7 to 14.6%) and hurt gpt-oss (7.5 to 12.0%) and MiniMax-M3 (5.2 to 13.2%).

**Code repair 10, no refit: requests accept drafts at different rates, 2026-12-26, after opening.** Every request of a speculative run advanced by the run's mean accept length. In the public records the 99th percentile of the time per token is 1.6 to 1.8 times the median on MiniMax-M3 and DeepSeek-V4-Pro, and 1.06 times without speculation, so requests differ. Requests that all start together then also end together in the simulator, and their replacements wait for one another. The driver now gives each request a rate of its own whose mean over requests is the run's (`sim/acceptance_spread.go`); both cores share it. The spread is read from the accept statistics in server logs, for five models (`accept_spread/README.md`), and from no measured speed; a model with no log keeps one rate. On 25 speculative vLLM runs looked at first, the median TTFT error goes from 16.4% to 7.4% (at 32 clients from about 30% to 5%), throughput from 16.2% to 15.7% and TPOT from 10.1% to 12.7%. The TPOT error rises because the median request is now faster than the mean one, as on the servers; the old number hid part of a verify step that is priced too short.

**Known and left alone: DeepSeek-V4-Pro's speculative steps on vLLM, 2026-12-26, after opening.** On 209 public runs with two draft tokens (v0.20.0 to v0.25.1), a step is longer than priced by about 0.5 ms at 1 or 2 clients and by about 3 ms from 8 clients on, on B200 and B300 alike, where the same model without speculation is within 1 ms. The proposer's Python is not the cause: its work does not grow with the clients, and B300 issues an operation in half the time of B200. The drafter is priced at 0.2 to 0.4 ms a step. No cause was found in the source, so no term is added. One known difference is too small to matter: before v0.29.0 vLLM rounds the recorded sizes up to multiples of the verify width, so 12 rows replay 18 and not 16.

**Correction to code repair 10, 2026-12-26, after opening.** DeepSeek-R1's spread was first set to 0.186 from 6 server logs. That value fails a check that the other four models pass: it implies a 99th percentile of the time per token 1.53 times the median, and the records show 1.16. It is now 0.07, the value those percentiles imply (`accept_spread/README.md`). We looked because its first tokens had come out 14% too short on 129 SGLang runs.

**Known and left alone: DeepSeek-V4-Pro's steps on SGLang v0.5.11 to v0.5.14, 2026-12-26, after opening.** On 136 public runs a TP 8 decode step is 1 to 2.3 ms shorter than measured at every load, one client included (about 20 to 35 us a layer), more on v0.5.11, whose runs used images built before the model reached a release. The layer's launches are the same in v0.5.12, v0.5.14 and the pin, and their settings have the same defaults. The simulator lets the attention's four streams overlap fully, which vLLM's version of the layer does not do and which no public timing checks. No term is added.

**Results after opening, on the newest version of this branch, 2026-12-26.** Median absolute error in percent, in the order TTFT, ITL, TPOT, throughput. The blind results stay as recorded above. "Code repaired" keeps every fitted constant as frozen; "small refit" adds the refits listed above.

| Test | Setup repaired | Code repaired | Small refit | BLIS, repaired |
|---|---|---|---|---|
| First, 2,073 runs | 11.6 / 10.9 / 8.8 / 9.0 | 8.7 / 5.6 / 5.1 / 5.0 | 7.7 / 5.1 / 4.6 / 4.2 | 13.1 / 11.4 / 9.8 / 9.4 |
| Second, 667 runs | 12.0 / 10.4 / 8.5 / 9.9 | 10.9 / 8.5 / 9.0 / 8.4 | 10.7 / 8.4 / 7.9 / 7.1 | 16.6 / 14.1 / 14.4 / 15.0 |
| Third, 2,190 runs | 14.5 / 10.2 / 9.8 / 12.1 | 12.3 / 8.4 / 8.1 / 9.2 | 10.2 / 7.9 / 7.4 / 8.5 | 14.8 / 12.3 / 11.0 / 12.3 |

On the second test the code repairs raise TPOT (8.5 to 9.0). In the first test 16 runs that repeat a configuration keep the prediction of an older version in the code-repaired column.

Agentic sessions, 1,330 runs, in the order TTFT, TPOT, interactivity, request time, throughput: code repaired 13.9 / 14.4 / 13.2 / 14.8 / 4.9, small refit 14.0 / 12.5 / 12.7 / 13.9 / 5.6, BLIS 20.8 / 37.6 / 31.4 / 34.9 / 9.5. These runs were not repeated with code repair 10 or the default graph sizes by release, and neither concerns them: all are on SGLang, with an accept length forced by a launch argument. Two builds took part: of six replays run on both, three are identical and three differ by a few percent.

AISimulate answers 88 of the agentic runs, all of Qwen3.5 on SGLang with the cache in GPU memory: 85.2 / 10.3 / 9.9 / 24.8 / 7.5, against 9.5 / 7.2 / 7.3 / 8.3 / 5.7 for Tripod code repaired. A further 24 replays, of 48 sessions and more, exceeded the 16 GB of our machine.

**A trap in the records.** Between 87 and 115 run ids, by the pair of tests, occur in two tests with different records. A prediction must be compared with the record of its own test.

**Set V3, 25 and 26 December: predictions registered, speeds unread.** 14 runs of vLLM's nightly benchmark, the same seven setups on both days (gpt-oss-120b, MiniMax-M2.5, Kimi-K2.5, Qwen3.5 FP8 and gemma-4-31B on H200; gpt-oss-120b and MiniMax-M3 NVFP4 on B200). As VV1 says of set V1, these are new builds, not new setups, so the test has seven distinct values. Besides the frozen version (b6fb29ef) that amendment promised, two later versions of this branch predict them (code repaired without refit, built on d4b0a06b1, and with the small refit, built on 8beeee31f; both with uncommitted changes, committed by d3b45b178); the repairs predate the reading, not the runs. BLIS is run by the same three binaries. Hashes of the prediction files (id, core, metrics):

- frozen: 28 lines, sha256 c37f9e42df80649d476344da107493e04c74ca0bb34b43afb65020d8f473286a
- norefit: 28 lines, sha256 c37f9e42df80649d476344da107493e04c74ca0bb34b43afb65020d8f473286a
- refit: 28 lines, sha256 9143a6e047996ef6872d88254a7444304cadccd7e46934323fb59495fe961f80

Opening: once, together with the runs that the daily listing adds until 3 January, on that day. The version that counts for "blind" is the frozen one. No code repair since touches these seven setups: the frozen and the code-repaired predictions are equal, digit for digit. The small refit changes the first token of MiniMax-M2.5 (1,138 to 966 ms), Qwen3.5 (745 to 724) and gpt-oss on H200 (77 to 73), so the test says little about the repairs and something about the refit. Reported whatever it shows.

**Not predicted: GLM-5.4** (public agentic runs since 25 December on GB200, GB300 and B300, speeds unread). It runs 28 of its 78 layers twice, the second time over a window of recent positions, and SGLang's first release for it adds about a dozen kernels written for this model (sparse and windowed decode attention, block-FP8 experts, small matrix products). None of them is lowered here. Pricing them as their predecessors would measure the substitution and not the method, so Tripod refuses the model until they are read.

**Where the remaining error lies (26 December, small refit, all 6,163 opened fixed-length runs; nothing was fitted from this).** Above a noise floor of 3.9% for the first token and 1.5% for the other metrics, four groups with 26% of the runs hold 34, 40, 42 and 47% of the excess (TTFT, ITL, TPOT, throughput): MiniMax-M3 on vLLM's June builds (913 runs), DeepSeek-V4-Pro on vLLM before v0.25 (443), DeepSeek-V4-Pro on SGLang up to v0.5.14 (136) and Kimi-K2.5 with int4 experts on Blackwell (85). The others have medians of 7.9/5.0/4.5/4.4.

- The record is not the main limit. The 5,452 runs with a public command line have medians of 8.4/6.0/5.4/5.6, the 711 without 8.8/6.3/6.4/6.2. The public server logs of 3,168 vLLM runs confirm our batch limits, graph sizes, cache types and layouts; 14 runs differ in another setting (5 of MiniMax-M2.5 on H200 with v0.22.0 use the FlashAttention and Triton kernels, 9 of DeepSeek-V4-Pro balance experts). They were not rescored.
- The processor is in no record. B200 servers have 80 or 112 threads, and seven setups of Kimi-K2.5 on v0.15.1 take 28 to 36% longer per token on the first kind.
- MiniMax-M3 in June: steps about 0.4 ms short on B300 and 0.8 ms on B200, which follows the cost of a host operation. Suspected, not shown: polling of the GPU driver, which vLLM PR 47081 removed. No public timing gives its cost, so no term was added.
- Kimi-K2.5: our price for the int4 expert kernel agrees with SGLang's public timings of it (8.9% on B300, not fitted). No cause found.

**Corrections after an outside review (27 December; no prediction changed).**
- The control for our own bug in the frozen BLIS had been reported on 379 rows that included 16 repeats, and its repaired figure (17.1% on the first token) also held the setup repair. On the 357 runs of the first test that the comparison counts, the bug alone takes that error from 21.2% to 20.1%.
- "BLIS, setup repaired" on the second and third tests also held a code repair that BLIS shares with Tripod, accepted lengths that vary between requests. Setup repair alone: 18.2/16.7/13.7/16.7 (second), 14.7/13.0/11.1/12.6 (third); with the shared repair 16.6/14.1/14.4/15.0 and 14.8/12.3/11.0/12.3, as given above.
- Pooled after opening, the 4,930 runs of the three tests, nothing refitted: Tripod 10.5/7.1/6.7/7.0, BLIS 14.3/12.1/10.9/11.3.
- The seven Kimi-K2.5 setups on two kinds of B200 server also differ in prefix caching, so the 28 to 36% cannot be put down to the processor.
- Planted errors: all 12 failures above the theorem's limit are host cost of gpt-oss-120b on vLLM and Hopper. Tripod's response there leaves 2.0 noise units beside the best multiple of its signature, the most of the 27 cases (median 0.7).
