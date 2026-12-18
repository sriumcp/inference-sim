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
