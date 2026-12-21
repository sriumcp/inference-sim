# SGLang kernel coverage (layered cost model)

`../kernel_impls_layered.json` lists every kernel the pinned SGLang (c4af57ff) can launch on H200
(sm_90a) and B200 (sm_100a), one row per (selection, library, variant, architecture). No run reads
it. The vLLM generator writes it from `coverage.json`:

```bash
C=~/.cache/blis-invariance
python3 -I engines/vllm/kernels/gen_kernel_impls.py coverage <sglang checkout at c4af57ff> \
  --coverage engines/sglang/kernels/coverage.json --facts substrate/registry/kernelfacts \
  --source flashinfer=$C/src-flashinfer/repo \
  --out engines/sglang/kernel_impls_layered.json --names engines/sglang/kernels/triton_names.json.gz [--check]
```

The FlashInfer checkout must hold v0.7.4 (77039051). The generator refuses a checkout that is not
the pin or is dirty.

Each row has a hash basis:

- **Binary** rows are cited either to kernel facts (`substrate/registry/kernelfacts`) or to the
  sha256 of their wheel:
  - kernel facts: sglang-kernel 0.4.11, cuBLAS 13.1.1.3 and NCCL 2.31.2;
  - wheel sha256: flashinfer-cubin, sgl-flash-mla, sgl-deep-gemm, sgl-deep-ep and torch.
- **Source** rows hash the tree objects of their paths. They are FlashInfer's JIT sources at
  v0.7.4 and SGLang's own JIT CUDA, CuTe DSL and Triton code.
- **Estimated** rows run code compiled at run time, so their resources come from rules, not
  binaries.

The selection laws are in `../kernel_coverage_test.go`. SGLang records no kernel names at the pin,
so no kernel-name law applies. Instead, the selections are held to:

- every backend the oracle's server-args cases resolve on SM90 and SM100;
- the backends SGLang's logs name near the pin.

Notes:

- **NCCL.** The release image runs NCCL 2.31.2, not torch's 2.30.7. `docker/Dockerfile:23,531-535`
  reinstalls it, and SGLang CI logs near the pin print `using nccl==2.31.2`. NCCL 2.31 rewrote
  its tuner (`src/tuning/*`). `substrate/kernel/libsel/nccl` ports both, and SGLang's layered
  dispatch selects with `Version2312` (`cmd/sglang_layered.go`, `ncclsel.RuleAt`).
- **FA3.** FA3 comes from the Hugging Face kernel hub at revision `v1`, which is a branch, not a
  commit. Its row names the revision and is estimated.
- **Marlin MoE and the custom all-reduce.** `moe_runner_backend marlin`, and `auto` on WNA16 experts
  on sm90, runs `fused_marlin_moe`. Its GEMM is the in-tree JIT CUDA `moe_wna16_marlin_gemm`
  (`fused_marlin_moe.py:23`) and its top-k sum is sglang-kernel's `moe_sum_reduce` (`:17`). The CUDA
  custom all-reduce is the JIT v2 (`custom_all_reduce.py:385-410`, on by default). The `jit.csrc`
  row covers both; issue #3176 records that the table once had them on the Triton and
  sglang-kernel rows.
- **Refused builds.** SGLang refuses to build `fa3` off SM8x/SM9x, `trtllm_mha` on an MLA model
  and `trtllm_mla` on a model without MLA (inference-sim/inference-sim#3168). No kernel runs for
  those, and the selection law skips them.
- **Parsing.** Files that use syntax newer than the interpreter (`match`) are read line by line for
  their Triton decorators.

## Layered lowering (EXPERIMENTAL, DESIGN_R4 Layer 4-6)

`kernels/dispatch` holds SGLang's Layer 4 rules, and `lower/forward.go` and `lower/host.go` hold
Layer 6. Only Kimi-K2.5 on sm_9x is lowered (fa3, page size 1, bf16 KV, no PP/CP), at tensor
parallelism alone or with attention data parallelism over every rank (attention TP 1, the MLP
tensor-parallel over the gathered rows, no all-to-all, no DP lm_head).
Every other deployment is refused naming Layer 6. Approximations, each priced on the nearest
motif:

- The small-M JIT GEMMs (`dsv3_fused_a_gemm`, `tiny_gemm_bf16` at 16 tokens or fewer) are priced
  on cuBLAS.
- `route_warp` (`moe_fused_gate`, 256 threads) is priced on the grouped-top-k motif.
- The custom all-reduce v2's `1shot_push` and `2shot_pull` are priced as the one-stage and
  two-stage custom all-reduce. Its multicast form depends on the process's multicast lease, which
  code cannot read.
- FlashInfer's fused all-reduce for the embedding is priced as the custom all-reduce.
- The Triton multimem logits all-gather is priced as NCCL.
- The fused AR+norm picks one-shot or two-shot by FlashInfer's own heuristic
  (`trtllm_ar.py:717-730,854-872@v0.7.4`). The two-shot Lamport form is the motif's `AlgoTwoShot`.
- Marlin's registers per thread are an estimate (201). sgl-flash-attn3 `v1` is assumed to be the
  FA3 hopper code.
- Not priced:
  - the aten add that merges routed and shared outputs;
  - the prefill logits-row preparation launches;
  - the eager break's zero-fill.
- The shared expert's side stream is keyed on token count, not on launch mode.
- Input preparation reuses vLLM's 4-launch form; SGLang runs about 7.
- Attention data parallelism:
  - the gather's mode: a piecewise (prefill-graph) step runs MAX_LEN; a graphed decode runs SUM_LEN
    while no rank is idle and the summed buffer fits the custom all-reduce's 16 MiB, else MAX_LEN
    (`_decode_sum_len_fits_custom_all_reduce`); an eager step and the logits run SUM_LEN (an eager
    decode's cost rule is not lowered);
  - the head gathers n x this rank's requests as the sampled rows (SGLang sums each rank's real
    count);
  - the group's rows are re-rounded to the decode capture buckets (a no-op where they are n x a
    bucket);
  - the scheduler's per-iteration gloo all-gather of the ranks' batch sizes is not counted;
  - an idle rank's dummy rows (one fabricated input, routed unmasked on CUDA) route as one top-k
    pattern (`Batch.GroupAlikeTokens`, `moe.Routing.A`, read by the Marlin motif); an active rank's
    own pad rows, which carry stale ids, route as independent tokens.
- Host actions come from `substrate/registry/experiments/invariance/attrib/host_counts_l6_sglang.json`.
  `HostActions` carries one set: the decode set, with result processing folded into the chain
  (one scheduler thread runs both). This leaves a prefill step's chain short by about
  {70 ops, -95 views, 419 frames} per step and {15, 12, 202} per request.
