# Round 3: leverage ledger

This ledger ranks the open accuracy and speed items. Each item names the error or wall time it should remove,
its owner, and the gate it serves (GATES.md amendment 7). A refit happens once per integration
step, from a frozen snapshot. Before that, an agent reports at fixed theta only.

## Accuracy, ranked by expected share of the gap to the noise floor

| # | Item | Removes | Gate | Owner | Status |
|---|---|---|---|---|---|
| A1 | Graph-replay pricing (t_drv per replay plus per-node dispatch) and an aggregate L2 cap, both in launch.py | The shared t_launch distortion: comm small AR, linear conv, TRT HCA, every small graph kernel | K1, K2 | comm agent | running |
| A2 | Unify compose.py with stepmodel recipes (step/shared.py) | e2e is missing every FPM fix (CPU floor, symm-mem AR, router, q quant); ratio 0.45-1.62 | S1, S2, E1 | FPM agent | running |
| A3 | Registers for JIT/Triton kernels, via CI compile | Triton MoE 1.1-1.3x, Triton hd256 2.6-3.3x, Triton linear, Inductor quant | K1, S2 | CI agent | running |
| A4 | FlashInfer CUTLASS and DeepGEMM grouped MoE at large M | 1.29x and 0.79x on the FPM tep and MiniMax backends, so prefill | S2, E1 TTFT | MoE agent | running |
| A5 | KV capacity: BLIS ports vLLM's formula exactly but charges 0 for post-snapshot growth (workspaces, NCCL lazy buffers) in 127/142 dev cells, so its budget is too high. Fix by measuring it from server logs (vLLM 'GPU KV cache size'); diagnostic variant pins the logged figure. Second-wave TTFT not found in code; per-request data and logs needed | KV capacity in every e2e cell; Qwen3.5 TTFT -98% | E1 | config-audit agent | running |
| A6 | Recipe bugs: M3 capture size, DSV4 v0.21 mixed steps, capture-size list in scenarios | M3 ITL +80-116%, DSV4 throughput +141% | E1 | FPM agent | running |
| A7 | Per-SM L2 rate (amendment-8 case) | CUTLASS block-scaled swap 1.4-1.6x | K1 | register agent | running |
| A8 | Sparse pass 2 (unreached families, TRT FlashMLA 2.3x) | sparse, 24% of budget | K1 | sparse agent | running |
| A9 | MLA group, KDA, Mamba2 token-major, _g_conv | mla, 10% of budget, and linear tails | K1 | linear agent | running |
| A10 | mhc TileLang, DeepEP, NCCL tuning | the comm_misc tail | K1 | comm agent (after A1) | queued |
| A11 | Host/admission TTFT (MiniMax TP8 20-35 ms) and the tep4 35 ms CPU gap | e2e TTFT, FPM prefill | S2, E1 | after A2 | queued |
| A12 | Stratified sampling (few-CTA rows, single-wave rows) in the combined refit | weak lat, bw_sm, t_drv | K3 | register agent | ready |
| A13 | Combined refit (waves+physical vs physical-safe), choose by S2, then rescore FPM and e2e dev | the integration step | all | main | after A1-A4 |

## Speed, ranked by e2e wall time

| # | Item | Target | Owner | Status |
|---|---|---|---|---|
| S1 | Pure-Go step IR: tables over T, attention as aggregates times precomputed matrices, flags not env | hook e2e at most baseline, <1 us/step | step-model agent | running |
| S2 | BLIS engine speed: profile, exact hot-path fixes, decode macro-stepping (affine regimes) | >=10x baseline e2e, byte-identical | sim-speed agent (own branch) | running |
| S3 | Prefix-consistent MoE draws (approved; ITERATIONS.md entry before scoring) | MoE table build from hours to seconds | step-model agent | running |
| S4 | Lowering cache and loop.py | theta-only refit loop in seconds | done | done |

## Rules for every item

- Structure comes from code at the version that ran; prices come only from theta.
- A new coefficient needs amendment 8.
- Held-out e2e and sealed FPM data stay closed until development converges.
- Speed changes must stay exact.
- Commit and push to the fork after each integration step, after the name scan.
