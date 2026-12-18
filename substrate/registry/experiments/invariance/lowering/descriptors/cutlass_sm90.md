# CUTLASS 3.x sm90 FP8 GEMM schedules: what one k-block does (vLLM, sgl-kernel, H200)

Everything here comes from reading source. Nothing was compiled or timed. Each statement is cited in the YAML files next to this one:

- `cutlass_sm90_KernelTmaWarpSpecializedFP8FastAccum.yaml` (non-persistent)
- `cutlass_sm90_KernelTmaWarpSpecializedPingpongFP8FastAccum.yaml`
- `cutlass_sm90_KernelTmaWarpSpecializedCooperativeFP8FastAccum.yaml`
- `cutlass_sm90_KernelTmaWarpSpecializedCooperativeFP8BlockScaledAccum.yaml`
- `cutlass_sm90_KernelTmaWarpSpecializedPingpongFP8BlockScaledAccum.yaml`
- `cutlass_sm90_ScaledEpilogue_TmaWarpSpecialized.yaml`

## Pinned CUTLASS

| Consumer | CUTLASS | Source |
|---|---|---|
| vLLM v0.24.0 / v0.25.0 | v4.4.2 | `CMakeLists.txt:407` / `:429` |
| vLLM v0.30.0 / v0.31.0 | v4.7.1 | `CMakeLists.txt:487` |
| sgl-kernel 0.4.4 (sglang `3e97c9239f`) | `57e3cfb47a2d` (= v4.1.0-39, before v4.2.0) | `sgl-kernel/CMakeLists.txt:52` |
| sgl-kernel 0.4.7 (sglang `4358a1617c`) | `57e3cfb47a2d` (unchanged) | `python/sglang/kernels/aot/CMakeLists.txt:53` |

**v4.4.2 → v4.7.1.** No sm90 execution change in any file on these paths:
- The blockwise mainloop, the plain SS mainloop, `fp8_accumulation.hpp`, `sm90_pipeline.hpp`, the tile-scheduler params and the GMMA builder are byte-identical.
- The pingpong and cooperative kernels only gained three things: a `hw_info` copy, a `can_implement(args, hw_info)` signature, and an `if constexpr (IsSm120Family)` overload of `mma()`. Lines after about L803 shift by 3 in pingpong and by 3–17 in cooperative.
- The epilogue changed one whitespace line.

**57e3cfb (sgl) → v4.4.2.** Four changes:
1. The GDC hint in pingpong and cooperative is no longer behind `#ifdef CUTLASS_ENABLE_GDC_FOR_SM90`. sgl defines that macro, so sgl behaves the same.
2. The TMA epilogue moved `store_pipeline.producer_acquire`. This changes nothing for the ScaledEpilogue (`ReuseSmemC=true`). It only matters when C is void.
3. The FP8 slow-accum mainloop (not used here) changed its promote signature.
4. The blockwise mainloop was rewritten. In 57e3cfb the stage is released one k-block later, and there is no `NumSplitsM` loop.

## Which schedule runs where

**vLLM, per-token FP8.** Same table in all four releases:
- M ≤ 64 (swap-AB): non-persistent WS FastAccum.
  - 64x16x256 tile, cluster 1x2, 1x1 or 1x4.
  - 64x64x256 tile, cluster 1x1.
- M in (64, 128]: Pingpong, 64x128x128, cluster 2x1.
- M ≥ 8192 and K ≥ 6144: Cooperative, 256x128x128, cluster 2x1.
- Otherwise: Pingpong, 128x128x128, cluster 2x1.

**vLLM, block FP8.**
- M % 4 == 0: Cooperative BlockScaledAccum, 128x128x128, cluster 1x2, scale granularity 1x128x128.
- Otherwise (swap-AB): Pingpong BlockScaledAccum, 128x16x128, cluster 1x1.

**sgl-kernel 0.4.4 / 0.4.7, per-token FP8.**
- Non-persistent WS: 64x16x256, 64x32x256, 64x64x256.
- Pingpong: 128x128x128 c2x1, 64x128x128 c2x1, 64x64x128 c1x1.
- **No Cooperative.**

**sgl-kernel blockwise.**
- 0.4.4: CooperativeFP8Blockwise at 57e3cfb, 128x128x128, cluster 1x2. It uses stream-K when K > 3N. The stream-K reduction was not lowered.
- 0.4.7: no CUTLASS sm90 dense blockwise GEMM.

## Centrepiece: consumer sequence per k-block

Notation:
- `F(s)` = `consumer_wait` on the full barrier of stage s.
- `A` = `warpgroup_arrive` (wgmma.fence).
- `G×n` = n `wgmma.mma_async` instructions.
- `C` = `commit_group`.
- `W(N)` = `warpgroup_wait<N>`.
- `R(s)` = `consumer_release`, an arrive on the empty barrier. Under multicast it also arrives on the peer CTAs.

### A. FastAccum: plain SS mainloop, shared by non-persistent, Pingpong and Cooperative

Source: `sm90_mma_tma_gmma_ss_warpspecialized.hpp`, lines 478–576 at v4.4.2, v4.7.1 and 57e3cfb.

```
k=0      : F(s0) A G×n[ScaleOut::Zero first] C                      (no wait, no release)
k=t>=1   : F(st) A G×n C W(1) R(s{t-1})                              K_PIPE_MMAS=1 (:264, :547, :551)
mma_tail : W(0) R(s_last)                                            (:571-574)
```

- One batch of wgmma is always in flight across the k-block boundary. A stage is released one k-block late.
- There is no FP32 promotion: the FastAccum builder routes to this mainloop.
- n (instruction `MMA_64xBNx32_F32E4M3E4M3_SS_TN`):

  | Tile and schedule | n |
  |---|---|
  | 64x16x256, 64x32x256, 64x64x256 (WS) | 8 |
  | 128x128x128 Pingpong (per WG) | 8 |
  | 64x128x128 and 64x64x128 Pingpong | 4 |
  | 256x128x128 Cooperative (per WG, each WG owns 128 rows) | 8 |

Each schedule wraps the mainloop differently:

**Non-persistent WS.**
- One consumer WG and one CTA per tile.
- No `setmaxnreg`. Launch bounds are (256, 1).
- In practice 1 CTA per SM, because the auto stage count fills shared memory.

**Pingpong.**
- Two consumer WGs, each on its own tile. They share one stage ring.
- Registers: producer `setmaxnreg.dec` 40, consumers `setmaxnreg.inc` 232.
- The `OrderedSequenceBarrier<2,2>` gives this order:

  ```
  wait(ML) → mma() → arrive(ML) → mma_tail → wait(EPI) → store+store_tail → arrive(EPI)
  ```

- Mainloop vs mainloop is mutually exclusive. The exception is that WG a's last committed batch (`W(1)` leaves one) may still run when WG b issues.
- Epilogue vs epilogue is mutually exclusive, including the TMA-store drain.
- Epilogue(a) overlaps mainloop(b).
- With a persistent grid G = min(132, tiles) and per-WG stride 2G: if tiles ≤ G, WG1 has nothing to do and there is no ping-pong.

**Cooperative.**
- Two WGs split one tile along M (AtomLayout 2x1x1). Both consume the same stage.
- The empty barrier needs arrivals from both WGs, and from the multicast peer CTA.
- There is no named barrier in the mainloop.
- Registers: 40 / 232.

### B. BlockScaledAccum: blockwise mainloop, v4.4.2 = v4.7.1

Source: `sm90_mma_tma_gmma_ss_warpspecialized_fp8_blockwise_scaling.hpp`, lines 885–1076.

```
k=t (every k-block, incl. first):
  F(st)
  LDS SFB(st) ; LDS SFA(st)                      (:896, :904)
  ScaleOut::Zero                                 (:912-915)  accum_temp restarts every k-block
  A G×n C                                        (:918-926)  into accum_temp
  FMUL scale_a*scale_b on the distinct scale regs (:931-948) overlaps the running wgmma
  W(0)                                           (:950)
  R(st)                                          (:951-955)  no lag
  PROMOTE: accum[i] += accum_temp[i] * scale[i]  (:957-969 → fp8_accumulation.hpp:247-255, 94-105)
mma_tail: empty                                   (:1080-1082)
```

- **Placement.** The promotion runs strictly after `warpgroup_wait<0>` and after the stage release. The next k-block's wgmma issues only after the promote. This WG has no wgmma in flight during the promote.
- **Promotion interval.** `ScalePromotionInterval = ScaleGranularityK / MMA_K = 128/32 = 4`, which is the number of k32 steps in one BK=128 block (:130). So promotion happens every k-block, the `!= 4` counting path is compiled out, and there is no residue step.
- **Cost per k-block**, from the per-thread fragment layout:

  | | Cooperative 128x128 (vLLM, no swap) | Pingpong 128x16 (vLLM, swap) |
  |---|---|---|
  | wgmma per WG | 4 × m64n128k32 | 8 × m64n16k32 |
  | FFMA per thread | 64 (16384 per tile) | 16 (2048 per tile) |
  | FMUL per thread | 2 | 4 |
  | Distinct LDS per thread | 2 SFA + 1 SFB | 1 SFA + 4 SFB |
  | Scale loads by the producer | SFA by TMA (512 B, in the expect_tx); SFB by cp.async from warp 3 (4 B) | both by cp.async from warp 3 (4 B + 64 B) |
  | Stages (hand-derived) | 6 | 12 |

- In Pingpong-blockwise, `W(0)` runs every k-block. So the order-barrier arrive happens with no wgmma in flight, and the two WGs' tensor-core work never overlaps.
- In Cooperative-blockwise, both WGs promote in the same phase. The tensor-core gap per k-block (drain, release, FFMA, wait, LDS) is filled only by skew between the WGs.
- **sgl 0.4.4 at 57e3cfb** (`cutlass@57e3cfb47a2d:include/cutlass/gemm/collective/sm90_mma_tma_gmma_ss_warpspecialized_fp8_blockwise_scaling.hpp:845-976`): the same order, wgmma → commit → FMUL → `W(0)` → promote. The difference is that `R` releases the *previous* stage (one k-block lag), and the first k-block does not release.

## Epilogue (item 5)

**ScaledEpilogue.** vLLM and sgl use the same tree:

```
D = cvt_bf16( scaleA[row] * ( scaleB[col] * acc ) )
```

- Scale B (one per column) goes from global to shared memory, followed by a NamedBarrier. Scale A (one per row) goes from global memory straight to registers.
- Per element: 2 FMUL and 1 convert.
- Then STSM, `fence.proxy.async`, a NamedBarrier, a TMA store by warp 0, `commit_group`, and `wait_group.read<StagesD-1>` (`always_wait`).
- C = D type, so `ReuseSmemC=true` and `DelayTmaStore=false`.
- The producer epilogue-load warp is idle.

**Blockwise.** It uses LinearCombination with C void, so `DelayTmaStore=true` and `ReuseSmemC=false`.

Does the epilogue of tile i overlap the mainloop of tile i+1?

| Schedule | Epilogue math vs next mainloop math | Producer prefetch during epilogue | TMA-store drain |
|---|---|---|---|
| WS non-persistent | n/a (one tile per CTA, 1 CTA per SM) | n/a | store_tail before exit |
| Pingpong (FastAccum and blockwise) | **yes**: the other WG's mainloop | yes | per tile, before the epilogue-slot arrive |
| Cooperative (FastAccum and blockwise) | **no**: both WGs are in the epilogue | yes (up to Stages k-blocks) | only once, at kernel end |

## Scheduler (PersistentScheduler → PersistentTileSchedulerSm90, static)

- **Grid.**
  - Cluster size 1: min(sm_count, tiles).
  - Cluster > 1 with `max_active_clusters=0`: the GPC heuristic, 18 SMs per GPC, which gives 132 CTAs on 132 SMs for cluster 2.
  - vLLM passes a default `hw_info`, and the SM count is queried. sgl sets `sm_count` itself.
- **Raster:** Heuristic. AlongM if tiles_n > tiles_m, otherwise AlongN.
- **Swizzle:** 1 (none).
- **Extras:** no workspace, no extra kernels, no split-K or stream-K. The exception is sgl 0.4.4 blockwise, which uses stream-K when K > 3N; that path was not lowered.

## Not determinable from source

- Register counts for non-persistent WS. There is no `setmaxnreg`, so the compiler chooses them.
- Whether the β·C node is elided for a void C in the blockwise LinearCombination.
- Cross-lane redundancy of the scale-A `ld.global`.
- Exact stage counts. They are hand-evaluated from the cited formulas and match `lowering/vllm_fp8_linear.py`, but were not compiler-checked.
