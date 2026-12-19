# Attribution of the e2e dev residual (hook-dev-r8a, theta r8a physical-safe @ c3859b7e4)

Experiment-only. Development cells only. Numbers from score-dev-r8a.md and its per-cell json (not committed).

## Gate
E1 (median |err| <= 10% per primary metric, each source) is NOT met on dev, and the hook is worse than BLIS-baseline on
InferenceX TTFT (33.6% vs 12.7%), TPOT (13.8% vs 7.5%) and tput/GPU (17.3% vs 7.3%); ITL ties (9.9% vs 9.9%).
On vLLM CI the hook is better on ITL (15.1% vs 22.3%) and TPOT (9.3% vs 20.2%), worse on tput (40.0% vs 16.1%).
The hook refuses dp > 1: the 11 DP cells are baseline-only, and 7 cells (six minimax-m3 8k, one kimi 0.22.0 8k) were
unfinished when the round closed (18 baseline-only in all).

## Largest residual: TTFT -32% (InferenceX), gpt-oss worst (-36%), minimax-m3 -46%
1. It is step pricing of prefill-bearing steps, not queueing or KV capacity. At concurrency 4 nothing queues and TTFT is
   the prefill steps themselves; the hook is still low while BLIS-baseline is right (measured / hook / baseline, ms):
   gpt-oss tp1 1k 84/54/79, tp1 8k 353/182/327, tp4 8k (0.22.0) 157/94/142, tp8 8k 127/76/100.
   The prefill-bearing step is about 0.55-0.65x measured.
2. The same steps explain TPOT -12% and tput +15% with ITL near 0: in every gpt-oss group TPOT bias is 5-15 points
   below ITL bias (e.g. tp1 8k ITL +1..+4%, TPOT -16..-17%). The difference between TPOT and the pooled ITL is the
   decode requests' time in mixed prefill+decode steps, so those steps are under-priced; pure decode is about right.
3. Where the eager host is priced the error vanishes: DSV4 v0.21.0 (prefill and mixed steps run eager; the recipe
   counts their Python host work) is TTFT +5%, ITL +8%, tput -5%, 8k c128 within 4% on every metric. DSV4 v0.25.1
   (same model, the recipe prices no eager host work) is TTFT -60%, tput +61%.

Next driver: the host side of prefill/mixed steps (the per-step CPU work the non-eager recipes omit, and inter-step
gaps) on gpt-oss and minimax-m3, before prefill GEMM/attention coefficients; the DSV4 0.21 vs 0.25.1 pair is the
controlled evidence.

## DSV4 "1.35 s per 512-token prefill"
Not reproduced at c3859b7e4: the Python step model and the Go IR (parity 4e-16) price [[512,0]] at 228 ms (v0.21.0,
eager, host-bound: 3599 launches) and 73 ms (v0.25.1), against ~230 ms per chunk measured. 1.36 s is the 8k c1 cell's
summed prefill over 15 chunks in diagnose-dev-r2.md (section 5 table). No fix was made.
