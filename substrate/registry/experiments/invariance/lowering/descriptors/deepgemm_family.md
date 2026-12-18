# DeepGEMM-family SM90 block-FP8 GEMMs: execution summary

These notes come from reading the source only. Full descriptors with `ref:file:line` citations:

- `deepgemm_1d2d.yaml`: DeepGEMM `sm90_fp8_gemm_1d2d`, at four refs:
  - a6b593d2 (vLLM 0.25)
  - vllm-project fork e1f418c2 (vLLM 0.30/0.31)
  - sgl-project v0.1.3 (SGLang 0.5.14)
  - sgl-project v0.2.0 (SGLang 0.5.20/0.5.21)
- `flashinfer_fp8_blockscale_sm90.yaml`: FlashInfer `fp8_gemm_kernel` / `fp8_gemm_kernel_swapAB`, v0.6.12 to v0.7.0.post1. Its `deep_gemm/` directory has no diff across these versions.
- `trtllm_fp8_block_scaling.yaml`: TRT-LLM 1.3.0rc20 and rc29.
  - The two tags have no diff in this code.
  - Its code is token-identical to FlashInfer's copy; only the formatting differs.

The DeepGEMM kernel is the same code at all four refs. The only codegen difference: in SGL v0.2.0, `#pragma unroll` is 2 instead of 8 for the 256x128 non-JIT-shaped tile. The two families therefore reduce to two kernels:
- DeepGEMM 1d2d (newer).
- The DeepGEMM-v1 port shared by FlashInfer and TRT-LLM.

## What is common

- **CTA layout.** Each CTA has one TMA warpgroup and one or two math warpgroups. `setmaxnreg` gives 40 registers to the TMA warpgroup and 232 or 248 to the math warpgroups.
- **Grid.** The kernel is persistent, with grid = #SMs (132) and one CTA per SM.
- **Barriers.** Each stage has a full barrier (count 1, plus the transaction bytes) and an empty barrier. The empty barrier counts `multicast × math_warps` arrivals: lane 0 of every math warp arrives.
- **Producer.** A single elected thread issues, per k-block:
  1. wait on the empty barrier
  2. TMA load of A
  3. TMA load of the per-row act scales
  4. TMA load of B
  5. `arrive_and_expect_tx`
- **Weight scales.** They are not loaded per stage. The math threads (except warp 0) fetch them from global memory into shared memory once per tile, then hit a named barrier across all math threads.
- **Per k-block, per math warpgroup:**
  1. `ld.shared` of the B scale(s)
  2. wait on the full barrier
  3. `ld.shared` of the A scales
  4. `wgmma.fence`
  5. 4 × `wgmma m64nBNk32` (e4m3, operands from SMEM)
  6. commit
  7. **`warpgroup_wait<0>`**
  8. empty-arrive (releases the stage)
  9. FP32 promotion: BN/2 FFMA per thread, BM·BN FFMA per tile, plus 2 to 4 FMUL (or BN/4 FMUL in swapAB) for the scale products
- **Ordering inside a warpgroup.** The wait depth is 0, so a warpgroup never has WGMMA in flight while it does promotion. The stage is released *before* promotion.

## Consumer mode and warpgroup drift

Both families are **cooperative** under the schema's terms: two warpgroups split the tile's rows and share each stage's barriers. They are **not lockstep**:

- There is no named barrier inside the k-loop.
- One warpgroup may run ahead of the other. The bound is the producer: it refills stage s for k-block i only after *every* math warp has released k-block i−S. With multicast this includes the peer CTA's warps.
- So the leading warpgroup can be at most S−1 completed k-blocks plus the in-flight one ahead.
- S is 3 to 16 for DeepGEMM and 4 to 8 for FlashInfer/TRT.
- Hard re-synchronisation happens only once per tile, at the scale-load barrier and at the epilogue barrier(s).
- Consequence: while one warpgroup does promotion FMAs, the other can be issuing WGMMAs. In single-warpgroup configs (BLOCK_M ≤ 64) nothing hides the promotion or the barrier waits, and the tensor core idles during them.

## Where they differ

| | DeepGEMM 1d2d | FlashInfer / TRT-LLM port |
|---|---|---|
| BLOCK_M | 16, 32, 64, 128, 256 | 64, 128 |
| Math warpgroups | 1 (BM≤64), 2 | 1 (BM=64), 2 |
| Wave loop | BM=256: 2 waves per warpgroup per k-block, each with its own wait<0>; the stage is released after the 2nd wave | none |
| BM<64 | 1 warpgroup issues m64 (padding rows); only BM·2 threads promote and store | n/a |
| BLOCK_N | 16 to 192, step 16 (with the 1D2D unroll filter) | 16 to 128, step 8 |
| Math registers | 248 (1 warpgroup) / 232 (2 warpgroups) | 232 always |
| Stage ring | continuous across tiles | restarts at stage 0 each tile; the K tail is padded to S slots with dummy barrier round-trips |
| `num_former_iters` | compile-time specialised when cheap | runtime predicate |
| Epilogue store | STSM into swizzled smem; several 2D TMA boxes (one per swizzle atom); `tma_store_wait<0>` **deferred to the next tile's epilogue** | STSM into unswizzled smem; a single TMA store by thread 0 followed **immediately** by `tma_store_wait<0>` |
| Epilogue overlap | the store overlaps the next tile's scale load and whole mainloop; the producer prefetches up to S stages | the store read-out is serialised before the next tile's mainloop (thread 0 joins the next named barrier); only producer prefetch and the other warps' scale `__ldg` overlap |
| Tile order | groups of 8 or 16 M-blocks, m fastest (N-groups when multicast is on A) | groups of 16 N-blocks, n fastest; swapAB: groups of 16 weight blocks, weight block fastest |
| Multicast | on A or B; disabled at runtime per odd group tail | normal: act (A); swapAB: act (B); static, M ≥ 1024 only |
| swapAB | none on SM90 | yes, used for M<32. Act scales are TMA-loaded per stage (BN floats, padded to 128 B). Promotion uses per-column scales. STSM_T writes the transposed store. |
| PDL | `cudaGridDependencySynchronize` (`set_pdl` defaults to off) | none |
| Extra kernels in the call | none when SFA is aligned (the vLLM/SGLang default) | FlashInfer BF16 entry: `scale_1x128_kernel` 1056×256. TRT: quantisation is a separate preceding op. |

Neither family has a pingpong order barrier, split-K or stream-K.

## Undeterminable

- Whether the engines enable PDL for DeepGEMM.
- Whether the SGLang and FlashInfer wheels match the tagged sources.
- In both families, the per-warp ordering between the two warpgroups' WGMMAs at the tensor core. This is hardware arbitration; the source fixes only the bound on drift.
