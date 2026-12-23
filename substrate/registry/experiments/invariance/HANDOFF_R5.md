# Round 5 handoff (2026-12-23)

State for agents continuing round 5 on another machine. Rules: `BRIEF_R5.md`. Plan: `PLAN_R5.md`.
Gates and amendments: `e2e/PREREG4.md`. Ledger: `LEDGER_R5.md`.

## Branches (remote: https://github.com/sriumcp/inference-sim)
- `exp/r5-int`: integration. Merged: r5-tools, r5-ledger, r5-seal, r5-cov, r5-ciq, r5-speed.
- `exp/r5-gptdec`: WIP for Amendment N (balanced-routing harness and the first block-8 edits). Unverified;
  no refit; gates not run.
- `exp/r5-prof`: WIP from layered-CPU profiling (composer Sums edits). Not checked for byte identity.
- `exp/r5-fa4d512`: Amendment O, not started. Holds only the D2 diagnostic test
  `engines/vllm/core/kernelmodel/zz_attnrows_diag_test.go`, which is not for merging.
- Router: https://github.com/inference-sim/llm-d-router/tree/exp/scrape-speed (bdfe1c03c21e).

## Not in git
- `~/.cache/blis-invariance/`: measured traces and server logs. `e2e/score_all.sh` needs it. The owner holds
  a private tarball (`e2e/` and `r4data/`, plus `MANIFEST.sha256` and `requirements-venv.txt`; sha256
  c95d09789d590a28d825e534901887675da9f000f30c38e41e8290d4f67e318f). Extract it into
  `~/.cache/blis-invariance`, run `shasum -a 256 -c MANIFEST.sha256`, then rebuild `venv/` from
  `requirements-venv.txt`. It is third-party data: never commit it.
- Held-out readiness (`e2e/HO_READINESS_R5.md`) was never written. Rerun it. It uses identities only and
  runs held-out configurations through both cores without reading metric values. Rank the lowering work by
  held-out cells unlocked.

## Gates at handoff
- F2 fails: layered CPU is about 2.2x standard on the 8 gpt-oss bench twins, and RSS is 100-260 MB higher.
  Decode steps are flat and allocation-free. Suspects: startup lowering and fact loading, and prefill or
  mixed steps (still O(#prefill rows)).
- Coverage risks:
  - The layered core has no lowered vLLM forward for deepseek-v4.1-flash, which is held-out InferenceX.
  - vLLM MTP is refused at L5.
  - On ConfigIQ dev, the layered core refuses 363 of 469 cells: nemotron TP2 (no compiled facts) and
    gemma TP2 / bf16 KV.
- Accuracy: DSV4-Pro on ConfigIQ, layered vs standard: ITL .277 vs .122, tput .422 vs .151.

## D1 (gpt-oss decode over-price, ledger #4): diagnosis, now Amendment N
- **Role.** The over-price is in the experts role, Marlin MXFP4 w13/w2. Fitting measured ITL as
  a·experts + b·attn + c·rest over 37 InferenceX cells gives a = 0.56-0.58.
- **Pricing.** At decode sizes the GEMM is priced compute-bound: 16-row mma plus dequant, with no overlap.
  Example, w13 at tp1 T32: priced 336 us against an HBM time of 188 us.
- **Why amendment M missed it.** `TestMarlinRowsHarness` routes AISimulate's balanced rows binomially, but
  `balanced_logits` activates exactly min(E, T·k) experts. The harness under-counts by 5-48% at T 8-48.
- **Cause.** vLLM uses block_size_m = 8 at decode (`marlin_moe.py:317-319` @3b3ffc97). That runs
  mma_trans, which does 8 rows of tensor work per tile (`marlin_template.h:270,1144-1146`).
  `moe.MarlinBlock8Rows` is off.
- **Expected.** int4 decode rows 1.07-1.29 → 0.95-1.06; MXFP4 rows at T≥64 1.17 → 0.93. gpt-oss
  step-proxy median |ITL err| 0.146 → 0.063.
- **Residual.** +0.15-0.26 remains at tp1 8192 c16-c64. Likely cause: FA3 attention at 7.8k context.
- **Open caveat.** The MXFP4 rows have a latency cliff between T48 and T64 that is unexplained.

## D2 (vLLM c128 throughput over-speed, Gemma/Kimi, ledger #3): no half-gap mechanism; open
- **Step kinds.** Decode-only and mixed steps are under-priced by similar fractions.
  - Gemma: decode −18%, mixed −14%.
  - Kimi: decode −13%, mixed −11%. Kimi is also KV-bound in BLIS: 958k KV tokens against 1.18M needed,
    168 preemptions.
- **Gemma d512 attention (now Amendment O).** Reference: H100 "main" rows (8dd9eae) in the vllm-flash-attn
  #223 PR body. Against them, causal 8k prefill is priced 1.7x too high because the motif has no causal
  saving, and decode at 128×8.7k is priced 17% too low. Fixing this helps ITL but worsens tput by 3-4%.
- **Remainder.** About 25% of the rest of the Gemma step is uniformly under-priced. The likely cause is
  sustained-load clocks, which found data does not identify. No term is added for it.

## Next, in order
1. Finish N on `exp/r5-gptdec`: refit and GM1-GM3, then `r5gate.sh` and `score_all.sh`.
2. Start O.
3. Rerun the readiness check, then do the DeepSeek-V4 work (DSV4.1-Flash forward, vLLM MTP at L5,
   DSV4-Pro decode).
4. F2: totals-only prefill/mixed pricing and the step-kind laws.
5. Phase C (host), then Phase E (freeze, held-out once, ROUND5.md).
