# Invariant coefficients: breadth pass + refinement round 1 (H200), summary for review

Branch exp/invariant-coefficients, dir substrate/registry/experiments/invariance/.
Status: PAUSED after round 1 at the user's request (2026-12-18).

## The method in one paragraph
Every timed call is lowered from source code into GPU launches described only in hardware terms
(CTAs, tensor/CUDA-core work, HBM/L2 bytes, dependent latency chains, fabric bytes per tier,
host ops). One evaluator prices launches with ONE coefficient set per chip. Kernels, engines and
versions enter only through the lowering, never through coefficients. Coefficients have physical
hard bounds; a coefficient at a bound, or bias shared across families, means missing structure,
fixed in the lowering from code, never with a fudge factor. FPM step data is sealed as the final
hold-out (GATES amendment 5).

## Coefficients: 24 for all of H200 (breadth/launch.py THETA)
Tensor efficiency bf16/fp8/tf32 and the mma.sync path; CUDA-core; SFU; HBM efficiency, per-SM
bandwidth cap, L2 bandwidth, memory latency, on-chip dependent step; per-CTA-wave cost, launch,
eager host, framework op; NVLink bandwidth + round trip, NVLS, NIC bandwidth + round trip, PCIe
bandwidth + round trip, per-SM injection rate; overlap sharpness.

## Data
AISimulate @ 8ae6b658, H200, all 31 op tables, 189 kernel families (sampled 37k rows per fit).
Noise floor per family from identical-code collection pairs (GATES amendment 4): ~1-2%.

## Results (median |relative error| per family; S2 = unseen family, no refit)
| fit | all in | all S2 | gemm | attention | mla | linear | moe | sparse | comm/quant | tau |
|---|---|---|---|---|---|---|---|---|---|---|
| breadth (b1-light) | 21.3% | 24.0% | 17.3 | 35.0 | 17.8 | 17.5 | 22.7 | 27.9 | 20.9 | 0.44 |
| round 1, all 7 groups (r1-light) | 21.7% | 23.8% | 19.7 | 31.4 | 16.7 | 17.8 | 22.8 | 27.1 | 20.6 | 0.54 |
| round 1, without comm/quant (r1-nocomm) | 21.0% | 22.8% | 12.7 | 28.3 | 16.6 | 15.6 | 26.2 | 25.7 | - | 0.37 |
GEMM-only fit after round 1: 11.6% in, 17.6% S2 (breadth 13.4 / 20.3).

## What the numbers say
1. Invariance holds so far: unseen families predicted about as well as fitted ones (S2/in 1.03).
2. Accuracy is far from the floor (~21% vs ~1.3%); 11/189 families within 2x of it.
3. Round 1 fixed real, code-cited structure (examples below), and per-family errors fell where it
   landed; the JOINT headline barely moved because the comm/quant group holds measurements that
   are not kernel durations (SGLang computescale is a dynamic-minus-static difference; wideep
   mlp has no collector; eager all-reduce host time). With robust loss they still pull shared
   coefficients: removing that group returns GEMM to 12.7% and tau to 0.37. Those rows must be
   excluded or modelled correctly before any joint number is meaningful.
4. eps_mma2 sits at its upper bound (mma.sync as fast as wgmma) in the joint fit: some family
   lowered as mma.sync is mislowered or another term is wrong. Open item.

## Round 1 changes (each cited in the LOWER_*.md "Round 1" sections, ITERATIONS.md)
- GEMM: promotion overlap and wgmma drain per descriptor; TMA multicast; Inductor quant kernel;
  protocol L2 residency; Triton synchronous scale loads. Triton block fp8 26% -> 14%.
- Attention: Triton MMA version from Triton's own rule; context Triton 3-4x -> 1.0-1.15x.
- MoE: FlashInfer CUTLASS untuned default tactic 3.4x -> 1.6x; vLLM 0.19 "marlin" rows are a
  different kernel pair from an older collector.
- MLA: PyTorch fp8->bf16 cast is a scalar software-decode kernel; recovered the wideep collector.
- Evaluator: latency chains hidden by resident CTAs, not multiplied by them.
- Not done this round: sparse attention structure; comm/quant (partial edit parked at
  ~/.cache/blis-invariance/comm_r1_partial.patch, not applied).

## Open items, in priority order
1. Lowering-source audit (AUDIT.md): lower from the collector@commit and installed versions that
   produced the data. Round 1 found five mismatches.
2. Exclude or correctly model non-kernel measurements (comm/quant group) and re-run.
3. Sparse attention round 1 (side streams in SGLang DSA/DSV4 decode, module composition).
4. eps_mma2 at bound; cuBLAS selection gap; CUTLASS blockwise -24% unexplained.
5. Later phases: data ingestion (sources.yaml), cluster coefficients (PD, KV tiering, host),
   contention model for concurrent streams, then the sealed FPM step check.

Reproduce: OMP_NUM_THREADS=4 $BLIS_INV_CACHE/venv/bin/python breadth/run_breadth.py
  --per-family 300 --forms waves --folds 3 --starts 1 --tag r1-light ; breadth/summarize.py
