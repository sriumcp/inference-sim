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
  its tuner (`src/tuning/*`), so the 2.30.7 selector in `substrate/kernel/libsel/nccl` is not
  SGLang's.
- **FA3.** FA3 comes from the Hugging Face kernel hub at revision `v1`, which is a branch, not a
  commit. Its row names the revision and is estimated.
- **Marlin MoE.** `moe_runner_backend marlin` runs `fused_marlin_moe`, a Triton kernel in the
  tree, so the Triton MoE group covers it.
- **Refused builds.** SGLang refuses to build `fa3` off SM8x/SM9x, `trtllm_mha` on an MLA model
  and `trtllm_mla` on a model without MLA (inference-sim/inference-sim#3168). No kernel runs for
  those, and the selection law skips them.
- **Parsing.** Files that use syntax newer than the interpreter (`match`) are read line by line for
  their Triton decorators.
