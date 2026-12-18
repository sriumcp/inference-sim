# Kernel execution descriptor (one per kernel variant/config), lowered from source

Every field must cite repo@ref:file:line. Unknown -> "undeterminable" with reason; never guess.

kernel: name and source ref
cta:
  producer_warps: count and role (TMA load warp, scale-load warp, scheduler warp)
  consumer_warpgroups: n
  consumer_mode: independent | cooperative | pingpong | single
    independent  = each WG runs its own full k-loop on its own rows, no per-k-block sync with the others
    cooperative  = WGs split one tile and synchronise per k-block (shared stage barrier / named barrier)
    pingpong     = WGs own alternate tiles; an order barrier makes one WG's mainloop alternate with the other's (state exactly which phases are mutually exclusive)
  registers_per_thread (per role, if setmaxnreg is used), threads_per_cta, smem_bytes (formula)
  occupancy_limit: launch_bounds min blocks / persistent -> CTAs per SM
pipeline:
  stages (formula), stage_bytes per operand (A, B, scale_A, scale_B), multicast (which operand, cluster dims)
  producer_sequence per k-block: ordered list of [op, operand, bytes, barrier]
  consumer_sequence per k-block, per WG: ordered list of
    {op: wait_full | wgmma | commit | warpgroup_wait(N) | promote_fp32(flops per thread / per tile) | ld_shared(bytes) | release_stage | named_barrier(id, participants) | other}
    with the instruction shape (m64nNk32 etc.), how many wgmma per k-block, and the exact N in warpgroup_wait<N>
  where the stage is released relative to wgmma completion
  k-block size and how the loop handles the K tail
epilogue (per output tile):
  ops in order: accumulator scaling (flops), conversions, smem store (bytes), TMA store / st.global (bytes), barriers
  overlap: what the epilogue can overlap with (other WG mainloop in pingpong; producer prefetch of next tile; async TMA store drained when?)
scheduler:
  persistent (grid formula) or one CTA per tile; tile order / raster / swizzle; how split-K or stream-K partial tiles are reduced (extra kernel? in-kernel fixup? bytes)
extra_kernels inside the timed call: name, grid, bytes, flops
