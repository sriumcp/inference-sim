# LOWER_linear: linear-attention group (GDN, Mamba2, KDA), H200

Code: `lower_linear.py` (`TABLES` = linear_attention/gdn, linear_attention/mamba2, kda/kda). Each section
lists, per (table, kernel_source), the kernels the timed call runs, how grid, tile and split are chosen and where
that choice is cited, the timing protocol, and which fields are guessed (guessed=1 rows). Nothing here is fitted.

Self-check (prior coefficients, `waves` form):
- **Coverage and numerics:** every row of all three tables has at least 1 launch, and every numeric field is finite.
  - gdn: 60424 rows, 196k launches.
  - mamba2: 2035 rows, 4.5k launches.
  - kda: 4229 rows, 24k launches.
- **Ratio tables:** measured/predicted is in each section.

Dependency outside breadth/: `_m2_occ` imports `occupancy.py` (sm_90 port of cuda_occupancy.h) from
`$LOWERING_DIR` (default: the session scratchpad `lowering/`).

## linear_attention/gdn (Qwen3.5 Gated DeltaNet), 60424 rows, 7 collections, 9 kernel sources

Code: `_g_*` helpers and `gdn(df)` in lower_linear.py. head_k_dim = head_v_dim = 128 and d_conv = 4 in
every row. Hk = num_k_heads, Hv = num_v_heads, T = batch*seq_len, conv_dim = (2*Hk+Hv)*128.

Abbreviations: V24/V25/V30 = vllm @v0.24.0/v0.25.0/v0.30.0; S14/S21 = sglang @v0.5.14/v0.5.21;
T20/T29 = TensorRT-LLM @v1.3.0rc20/rc29; FI12/FI13/FI18 = flashinfer @v0.6.12/v0.6.13/v0.6.18;
COL = AISimulate collector @8ae6b658 `collector/{vllm,sglang,trtllm}/collect_gdn.py`.
FlashInfer pins: V24 `docker/versions.json` FLASHINFER_VERSION 0.6.12; V25 0.6.13; V30 0.6.18.post1
(read at the v0.6.18 tag); S21 `python/pyproject.toml` flashinfer_python 0.6.18; T29 `requirements.txt`
flashinfer-python==0.6.18. The FLA kernels are vendored in each engine (no separate FLA pin): S14
`python/sglang/srt/layers/attention/fla/`, T20 `tensorrt_llm/_torch/modules/fla/`, V24/V25
`vllm/model_executor/layers/fla/ops/`, V30 `vllm/third_party/flash_linear_attention/ops/`.

### Timing protocol

- **vLLM and SGLang 0.5.14.** These call `benchmark_with_power(..., repeat_n=10)` with the default CUDA graph.
  That is 10 calls captured in one graph, and the latency is per call (COL vllm:265-273, 387-392, 489-494, 578-583;
  sglang:320-325, 353-358, 568-573, 614-619). So `graph=1`.
- **TRT-LLM rc20.** This uses `repeat_n=1, allow_graph_fail=True`, so each graph replay holds one call (COL trtllm:215-247,
  450-498), which is also `graph=1`. The per-replay graph-launch cost is in every rc20/rc29 row. This explains why the
  rc20/rc29 rows have a 4-5 µs floor where vLLM/SGLang have about 2 µs, and the schema has no per-graph field.
- **No L2 flush between replays.** Small shapes run L2-warm.
- **Collector for three collections is not in this checkout.** That is S21, T29 and V30's collector_ref. The FlashInfer
  sources `flashinfer_chunk_gated_delta_rule` (S21), `fused_qkvzba_causal_conv1d_update_contiguous` (S21),
  `chunk_gated_delta_rule_flashinfer` (T29) and `fused_sigmoid_gating_delta_rule_update_flashinfer` (T29) are
  therefore lowered from the serving code path, with `guessed=1`.
- **Assumptions for those collections.** I took the same graph protocol, contiguous inputs, and an fp32 state pool
  for S21 / a bf16 pool for T29. T29 requires a bf16 pool for the FlashInfer decode (T29
  `fla/fused_sigmoid_gating_recurrent.py:205-237`).
- **Data supports two of these choices.** The T20 and T29 conv rows are flat in num_v_heads, so both convolve the
  key channels only. The V30 and S21 conv rows match V24 at small shapes.

### Per kernel source

| kernel_source | collections | kernels (in order) | grid / CTA / work | citation | guessed |
|---|---|---|---|---|---|
| causal_conv1d_fn | vllm (3) | Triton `_causal_conv1d_fwd_kernel` over packed QKV (channel-last view). The collector passes `metadata`, so no host/D2H path. | grid (B*ceil(L/8), ceil(conv_dim/256)); BLOCK_M=8 tokens x BLOCK_N=256 ch, 4 warps, num_stages=2; serial 8-token loop per program | V24 `vllm/model_executor/layers/mamba/ops/causal_conv1d.py:576,651-655,739-743`; COL vllm:203-262 | occ 8 (regs) |
| causal_conv1d_fn | sglang 0.5.14, 0.5.21 | Same Triton kernel family. The dispatcher picks Triton because x is a transposed view and `seq_lens_cpu` is passed. | grid (B, ceil(maxL/8), ceil(dim/256)) | S14 `srt/layers/attention/mamba/causal_conv1d.py:74-88`, `causal_conv1d_triton.py:506-554`; S21 `kernels/ops/mamba/causal_conv1d_triton.py:517-565` | occ |
| causal_conv1d_fn | trtllm rc20, rc29 | CUDA `causal_conv1d_fwd_kernel`, in place, (B, C, L) layout, key channels only (Hk*128) | grid (B, C); 64 thr if L<=512 else 128 (`causal_conv1d_fwd_dispatch`); one CTA walks one channel in chunks of thr*8 tokens with a smem exchange per chunk, so dep = n_chunks+1 | T20 `cpp/tensorrt_llm/kernels/causalConv1d/causalConv1d.cu:280-306,313-333`; COL trtllm:154-213 | rc29 call form |
| causal_conv1d_update | vllm, sglang 0.5.14 | Triton `_causal_conv1d_update_kernel`, in place on x | grid (B, ceil(dim/256)) | V24 `causal_conv1d.py:1187-1236` | occ |
| causal_conv1d_update | trtllm rc20, rc29 | CUDA `causal_conv1d_update_kernel_sl1` (seqlen 1, silu fast path), key channels | grid (B, ceil(dim/128)), 128 thr | T20 `causalConv1d.cu:545-560,587` | rc29 call form |
| fused_qkvzba_causal_conv1d_update_contiguous | sglang 0.5.21 | One Triton kernel: unpack QKVZ/BA, indexed conv update, write mixed_qkv/z/a/b | grid (B, ceil(qkv_dim/256)), 8 warps | S21 `kernels/ops/attention/triton_gdn_fused_proj.py:612-662`; `srt/layers/attention/linear/gdn_backend.py:680-760` | 1 (collector absent) |
| chunk_gated_delta_rule_flashinfer | vllm 0.24, 0.25 | (1) `torch.exp(g)` (ATen elementwise; the `.to(fp32)` calls are no-ops); (2) `cu_seqlens.to(int64)`; (3) FlashInfer SM90 CUTLASS `FlatKernelTmaWarpSpecializedDeltaRule` | (3) grid = num_seqs*num_v_heads (GVA, `IndividualTileScheduler`), 512 thr (1 load + 2 state-MMA + 1 aux WG), MinBlocksPerMultiprocessor=1 -> occ 1; TileShape 64x64x128; each CTA walks its sequence in 64-token chunks | V24 `model_executor/layers/mamba/gdn/qwen_gdn_linear_attn.py:251-289`; FI12 `flashinfer/gdn_prefill.py:320-345`, `csrc/gdn_prefill_launcher.cu:36-60`, `include/flashinfer/flat/prefill/prefill_kernel_delta_rule_sm90.cuh` (TileShape, KernelTmaWarpSpecializedCooperative), `flat/hopper/kernel/flat_tile_scheduler.hpp:74-110`, `flat_kernel_tma_warpspecialized_delta_rule.hpp:64-87,178-184`, `collective/flat_collective_tma_warpspecialized_delta_rule.hpp:79-118`. FI13: no kernel change (only `gdn_prefill.py` differs). | 0 |
| chunk_gated_delta_rule_flashinfer | vllm 0.30 | exp(g); cu_seqlens->int64 (moved into vLLM, V30 `qwen_gdn_linear_attn.py:218-219`); FI18 dispatch | **FI18 replaced the C++ kernel with CuTe-DSL kernels.** If B*Hv*2 >= 132: fused DSL kernel, grid B*Hv, 512 thr (same structure as above). Else the **CP pipeline**: (a) T precompute, grid (Hv*ceil(L/64), B), 128 thr; (b) MN precompute, grid (Hv*nCP, B), 384 thr, per-CP-chunk transfer M and local state N; (c) fixup, grid B*Hv*row_ctas (simt row4 if Hv<=8 -> 32 rows, row8 if <=16 -> 16, else hmma 2), serial over nCP chunks; (d) prefill from fixed state, grid (Hv*nCP, B), 512 thr. CP chunk length from `choose_cp_chunk_len_host`, reproduced in `_g_cp_chunk_len`. | FI18 `flashinfer/gdn_prefill.py:355-445,546-575`; `gdn_kernels/delta_rule_dsl/varlen_helper.py:7-21,90-170`; `delta_rule_sm90.py:50,1914-1917`; `delta_rule_cp_sm90.py:279-281,1315-1317,2132,2502,2614-2620,2731-2737,3595-3596,4263-4461` | CP kernels' FLOPs (structure from code, per-block FLOPs from the algorithm) |
| flashinfer_chunk_gated_delta_rule | sglang 0.5.21 | (1-2) `l2norm_fwd(q)`, `l2norm_fwd(k)` (contiguous branch of `gdn_prefill_qkv_prepare_fwd`); (3) exp(g); (4) index clamp + to(int64); (5) `ssm_states[idx]` gather; (6) cu_seqlens->int64; (7) FI18 as above; (8) `index_copy_` scatter | l2norm grid ceil(T*H/16), 8 warps | S21 `srt/layers/attention/linear/kernels/gdn_flashinfer.py:465-577`, `kernels/ops/attention/fla/l2norm.py:219-247` | 1 (collector absent) |
| chunk_gated_delta_rule_flashinfer | trtllm rc29 | exp(g); `gather_cast_vk_to_fp32_vk` (Triton, bf16->fp32); FI18 (CP or fused); `cast_scatter_fp32_vk_to_vk` | as above | T29 `tensorrt_llm/_torch/modules/fla/flashinfer_chunk.py` (adapter), `modules/mamba/gdn_mixer.py:54-84,1001-1018` | 1 |
| chunk_gated_delta_rule | sglang 0.5.14 | **FLA Triton, fused variant** (l2norm in kernel = True): (1-2) l2norm q,k; (3) `chunk_local_cumsum` (scalar); (4) `torch.zeros` A; (5) **fused kkt+solve_tril** `chunk_gated_delta_rule_fwd_kkt_solve_kernel`; (6) `recompute_w_u`; (7) `chunk_gated_delta_rule_fwd_kernel_h_blockdim64`; (8) `torch.zeros_like` o; (9) `chunk_fwd_kernel_o`. `prepare_chunk_indices`/`offsets` are `tensor_cache`d, so no kernels on replay. | (3) (NT, H) 8 warps; (5) (NT, H), autotune BK{32,64} x warps{1,2,4}; (6) (NT, H) BK=BV=64, 4 warps; (7) (V/32, B*H), BV=32 4 warps 2 stages (env defaults), serial over the sequence's chunks, writes h (NT*H*128*128 bf16); (9) (V/64, NT_o, H), BT=min(64,max(16,np2(T))), BK=128 BV=64 | S14 `srt/layers/attention/fla/chunk.py:33-120`, `chunk_fwd.py:16-40,338-410`, `cumsum.py:159-198`, `wy_fast.py:111-151`, `chunk_delta_h.py:22-50,295-345`, `chunk_o.py:126-172`, `l2norm.py:74-120`, `index.py` | kkt_solve occ |
| chunk_gated_delta_rule | trtllm rc20 | **FLA Triton, classic chain** (batched, no cu_seqlens, no l2norm, no initial state): cumsum; `chunk_scaled_dot_kkt` (A fp32); `solve_tril_16x16`; `merge_16x16_to_64x64_inverse`; `recompute_w_u`; `fwd_h`; `chunk_o` | kkt (NT, B*H) 8 warps; solve16 (ceil(L/16), B*H) 1 warp; merge (NT, B*H) 4 warps; fwd_h and chunk_o autotuned (BV {32,64}, BK/BV {64,128}). The key is (H,K,V,BT), so the first shape wins, which gives **2 alts**. Every launch is repeated in each alt. | T20 `tensorrt_llm/_torch/modules/fla/chunk.py:16-60`, `cumsum.py:176-195`, `chunk_scaled_dot_kkt.py:122-141`, `solve_tril.py:360-425`, `wy_fast.py:119-147`, `chunk_delta_h.py:20-33,245-300`, `chunk_o.py:18-34,124-150` | BV alts |
| fused_recurrent_gated_delta_rule_packed_decode | vllm, sglang 0.5.14, 0.5.21 | One Triton kernel (l2norm, softplus gate, sigmoid beta, state update, output); fp32 state | grid (V/32, B*Hv), BK=128 BV=32, 1 warp, 3 stages; 32x128 fp32 state tile in registers | V24 `model_executor/layers/fla/ops/fused_recurrent.py:256-330,432-450` (V25 same; V30 `third_party/flash_linear_attention/ops/fused_recurrent.py:441-455`); S14 `srt/layers/attention/fla/fused_recurrent.py:361-374`; S21 `kernels/ops/attention/fla/fused_recurrent.py:362-374` | occ 8 (regs) |
| fused_recurrent_gated_delta_rule | trtllm rc20 | FLA `fused_recurrent_gated_delta_rule_fwd_kernel`; bf16 state in, fp32 final state out (`output_final_state=True`) | grid (1, V/8, B*Hv), BK=128 BV=8, 1 warp | T20 `fla/fused_recurrent.py:134-170`; COL trtllm:466-490 | 0 |
| fused_sigmoid_gating_delta_rule_update_flashinfer | trtllm rc29 | FI18 CuTe-DSL bf16-state decode `gated_delta_rule` (T=1) | 128 thr/CTA; B*Hv >= 1024 -> wide_vec tile_v 128, >= 512 -> 64; otherwise MTP-ILP4 with tile_v 16 (B*Hv <= 128) or the largest of {128,64,32} giving >= 4*SMs CTAs. grid = B*Hv*128/tile_v. | FI18 `gdn_kernels/gdn_decode_bf16_state.py:100-113,2711-2935`; T29 `fla/fused_sigmoid_gating_recurrent.py:205-322,429-470` | 1 |

### FLOP and byte rules

- **FLOP counts.** One 64-token chunk of the chunked delta rule for one head (C=64, d=128) costs
  3*(2*C*d*d) for W.S, Q.S and K^T.newV, plus 5*(2*C*C*d) for QK^T, KK^T, T.K, T.V and P.newV. That is 11.5
  MFLOP on tensor cores. The CUDA-core term covers the C^3/3 triangular solve, the state decay and the gate
  scaling. The SFU term is C^2 exp.
  - FlashInfer fused: one CTA does ceil(L/64) chunks for one (seq, head).
  - FLA kernels: the same terms, split across the launches that compute them (kkt: KK^T; w_u: T.K, T.V;
    fwd_h: W.S and K^T.newV per V-block; chunk_o: Q.S, QK^T, P.newV per V-block).
- **Bytes.** HBM bytes are unique reads plus writes: q/k/v/o bf16, g/beta fp32, and the fp32 state in and out.
  - FLA also writes and re-reads h (NT*H*128*128 bf16) and w, u, v_new and A.
  - L2 bytes add re-reads:
    - GVA: q/k read once per v-head, so x Hv/Hk.
    - FLA V-blocking: k/w/q re-read per V-block.
    - Triton conv: the 3-token halo per 8-token block.
- **ATen elementwise ops.** exp, casts and fills use 128 thr x 8 elements (pytorch v2.11.0
  `aten/src/ATen/native/cuda/thread_constants.h:18-25`).

### What is guessed

- **Occupancy of most Triton kernels.** Register counts were not compiled, so occ comes from warps and a register guess.
- **Two autotune picks:** S14 kkt_solve and T20 fwd_h/chunk_o (handled as alts).
- **The per-block FLOP split of FI18's CP kernels.** Their launch structure is read from code.
- **Every row of the four sources whose collector is absent.** These are S21 prefill/conv-update and T29
  prefill/decode, plus the T29 conv call form.

### Measured/predicted (PRIOR_MU, waves), and what the outliers say

- **vLLM FI prefill.** Median 1.09-1.12 (p10 0.63, p90 1.36). The C++ FI12/FI13 kernel at B*Hv <= 8 runs about 3 µs per
  64-token chunk serially, which is about 2x its FLOP time. FI18's CP path removes that, and the data agrees: V30
  is 5-6x faster than V24 at B=1, L=16384, Hv=4.
- **S14 FLA chain.** Median 1.10 but **p90 3.8 and up to 8.5x** at large T*H (for example B=8, L=16384, 4/16 heads:
  24.6 ms measured against 0.77-0.93 ms for FlashInfer on the same shape). T20's classic FLA chain is within
  1.1-1.6x on the same shapes. So the S14 excess is specific to its fused kkt+solve and blockdim64 fwd_h.
  - Candidates: the register-resident forward substitution (56 serial `tl.sum` reductions per CTA) and the
    per-chunk serial loop in fwd_h. The schema has no field for intra-CTA serial latency. Left unexplained, not tuned.
- **SGLang conv at large T.** Ratios reach about 2-3x at the largest shapes, and S14 is 3x slower than V24 at
  B>=16, L>=2048 with the same kernel family. Unexplained (S14 meta: "memory-bound sweep tail").
- **Small kernels.** vLLM/SGLang conv-update and packed-decode medians are 0.27-0.68. These rows are about 1.5-2 µs per
  call (10 calls per graph replay), below the 3 µs `t_launch` prior. That is a coefficient question; each is one
  launch from code.

## linear_attention/mamba2 (TRT-LLM 1.3.0rc20 / 1.3.0rc29, H200)

Code: `_m2_*` helpers + `mamba2(df)` (from scratchpad `lowering/_linear_mamba2.py`).
Abbreviations: T20/T29 = NVIDIA/TensorRT-LLM @v1.3.0rc20 / @v1.3.0rc29; CC =
`cpp/tensorrt_llm/kernels/causalConv1d/causalConv1d.cu`; M = `tensorrt_llm/_torch/modules/mamba/`;
FI = flashinfer @v0.6.18 (`requirements.txt` of T29) `include/flashinfer/mamba/kernel_selective_state_update_stp.cuh`;
COL = AISimulate `collector/trtllm/collect_mamba2.py` (at 8ae6b658).

**Timing protocol.** COL wraps every op in `benchmark_with_power(..., repeat_n=1, allow_graph_fail=True)`:
3 eager warmups, then one CUDA graph holding one call, replayed `num_runs` times; latency = per replay.
So `graph=1` everywhere. The randomized input pool does not defeat L2: the graph captures one pool entry,
so every replay reads the same buffers (small shapes are L2-resident). Shapes: conv_dim = H*P + 2*G*N;
x (B,L,H,P), dt (B,L,H), B/C (B,L,G,N) bf16; A, D, dt_bias fp32; ssm_state (B,H,P,N) bf16.
Caveat: the collector in this checkout names its decode op `selective_state_update` and has no
token-major call, so the rc29 collection (collector_ref 6260c770, not in the checkout) differs from it;
the call form of the two rc29-only kernel_sources is inferred from the serving code (T29 `M/mamba2_mixer.py`).

| kernel_source | collections | kernels (one launch each) | grid / CTA | citation | guessed |
|---|---|---|---|---|---|
| causal_conv1d_fn | rc20 | `causal_conv1d_fwd_kernel` (channel-major, batch mode, in place) | grid (B, conv_dim); 64 thr if L <= 512 else 128; each CTA owns one channel and walks L in chunks of thr*8 tokens; vec-load iff L%8==0 | T20:CC:292, 317-332 (T29:CC:293, 314-335 identical) | regs (64) for occ |
| causal_conv1d_fn_token_major | rc29 | `causal_conv1d_channellast_fwd_kernel` (`out` from `torch.empty`, no kernel) | grid (ceil(dim/1024), ceil(seqlen/kL), batch); 128 thr x 8 ch; kL = 64 if blocks >= 1024 else 32; no smem; loop loads kU=4 tokens per iteration | T29:CC:842-915, 724-760; layout selection T29 `M/causal_conv1d.py` channel_last | layout: assumed varlen 2D (`[tokens, dim].t()` + query_start_loc, as T29 mamba2_mixer.py:543-571), so seqlen = B*L and blocks past their sequence exit early -> guessed=1 |
| causal_conv1d_update | rc20, rc29 | `causal_conv1d_update_kernel_sl1` (seqlen 1, silu, state_len = width-1) | grid (B, ceil(dim/128)), 128 thr, one channel per thread | T20:CC:548, 587; T29:CC:1165-1177, 1204 | none structural |
| selective_state_update_flashinfer | rc29 | FlashInfer `selective_state_update` sm90 build (`-DFLASHINFER_MAMBA_ENABLE_SM90`, flashinfer/jit/mamba/selective_state_update.py:226-227) | auto: B*H < 2*132 -> `kernel_simple` tiled, grid (B, H, ceil(P/4)), 128 thr; else `producer_consumer_vertical`, grid (B, H), 160 thr (1 TMA producer + 4 consumers), 3 stages of 16 rows x dstate | FI:1203-1300 | regs for occ; dt/A/D tie-hdim call form |
| mamba_chunk_scan_combined | rc29 | Triton SSD chain (FlashInfer SSD is SM100-only + env-gated, T29 M/ssd_combined.py:474): 1 `_chunk_cumsum_fwd_kernel`, 2 `_chunk_state_fwd_kernel` (states fp32), 3 `_state_passing_fwd_kernel` (out bf16, final fp32), 4 `_bmm_chunk_fwd_kernel` (CB fp32, causal=False), 5 `_chunk_scan_fwd_kernel` (IS_CAUSAL) | 1: (B, nch, ceil(H/BH)); 2: (ceil(P/BM)ceil(N/BN), B*nch, H); 3: (ceil(P*N/BS), B, H), serial loop over nch; 4: (ceil(Q/BM)ceil(Q/BN), B, nch*G); 5: (ceil(Q/BM)ceil(P/BN), B*nch, H) | M/ssd_chunk_state.py:28-38, 129-234, 648-651, 711-716; M/ssd_state_passing.py:24-33, 114, 220; M/ssd_bmm.py:24-110, 262-267; M/ssd_chunk_scan.py:250, 532-561, 675-680; chain M/ssd_combined.py:334-394 | every tile is autotuned (keys chunk_size/hdim/dstate): one representative config per kernel, BH=8, BM=BN=BK=64 (2 stages, 4 warps), BS=512 -> guessed=1 |

**FLOPs and bytes (2 per MAC; tensor-core for `tl.dot`).** Q = chunk_size, nch = ceil(L/Q), lim = valid
tokens in a chunk.
- chunk_state: 2*BM*BN*ceil(lim/BK)*BK per tile (K loop over lim, ssd_chunk_state.py:320), plus the
  decay*dt scaling of the B tile on CUDA cores (3/elt, 1 exp/token). HBM: x, B, dt, dA_cumsum, states fp32 out.
- bmm_chunk: full tiles regardless of lim (masked loads, no early exit when causal=False): 2*BM*BN*N.
- chunk_scan: C x prev_states 2*BM*BN*N per tile (full tile) + diagonal cb x x over K_MAX =
  min((m+1)*BM, lim) (causal), plus exp(dA_m - dA_k)*dt_k on each BM x BK cb tile. L2 counts the
  per-head re-read of CB and C (H/G heads per group) and per-n-tile re-reads.
- state_passing: elementwise; `dep = nch + 1` (load -> FMA -> store per chunk, serial in one CTA).
- conv kernels: (2*width + 4) CUDA-core flops + 2 SFU per element (FMA taps, SiLU exp + rcp).
  Channel-major `dep` = number of thr*8 token chunks + 1; channel-last `dep` = 3 + ceil(min(L,kL)/4).
- selective_state_update: state read + write (bf16) dominates; 6 flops per state element.

**Self-check (prior theta, `waves`)** measured/predicted p10 / median / p90:
rc20 causal_conv1d_fn 0.92 / 1.25 / 2.13; rc20 causal_conv1d_update 0.65 / 0.74 / 0.86;
rc29 causal_conv1d_fn_token_major 1.14 / 1.57 / 1.97; rc29 causal_conv1d_update 0.65 / 0.74 / 0.81;
rc29 mamba_chunk_scan_combined 0.60 / 0.84 / 1.25; rc29 selective_state_update_flashinfer 0.72 / 0.91 / 1.00.
All 2035 rows have >= 1 launch, all fields finite. Patterns left (not tuned): channel-major conv
under-predicted ~2x at L <= 4 and large B (grid B*conv_dim of tiny CTAs: CTA-issue bound, per-wave cost
is a prior); token-major conv ~2-4x under at L 16-512 (linear growth in L up to kL suggests a per-token
exposed latency the `dep` reading does not capture, or an aux copy in the rc29 collector call that the
checkout does not show).

**Structural unknowns.** (1) rc29 collector call form (token-major layout 2D varlen vs 3D; tie-hdim
dt/A/D for FlashInfer SSU) - collector_ref 6260c770 is not in the checkout. (2) Triton autotune winners
for all four SSD tile kernels and the cumsum/state-passing block sizes (5 independent choices; one
representative alt). (3) Register counts (occupancy) for every kernel - not readable without ptxas.

## kda/kda (KDA, Kimi Delta Attention), 4229 rows, 4 collections, 10 kernel sources

Code: `_kda_*` helpers and `kda(df)` in lower_linear.py. Each row is one timed call. All shapes are
symmetric: H = num_k_heads = num_v_heads, D = 128, P = H*D, T = batch*seq_len.

### Which code each collection ran

| collection | model | collector state | engine source read |
|---|---|---|---|
| sglang/0.5.16 | Kimi-K3 | AISimulate `40bc989a9` sglang/collect_kda.py. This is the earliest copy in the repo. The meta's collector_ref `72b6c0eeb` is in the old AIC repo. | sglang `v0.5.16` (the kimi-k3 branch build reports 0.5.16; the branch is not a tag). `kda_fused_decode` comes from `v0.5.17`, the first tag that has `kernels/jit/csrc/attention/kda_fused_decode.cuh`. |
| sglang/0.5.20 | GLM-5.3-Flash | AISimulate `71650b7c8` (= collector 572c7ba named in meta) | sglang `v0.5.20` |
| vllm/0.1.dev19262 | Kimi-K3 | AISimulate `40bc989a9` vllm/collect_kda.py (meta: collected 2026-08-01, byte-identical to ingest) | The preview commit `b6bbf29dd` is not public. It is **proxied by vLLM `v0.27.0`** (2026-08-10), the first tag with `vllm/models/kimi_k3`; `v0.26.0` (07-26) has none. FlashKDA is `a3e42bbb` (v0.27.0 `cmake/external_projects/flashkda.cmake` GIT_TAG). |
| vllm/0.31.0 | GLM-5.3-Flash | AISimulate `71650b7c8` | vLLM `v0.31.0`; FlashKDA `17a037d9` (v0.31.0 flashkda.cmake) |

### Timing protocol

Rows come from `benchmark_with_power` (collector/helper.py:211-330). It runs warmup, then captures `repeat_n`
calls in one CUDA graph and replays it, so latency is per call. Every launch is `graph=1`, with one exception:
- vllm/0.1.dev19262 `causal_conv1d_fn_qkv3` used `use_cuda_graph=False, repeat_n=1` (@40bc989a9
  vllm/collect_kda.py:250-259). It also passed no `metadata=`, so it ran eagerly with host work in every call.
  These launches are `graph=0`.

repeat_n is 10 on these rows:
- the vLLM GLM conv rows (Round 2 correction: the sglang/0.5.20 conv and chunk_kda rows use repeat_n=1,
  aisim@de7e99297 sglang/collect_kda.py:1078,1124)
- the vLLM GLM decode rows
- the sglang GLM decode rows (collector @71650b7c8 vllm 993-994, 1153-1154, 1199-1200; sglang 1189-1199, 1222)

Every other row uses repeat_n=1. No L2 flush happens between replays, so small shapes run L2-warm.

### Per kernel source

**causal_conv1d_fn_qkv3** (sglang/0.5.16, vllm/0.1.dev19262), context.
- The call is three `causal_conv1d_fn` calls over the q/k/v column blocks of one [T,3P] tensor.
- Each runs Triton `_causal_conv1d_fwd_kernel`, with grid = B*ceil(L/8) x ceil(P/256), BLOCK_M=8 tokens,
  BLOCK_N=256 channels, 4 warps.
  - sglang: sglang@v0.5.16:python/sglang/kernels/ops/mamba/causal_conv1d_triton.py:443,506-554
  - vLLM: vllm@v0.27.0:vllm/model_executor/layers/mamba/ops/causal_conv1d.py:558,591,702-756
- Output layout: `out = empty_like(x)` on a non-dense strided view. ATen keeps the stride order
  (pytorch@v2.11.0 aten/src/ATen/native/TensorFactories.cpp:471-475 `infer_dense_strides`), so the output is
  channel-last and stores are coalesced.
- Bytes: x read, out write, weight, and the conv-state write (3 taps). L2 also carries a 3/8 halo re-read.
- FLOPs: 4 FMA plus SiLU per element, so u_sfu = 2 per element.
- Weights are bf16 for sglang Kimi and fp32 for vLLM.
- vLLM dev only, the `metadata=None` path (causal_conv1d.py:565-572, 664-667) adds six eager ops per conv:
  - `query_start_loc.diff()`
  - a D2H `.to("cpu")` that synchronises
  - two `torch.full`
  - two pageable H2D `copy_`

  These are emitted as eager launches with `guessed=1`, and the copies carry `dep=2`.
- **Unmodelled:** the remaining host floor. That is Python/NumPy list building plus the sync drain, about
  250 us per conv by the collector's own note (current collect_kda.py:291-301). The schema has no host-time
  field, so this source predicts about 3x low.

**causal_conv1d_fn** (sglang/0.5.20, vllm/0.31.0), context.
- One packed conv over 3P channels with the same kernel and grid.
  - sglang@v0.5.20 causal_conv1d_triton.py:454,517-565
  - vllm@v0.31.0 causal_conv1d.py:481-756, metadata path, so no host work
- has_initial_state=True, so the conv state is also read. Weights are fp32.

**causal_conv1d_update**, generation/verify (and vllm/0.31.0 context rows with seq_len=1, which serving
classifies as decodes).
- Triton `_causal_conv1d_update_kernel`, grid = batch x ceil(C/256), BLOCK_N=256.
  - sglang v0.5.16:991-1200, v0.5.20:1000-1209
  - vLLM v0.27.0 / v0.31.0 causal_conv1d.py:1096-1280
- C = 3P. Bytes: x, out, conv-state read+write, and weights.
- sglang/0.5.16 verify runs B*S rows as length-1 sequences (token_state_indices, old collector :800).
- vLLM dev verify uses the spec form. Each program walks S tokens and the state width is 3+S.

**chunk_kda** (sglang FLA Triton), context.
- Code: sglang@v0.5.16 fla/kda.py:1032-1179; v0.5.20 :1083-1240. Chunk size BT=64, sub-chunk BC=16.
- Launches, in order:
  1. GLM/0.5.20 only:
     - three `.contiguous()` copies of q, k and v. They are split views of conv_out (collector :1101).
     - beta `.float()` and `.sigmoid()` (beta_is_raw, kda.py@v0.5.20:1229-1230)
  2. `l2norm_fwd` on q and on k. Grid ceil(T*H/16), 8 warps (fla/l2norm.py:94-106).
  3. `kda_gate_chunk_cumsum`. Grid (S/BS, NT, B*H); BS is autotuned and taken as 64 (guessed).
  4. Only when B*NT*H > 256 (`_small_grid`, kda.py@v0.5.16:1093):
     - an intra kernel:
       - 0.5.16: `chunk_kda_fwd_intra_token_parallel`, grid (T, H/BH), BH autotuned and taken as 4 (guessed);
         safe_gate defaults to False (chunk_intra.py:920)
       - 0.5.20: `chunk_kda_fwd_kernel_intra_sub_chunk`, grid (NT, 4, B*H); safe_gate = lower_bound set
     - a `torch.zeros` Akk memset
     - `chunk_kda_fwd_kernel_inter_solve_fused`, grid (NT, B*H)
     - `recompute_w_u_fwd`
  5. Small grid instead: an Aqk memset plus one inter_solve_fused with fuse_diagonal and fuse_recompute
     (chunk_intra.py:928-1010).
  6. `chunk_gated_delta_rule_fwd_kernel_h_blockdim64`. Grid (V/32, N*H) with BV = SGLANG_GDN_CHUNK_H_BV = 32
     (chunk_delta_h.py:24,328-331). It is serial over a sequence's chunks, writes h for every chunk, and reads
     and writes the fp32 state pool.
  7. `chunk_gla_fwd_kernel_o`, grid (V/BV, NT, B*H); BV autotuned and taken as 64 (kda.py:836-846).
- Total tensor FLOPs per (chunk, head) are about 10M, matching the GDN convention (3·2CD² + 5·2C²D).
  Per-channel gates add D-wide exp work to u_sfu in the intra, solve, recompute and o kernels.
- prepare_chunk_indices is `tensor_cache`d (fla/index.py), so it launches no kernels inside the graph.
- Occupancy of the tensor-core Triton kernels is set to 2 (guessed=1).

**flashkda_fwd** (vLLM, FlashKDA CUTLASS SM90), context. CHUNK=16, D=128 (fwd_launch.cu:37-40).
- vllm/0.1.dev19262 times `_flashkda_prefill` alone (v0.27.0 kimi_k3/nvidia/kda.py:179-227). Launches:
  1. Beta `permute().contiguous()` transpose copy (FlashKDA@a3e42bbb flash_kda.cpp:128).
  2. K1 `_flash_kda_fwd_prepare`: grid (total_tiles, H) with total_tiles = ceil(T/16) + N for varlen
     (flash_kda.cpp:179-183), 128 threads. It computes the gate, decayed q/k/k_restored, QKᵀ, KKᵀ and the
     16x16 inverse, and writes a workspace of 3·16·128·2 + 128·4 + 2·16·16·2 bytes per (tile, head)
     (get_workspace_size :16-26).
  3. K2 `_flash_kda_fwd_recurrence`: grid (H, N), 192 threads (fwd_launch.cu:204-226). It is serial over
     ceil(L/16) chunks with an fp32 state.
- vllm/0.31.0 (collector :1040-1065) times a longer call:
  1. `gather_initial_states` (Triton, grid (row/1024, B), 8 warps)
  2. the beta transpose
  3. K1
  4. K2. At FlashKDA@17a037d9 (fwd_launch.cu:180-245) this uses a V-split grid (2H, N) with 192 threads when
     2·H·N ≤ 2·SMs, and otherwise (H, N) with 256 threads.
  5. `scatter_states`
- K2 occupancy is 2 for full width and 3 for V-split. These are estimates from the `SharedStorageK2` size
  (bf16 128x128 state plus 3 input stages), not guessed=1.
- K1 occupancy is 4 (guessed).
- **Unmodelled:** the per-chunk serial dependency inside K2. The measured/predicted ratio is about 2.1 at long
  sequences for every H, which looks like a constant per-chunk latency of about 2 us per 16 tokens.

**fused_kda_decode** (vllm/0.1.dev19262) and **kda_fused_decode** (sglang/0.5.16, nh=12 only via `covered()`),
generation.
- One CUDA kernel fuses conv update, recurrence and gated RMSNorm.
  - grid (B, H), 256 threads, `__launch_bounds__(256,2)`
  - the state is streamed in 4 chunks of 32 V-rows
  - vLLM v0.27.0 csrc/libtorch_stable/kimi_k3/fused_kda_decode_kernel.cu:16-24,274,741-742
  - sglang v0.5.17 kda_fused_decode.cuh:138-146,395,1023
- Bytes: the fp32 state read+write (B·H·128 KB) dominates.

**fused_recurrent_kda_packed_decode**, generation.
- vLLM: grid (V/32, B*H), 4 warps (kimi_k3 fused_recurrent.py@v0.27.0:638-670).
- sglang: grid (V/32, B*H), 1 warp (fla/fused_recurrent.py@v0.5.16:615-660).
- Each program holds a 32x128 fp32 state slice. The gate is computed in-kernel, so u_sfu = D per token.

**fused_recurrent_kda** (vLLM), FLA-style recurrent kernel; one program per (V-block, seq, head) walks the
sequence's tokens.
- Dev verify:
  - BV comes from a table on H·N (4/8/16/8), 1 warp (fused_recurrent.py@v0.27.0:373-423)
  - fuse_gate defaults to True, so there is no separate gate kernel (:448-455)
  - 2-D ssm_state_indices, so the state slice is stored after every draft token
- vllm/0.31.0 GLM: `fused_recurrent_gated_delta_rule_fwd_kernel`, BV=8, grid (1, 16, N*H), 1 warp
  (glm5next/nvidia/ops/third_party/kda/kernels.py:59-99).

**fused_sigmoid_gating_delta_rule_update** (sglang, is_kda=True), BV=32, 1 warp.
- 0.5.16 verify: grid (1, 4, N*H) (:289-365). The state is read once, intermediate states are written for
  every draft token, and disable_state_update is set.
- 0.5.20 generation: grid (4, N, H) (`split_n_hv_grid`, :404-528). The state is read and written.

### Self-check (`launch.PRIOR_MU`, form "waves", measured/predicted)

All 4229 rows have at least one launch (24,277 launches in total) and every numeric field is finite.

| collection | kernel_source | n | p10 | median | p90 |
|---|---|---|---|---|---|
| sglang/0.5.16 | causal_conv1d_fn_qkv3 | 396 | 0.69 | 1.05 | 1.28 |
| sglang/0.5.16 | causal_conv1d_update | 141 | 0.84 | 0.86 | 1.15 |
| sglang/0.5.16 | chunk_kda | 396 | 0.98 | 1.12 | 1.43 |
| sglang/0.5.16 | fused_recurrent_kda_packed_decode | 33 | 0.91 | 1.13 | 1.27 |
| sglang/0.5.16 | fused_sigmoid_gating_delta_rule_update | 108 | 1.08 | 1.18 | 1.78 |
| sglang/0.5.16 | kda_fused_decode | 11 | 0.84 | 1.01 | 1.18 |
| sglang/0.5.20 | causal_conv1d_fn | 447 | 0.94 | 1.22 | 1.29 |
| sglang/0.5.20 | causal_conv1d_update | 44 | 0.37 | 0.65 | 1.07 |
| sglang/0.5.20 | chunk_kda | 428 | 0.75 | 1.17 | 1.26 |
| sglang/0.5.20 | fused_sigmoid_gating_delta_rule_update | 44 | 0.95 | 1.05 | 1.11 |
| vllm/0.1.dev19262 | causal_conv1d_fn_qkv3 | 428 | 2.25 | 3.00 | 3.55 |
| vllm/0.1.dev19262 | causal_conv1d_update | 152 | 0.78 | 0.91 | 1.06 |
| vllm/0.1.dev19262 | flashkda_fwd | 428 | 1.14 | 1.47 | 1.97 |
| vllm/0.1.dev19262 | fused_kda_decode | 44 | 0.90 | 0.99 | 1.01 |
| vllm/0.1.dev19262 | fused_recurrent_kda | 108 | 0.90 | 1.01 | 1.08 |
| vllm/0.1.dev19262 | fused_recurrent_kda_packed_decode | 43 | 0.71 | 0.97 | 1.00 |
| vllm/0.31.0 | causal_conv1d_fn | 419 | 0.46 | 1.00 | 1.36 |
| vllm/0.31.0 | causal_conv1d_update | 72 | 0.24 | 0.54 | 1.00 |
| vllm/0.31.0 | flashkda_fwd | 416 | 1.12 | 1.64 | 2.24 |
| vllm/0.31.0 | fused_recurrent_kda | 71 | 0.34 | 0.71 | 0.99 |

The three outliers:
- **vLLM dev conv_qkv3, median 3.0.** This is the host floor described above: eager execution with a D2H sync
  and NumPy work per call, which the schema cannot express.
- **Low p10 on the GLM decode rows** (sglang 0.5.20 conv update; vLLM 0.31 conv update and fused_recurrent).
  These are repeat_n=10 graph replays measuring 0.8-2 us per call, below the 3 us `t_launch` prior. The prior
  is per-launch overhead inside long graphs, so this is a coefficient question, not a structural one.
- **flashkda about 1.5-2.2.** This is the serial per-chunk K2 latency (see above).

### Guessed fields (guessed=1)

- **Triton autotune picks:** BS (gate cumsum), BH (token_parallel), BV (chunk_o).
- **Occupancy of the Triton tensor-core kernels:** set to 2.
- **FlashKDA:** K1 occupancy.
- **vLLM dev host-path launches:** all of them.
- **Source of the two preview builds:**
  - The vLLM dev preview is proxied by v0.27.0, since commit b6bbf29dd is not public.
  - The sglang kimi-k3 branch is proxied by v0.5.16, plus v0.5.17 for `kda_fused_decode`.

## Round 1 (structural changes; prior coefficients, `waves`, medians before → after)

1. **S14 `chunk_gated_delta_rule_fwd_kkt_solve_kernel`.** All dots are 16×16 sub-chunk tiles, so MMAv2 (`mma_v2=1`, `lowering/triton_mma.py`).
   - Forward substitution: 4 loops × 14 steps × 2 dependent `tl.sum` (`chunk_fwd.py:240-259`).
   - Merge: 8 dependent tf32 dots of 2 k8-steps each (`:270-302`).
   - Together: `u_chain = 128`.
2. **T20 `merge_16x16_to_64x64`.** MMAv2, `u_chain = 16` (`solve_tril.py:408-424`).
   - `solve_tril_16x16` is unchanged (dep = 16 per launch). Putting the per-step synchronous load in `u_gdep` overpriced it 3×, because the evaluator multiplies `u_gdep` by resident CTAs, while 16 one-warp CTAs/SM overlap their loads. This is recorded as a schema/evaluator mismatch, not tuned.
3. **`chunk_fwd_h` (S14, T20).** The 64×BV dots are MMAv3. The state recurrence carried across chunks costs 4 serial rounds per chunk, `u_chain = 4·nch` (`S14 chunk_delta_h.py:144-272`; `T20 :127-218`).
4. **`chunk_fwd_o`.** `mma_v2 = 1` when BT < 64 (M % 64 ≠ 0).

**Medians:**
- S14 FLA: 1.10 → 0.95 (p90 3.8 → 2.9).
- T20: 1.11 → 1.10.
- Other sources: unchanged.

**Unexplained.** S14 still takes about 6–7 ns per token·v-head at large T, against 1.7 ns for T20 on the same shapes (that is 4×), and the residual grows with T·H, not with the chunk count.
- Candidate: the h-tensor write traffic.
- Candidate: the autotuned `kkt_solve` choosing `num_warps = 1`.
- Neither could be confirmed from source without the autotune winner. Not tuned.

KDA, Mamba2 and the conv kernels are unchanged this round. No eager-timed rows were found beyond vLLM dev `causal_conv1d_fn_qkv3`. Its host work is Python/NumPy list building (`collect_kda.py:291-301`), not countable framework ops, so `host_ops` was not set (it still predicts about 3× low).

## Round 2 (audit/audit_dense.json fixes; prior coefficients, `waves`, medians before → after)

Provenance is now attached per (collection, kernel_source) by `_r2()` (rules `_R2_GDN`, `_R2_M2`, `_R2_KDA`):
each launch's `cite` gains `R2: <collector@commit / engine cite>`, and rows the audit could not verify, or whose
structure the schema cannot carry, are forced to guessed=1 with the reason in the cite. The "COL @8ae6b658"
references above are superseded for the Oct-2026 collections by the commits below.

**Structural changes**
1. **KDA vllm/0.31.0 `flashkda_fwd`**: added three ATen non-contiguous copy launches for `q/k/v.contiguous()`
   inside `run_prefill_core` (aisim@de7e99297 vllm/collect_kda.py:1007, 1020-1022; q/k/v are views of
   `conv_out.split(proj)` with row stride 3P). Each reads and writes T·P bf16; 128 thr × 8 elems/CTA
   (pytorch@v2.13.0 aten/src/ATen/native/cuda/CUDALoops.cuh:678-680). `gather_initial_states`/`scatter_states`
   launch with PDL (vllm@v0.31.0 gather_initial_states.py:81, scatter_states.py:104): guessed=1. Median 1.64 → 1.16.
2. **GDN sglang/0.5.21 `flashinfer_chunk_gated_delta_rule`**: dropped `idx_clamp_to_int64`, `state_gather`,
   `cu_seqlens_to_int64`. The collector computes them before `run_gdn_scan` (aisim@5c0f54a55b
   sglang/collect_gdn.py:373-376); g, beta and the state pool are fp32 (:282-301), so the `.to(float32)` calls in
   the timed body are no-ops. Kept l2norm ×2 (:379), exp_g (:384), FI18 (:380-392), index_copy_ (:393). The
   call-form guess on exp_g, index_copy and the FI18 wrapper is cleared (FI18 internal guesses kept). Median 0.80 → 0.98.
3. **GDN trtllm/1.3.0rc29 `chunk_gated_delta_rule_flashinfer`**: added the beta bf16→fp32 cast
   (TensorRT-LLM@v1.3.0rc29 tensorrt_llm/_torch/modules/fla/flashinfer_chunk.py:110; the audit's ":89" is a
   different line numbering, re-read here). Call path: collector aisim@3c6b058f2f trtllm/collect_gdn.py:274-375,
   785-814 → gdn_mixer.py:68-84 → flashinfer_chunk.py. q/k/v are separate contiguous tensors in the collector, so
   the :98-100 `.contiguous()` are no-ops; `use_qk_l2norm_in_kernel` defaults False. Median 0.99 → 0.93.

**guessed=1 added (reason in cite)**
- TRT-LLM GDN rc20 and rc29, mamba2 rc20: `allow_graph_fail=True` and `used_cuda_graph` not recorded
  (aisim@3c6b058f2f collector/helper.py:219,307,403; aic@dec5f4cd2 collect_mamba2.py:231,282,332,388,518).
  graph=1 is kept as the best guess. mamba2 rc29 (aisim@6260c770d7) uses the default allow_graph_fail=False
  (:293-294), so its graph=1 is certain.
- vLLM ≥0.30 Triton conv kernels (GDN 0.30.0, KDA 0.31.0): `launch_pdl=is_arch_support_pdl()`
  (vllm@v0.30.0/v0.31.0 causal_conv1d.py:62-87,757,1275); back-to-back calls in the repeat_n=10 graph overlap,
  and the schema has no PDL field. Consistent with conv_update minima of 1.3 us (V30) and 0.8 us (KDA V31).
- UNVERIFIABLE: GDN vllm/0.24.0 (collector ref 'unknown'; nearest aic@9b71d8d12), GDN sglang/0.5.14
  (ref 5a1834df28 not public), KDA sglang/0.5.16 (kimi-k3 branch engine; collector aic@72b6c0eeb8),
  KDA vllm/0.1.dev19262 (preview b6bbf29dd). Score separately.

**Citation-only**
- GDN: vllm/0.25.0 → aisim@cbaf51b64f collect_gdn.py (runtime vllm@dd10e03f95); vllm/0.30.0 → aisim@ee219cc60e;
  sglang/0.5.21 conv/decode → aisim@5c0f54a55b :317-343, :772-799 plus the v0.5.21 dispatcher
  (srt/layers/attention/mamba/causal_conv1d.py:84-101); fused_qkvzba call form → :700-760 (occupancy still guessed);
  S14 conv update → sglang@v0.5.14 causal_conv1d_triton.py:575,991-1092 (not the vLLM file); TRT-LLM rc29 →
  aisim@3c6b058f2f :158,296-327 (conv), :551-571 (update; the audit's :494 is not the update lane), :392-466 (decode).
- mamba2 rc29 → aisim@6260c770d7 collect_mamba2.py: token-major layout confirmed at :146-178 (regs still guessed),
  conv_update :700-724, SSU tie-hdim call form :222-236,647-650, SSD :383-432 (autotune picks stay guessed).
- KDA sglang/0.5.20 and vllm/0.31.0 → aisim@de7e99297 (pr/514, == bf65f5b0e; hash of meta ref 572c7ba30e
  reproduced), replacing @71650b7c8. Timing note corrected above (sglang GLM conv repeat_n=1).

**Self-check**: every row has ≥1 launch, all fields finite. Median measured/predicted changed only for the
three structural items above; every other (table, kernel_source) median is unchanged.
**Not modelled**: PDL overlap (needs a schema field); the TRT-LLM eager fallback, if it happened.


## Round 3 (code-derived structure; r3b theta, `waves`; then joint refit r3l)

Scope: the linear group was 13.4% of the kernel error budget at r3b. I worked the families in order of error
share. Everything below is read from the code that ran (collector commit, then engine tag, then kernel
pin), with no tuning. The probe that scores every row at the r3b waves theta, with audit-excluded rows
dropped, is `~/.cache/blis-invariance/scratch-linear-r3/probe.py`. Its before and after outputs are
`before.json` and `a5.json`. The pre-round module is `before_lower_linear.py`.

### Structural changes

1. **Protocol L2 residency (all three tables, `_warm_l2`).**
   - **Protocol.** `benchmark_with_power` captures one graph and replays it back-to-back with no L2 flush
     (aisim@8ae6b6580 collector/helper.py:309-330 capture, :384-393 replay). The capture fixes the
     tensors, including a randomized input pool.
   - **Rule.** `hbm_bytes *= 1 - hit`, with `hit = 1/(1+(wset/50MB)^8)`. This is the rule and constant of
     lower_gemm.py:43,171.
   - **Working set.** It is explicit for the GDN decode/update calls, taken from the collector allocations
     (aisim@cbaf51b64f collect_gdn.py:466-478, :525-541; aisim@5c0f54a55b :661-708). In-place state is
     counted once. Everywhere else it is the row's summed launch hbm_bytes, which is an upper bound.
2. **Per-program latency paths moved from per-launch `dep` to per-unit `u_gdep`.** Each of these is a
   chain inside one CTA, and other resident CTAs hide it.
   - **Triton `_causal_conv1d_update_kernel`, `u_gdep` 4** (V24 causal_conv1d.py:810, 856-933, 945-952, 1066).
     The chain is index load, then state and x, then a second index load and the state store. The weight
     loads are only issued after that store, then the out store follows.
   - **S21 `_fused_qkvzba_causal_conv1d_update_contiguous_kernel`, `u_gdep` 4** (triton_gdn_fused_proj.py:402-505).
     Loads stay behind earlier stores because Triton pointers carry no noalias. occ is 8 from
     `num_warps=8` (:661), using the thread limit. Registers are not compiled, so this stays guessed.
3. **TRT-LLM `causal_conv1d_fwd_kernel` (`_trt_conv_cm`), one structure for GDN rc20/rc29 and Mamba2 rc20.**
   - **Latency path.** Thread 0's x-tail load and conv_states store (CC:138) precede the chunk loop
     (:162-213). This gives `u_gdep = 1 + n_chunks`.
   - **On-chip steps.** `u_chain = n_chunks * (4 | 7)`, counting the vec or non-vec `__syncthreads` and the
     WARP_TRANSPOSE smem rounds. The vec path is taken iff L % 8 == 0 (:286).
   - **Occupancy.** It now comes from `occupancy.py` with the code's smem size (traits :30-38). Registers
     are guessed at 64, the same guess for both tables; before, GDN said 32/16 and Mamba2 said 16/8.
   - **Mamba2 call form** (aic@dec5f4cd2 collect_mamba2.py:197, 312-323): bias and conv_states are passed;
     no indices and no has_initial_state.
4. **Mamba2 rc29 `causal_conv1d_channellast_fwd_kernel`.**
   - **occ 4.** This comes from the kernel's own note, "ptxas spends 127 registers ... caps residency at
     4 blocks/SM" (T29 CC:477-483). The earlier guess was 8.
   - **Per-CTA chain, `u_gdep`.** query_start_loc, then the x tail or halo, then one trip per kU=4
     iteration and one per tail token (:509-782).
   - **Varlen early exits.** CTAs past their own sequence take 1 trip (:547; grid nL = ceil(T/kL) per batch
     entry, :851). The call form is confirmed by aisim@6260c770d7 :146-178.
5. **FlashInfer fused GDN prefill (FI12/13 CUTLASS, FI18 DSL fused).**
   - **`u_chain` = 5 per 64-token block.** These are five dependent GEMM batches, each closed by
     `warpgroup_wait<0>`, turn-ordered between the two math WGs (FI12
     flat_collective_tma_warpspecialized_delta_rule.hpp:905-1006; FI18 delta_rule_sm90.py:845, 867, 903, 925, 972).
   - **`ilp` = 2.** The CUDA-core inverse runs in the separate aux WG (hpp:1189-1290).
6. **FlashKDA.**
   - **K2 is warp-level `SM80_16x8x16` mma.sync, so `mma_v2` = 1** (fwd_kernel2.cuh:578-580 @17a037d9,
     :413 @a3e42bbb). The earlier lowering priced it at the wgmma rate.
   - **K2 state recurrence, `u_chain` = 11 per 16-token chunk.** These are dependent MMA k-steps:
     8 + 1 + 1 + 1 (:636-790).
   - **K1 occ 8,** from `__launch_bounds__(128, 8)` (fwd_kernel1.cuh:92/93).
7. **KDA `chunk_delta_h` `u_chain` = 4 per chunk.** It is the same kernel as GDN S14 `chunk_fwd_h`
   (Round 1), at sglang@v0.5.16 chunk_delta_h.py:144-272 and @v0.5.20 :167-328.

### Per family, at the r3b theta

Columns are measured/predicted median / robust log spread / median |rel err|. Families are ordered by the
r3b error share. All rows are scored, with audit-excluded rows dropped.

| family | n | before (r3b lowering) | after |
|---|---|---|---|
| gdn/fused_qkvzba_causal_conv1d_update_contiguous | 462 | 0.51 / 0.09 / 0.96 | 0.59 / 0.36 / 0.69 |
| gdn/causal_conv1d_update | 2286 | 0.55 / 0.23 / 0.80 | 0.65 / 0.44 / 0.53 |
| mamba2/causal_conv1d_fn_token_major | 609 | 1.74 / 0.52 / 0.43 | 1.74 / 0.56 / 0.45 |
| gdn/chunk_gated_delta_rule | 4801 | 1.02 / 0.55 / 0.35 | 1.03 / 0.52 / 0.34 |
| mamba2/causal_conv1d_fn | 619 | 1.28 / 0.51 / 0.30 | 0.98 / 0.10 / 0.06 |
| kda/causal_conv1d_fn_qkv3 | 824 | 1.24 / 0.34 / 0.25 | 1.24 / 0.33 / 0.25 |
| mamba2/mamba_chunk_scan_combined | 609 | 0.89 / 0.27 / 0.22 | 0.93 / 0.25 / 0.20 |
| mamba2/causal_conv1d_update | 132 | 0.88 / 0.27 / 0.21 | 1.01 / 0.16 / 0.11 |
| kda/flashkda_fwd | 844 | 1.22 / 0.28 / 0.18 | 1.05 / 0.30 / 0.18 |
| gdn/fused_recurrent_gated_delta_rule | 86 | 0.85 / 0.11 / 0.18 | 0.89 / 0.20 / 0.21 |
| gdn/chunk_gated_delta_rule_flashinfer | 18134 | 1.20 / 0.18 / 0.18 | 1.26 / 0.18 / 0.21 |
| kda/kda_fused_decode | 11 | 1.20 / 0.03 / 0.17 | 1.23 / 0.05 / 0.19 |
| kda/fused_sigmoid_gating_delta_rule_update | 152 | 1.19 / 0.13 / 0.16 | 1.27 / 0.23 / 0.21 |
| kda/chunk_kda | 824 | 1.14 / 0.12 / 0.15 | 1.16 / 0.14 / 0.15 |
| kda/causal_conv1d_update | 409 | 0.94 / 0.20 / 0.14 | 1.12 / 0.24 / 0.19 |
| gdn/flashinfer_chunk_gated_delta_rule | 4529 | 1.13 / 0.13 / 0.14 | 1.16 / 0.13 / 0.14 |
| gdn/causal_conv1d_fn | 27483 | 0.90 / 0.10 / 0.14 | 0.90 / 0.10 / 0.13 |
| kda/fused_recurrent_kda_packed_decode | 76 | 1.02 / 0.18 / 0.13 | 1.17 / 0.19 / 0.15 |
| kda/causal_conv1d_fn | 866 | 0.96 / 0.15 / 0.09 | 0.96 / 0.17 / 0.09 |
| kda/fused_recurrent_kda | 179 | 1.01 / 0.12 / 0.08 | 1.05 / 0.11 / 0.08 |
| gdn/fused_recurrent_gated_delta_rule_packed_decode | 2181 | 0.94 / 0.10 / 0.07 | 1.13 / 0.22 / 0.12 |
| mamba2/selective_state_update_flashinfer | 66 | 0.94 / 0.08 / 0.07 | 1.02 / 0.14 / 0.08 |
| gdn/fused_sigmoid_gating_delta_rule_update_flashinfer | 462 | 0.95 / 0.11 / 0.07 | 1.11 / 0.12 / 0.10 |
| kda/fused_kda_decode | 44 | 1.01 / 0.03 / 0.02 | 1.04 / 0.05 / 0.04 |

**Summary.** The sum of the family median |rel err| goes from 5.51 to 4.90, while the median over families
is unchanged at 0.165.

**Collections that moved most:**
- GDN TRT conv rc20/rc29: 1.53/1.33 to 1.03/1.07, spread 0.64/0.41 to 0.16/0.17.
- KDA flashkda: vLLM dev 1.70 to 1.23; vLLM 0.31.0 1.16 to 1.01.
- KDA fused_recurrent_kda vLLM 0.31.0: 0.79 to 0.98, spread 0.29 to 0.12.

### Joint refit r3l

The command was `run_breadth.py --per-family 300 --forms waves --folds 3 --starts 3 --jobs 3 --init r3b --tag r3l`.
Results are in `results/breadth-h200_sxm-r3l.json` and `r3l.log`. Other groups' lowerings changed in the
same worktree between r3b and r3l, so the non-linear groups' deltas are not attributable to this round.

**Linear group, family medians:**
- in-sample 0.163 to 0.166
- S2 0.188 to 0.175
- budget share 13.4% to 12.6%

**Linear group, pooled rows (per_group):**
- in 0.171 to 0.155
- S1 0.188 to 0.160
- S2 0.208 to 0.187

**All groups, in / S2 (pooled):**

| group | r3b | r3l |
|---|---|---|
| attention | 0.237 / 0.266 | 0.234 / 0.256 |
| comm_misc | 0.213 / 0.214 | 0.229 / 0.282 |
| gemm | 0.130 / 0.141 | 0.133 / 0.142 |
| linear | 0.171 / 0.208 | 0.155 / 0.187 |
| mla | 0.152 / 0.165 | 0.154 / 0.162 |
| moe | 0.165 / 0.179 | 0.159 / 0.165 |
| sparse | 0.217 / 0.214 | 0.182 / 0.187 |

All families: median in 0.166 to 0.170, S2 0.178 to 0.179. No coefficient sits at a bound.

**Theta moves:** lat 124 to 235 ns, t_chain 130 to 117 ns, c_cta 1.12 to 0.97 us, t_launch 2.15 to 2.37 us.

**Linear families in r3l, in / S2:**
- fused_qkvzba 0.67 / 0.67
- gdn conv_update 0.64 / 0.61
- mamba2 token-major 0.37 / 0.39
- mamba2 conv_fn 0.08 / 0.14
- mamba2 conv_update 0.07 / 0.10

### Left unexplained (not tuned)

- **Repeat_n=10 graph floor, the largest single residual in the group.**
  - **What the data shows.** Within one table and one shape, GDN `causal_conv1d_update` takes 1.5-2.0 us per
    call in the vLLM/SGLang rows (repeat_n=10: ten calls in one graph) but 3.7-4.3 us in the TRT-LLM rows
    (repeat_n=1: one call per replay). The kernels differ, but both are one tiny CTA wave.
  - **Why.** With repeat_n=1 the replay loop is bound by the host's graph-launch interval. With repeat_n=10
    the loop measures the device's per-kernel gap.
  - **Where the error lands.** The schema has one `t_launch`, and the fit holds t_launch + c_cta at about
    3.3 us. This alone puts every repeat_n=10 decode/update row about 2x high. That covers the fused_qkvzba
    and conv_update medians of 0.5-0.65, and their B=1 ratios of about 0.5.
  - **What is needed.** A per-replay host term (time = max(host interval / repeat_n, device)) in launch.py.
    That is not a lowering change.
- **Decode kernels after L2 residency.** Packed decode, FI bf16 decode and the KDA recurrent/update kernels
  now predict 10-30% fast in the 15-40 MB working-set band.
  - **The data.** In that band the measured rate stays about 3.5-4 TB/s, so there is no visible L2 speedup.
    Example: packed decode at B=8-16, Hv=32.
  - **The gap.** These are low-MLP one-warp CTAs. The evaluator caps HBM per SM (bw_sm) but has no per-SM
    cap on L2-served bytes, so once DRAM bytes become L2 hits nothing bounds them.
  - **Disposition.** This is an evaluator gap; the protocol fact is kept.
- **Mamba2 token-major.** The measured cost is 0.57 us per token per CTA, linear in tokens from L=1 to kL.
  - **Against the code.** The code issues the kU=4 token loads of an iteration together. The kernel
    declares `__restrict__` and the loads are not hoisted across iterations, so the code gives one
    dependent trip per 4 tokens. That predicts a quarter of the slope.
  - **Status.** Not resolvable without SASS. The median is still 1.74.
- **FlashInfer fused prefill.** It is measured at 3.1 us per 64-token block when one CTA runs per SM,
  against 2.35 us predicted.
  - **The likely binding path.** The aux WG's inverse runs concurrently and is pipelined ahead of the math
    WGs. That chain is the 8x8 elimination, 3 blockwise mma.sync merge levels and 5 named barriers
    (ampere/collective/flat_collective_inverse.hpp:85-114).
  - **The gap.** The schema adds chains to work instead of taking the max of two concurrent pipelines,
    so this is left out.
- **Still guessed.** Every Triton register count (no Triton/ptxas on this host). This includes the Triton
  conv occ 8, the kkt_solve config of S14 FLA, and the SSD autotune winners.
  - **S14 FLA chain spread 0.52.** This collection is UNVERIFIABLE and shows erratic large-shape jumps.
  - **SSD autotune.** The keys (chunk_size, hdim, dstate) exclude the shape, so the winner is fixed by the
    first shape of each key. One representative config per kernel remains; as alts the five kernels'
    configs multiply to about 10^4.

## Round 3b (frozen snapshot; measured/predicted at the r3b theta, no refit)

- **`_g_conv_triton` and `_kda_conv_fwd`: `dep=3` -> `u_gdep = 2 + min(L, 8)`.** The token loop is serial, with
  one load per iteration whose result the next step needs (vllm@v0.30.0
  `vllm/model_executor/layers/mamba/ops/causal_conv1d.py:422-444`). That gives about 8 dependent loads per
  program, plus the state and weight prologue.
  - gdn/causal_conv1d_fn mare 0.128 -> 0.137
  - kda conv_fn 0.094 -> 0.090
  - kda conv_fn_qkv3 0.246 -> 0.290
  - The increases are at small L, where the repeat_n floor (launch.py, comm agent) dominates. The change is
    kept because it is code-derived.
- **Mamba2 token-major conv, 0.57 µs/token, unexplained.**
  - T29 `causal_conv1d` CC:727-782 batches the kU=4 loads (`__restrict__`), so one dependent trip covers
    4 tokens.
  - ALU (frcp_rn, expf) is about 0.1 µs/token.
  - The 4x gap needs the TRT-LLM rc29 cubin SASS. No source-level count reaches it.
- **flashkda_fwd: no structural change.**
  - Small L is under-predicted 1.4-2x. The collector is repeat_n=1 in a CUDA graph (aisim@40bc989a9
    `collector/vllm/collect_kda.py:314-315`), which is the graph-replay floor (launch.py, comm agent).
  - Long L with B·H < SMs is over-predicted up to 1.9x (B=1: 0.52). There K2 runs one CTA per SM and is
    latency-bound. Its 11 dependent mma.sync k-steps per chunk (fwd_kernel2.cuh @17a037d9 :636-790; state
    resident in registers, phase 6 :780-830) are the tensor work itself. The waves form adds u_chain·t_chain
    to the tensor time, so this is double-counted: an evaluator/convention issue shared with
    `lower_attention.mma2_kchain`, not changed here.
  - Re-read at a3e42bbb: the K2 fp32 state buffer is a union with the pipeline stages
    (`SharedStorageK2`, fwd_kernel2.cuh:62-100), so occ 2 stands.
- **chunk_kda: no change.** The launch list was re-read at sglang@v0.5.20 (`kda.py:1083-1240`,
  `chunk_intra.py:914-1058`) and matches.
  - 0.5.16 is 1.13. 0.5.20 is 1.19, rising to 1.2-1.5 at large T. That rise is spread over the Triton
    kernels with guessed occupancy (`_KDA_GUESS_OCC_TRITON`). Registers come from the CI compile agent.

## Round 3d (mamba2 token-major conv; r3x-physical theta with the timing harness, no refit, frozen snapshot)

- **`_m2_conv_token_major` u_cc per element-token: 12 → 40.5 (`M2_TM_ISSUE_UNITS`).** The count is from
  TensorRT-LLM@v1.3.0rc29 `causalConv1d.cu` `causal_conv1d_channellast_fwd_kernel`, vectorised kE=8, width 4,
  default SiLU mode 1 (`:402-406`). Per element-token:
  - unpack: 1
  - bias + 4 FFMA: 4
  - `__expf`: FMUL + MUFU
  - FADD: 1
  - `__frcp_rn` (the source comment says it expands to about 10 instructions, MUFU included): 10
  - FMUL: 1
  - bf16 pack: 0.5
  - sliding-window MOVs per 4-token iteration (the token loop is not unrolled): 0.75

  That is 20.25 issue slots in total, 2 of them MUFU. The kernel is issue-bound, and one lane-instruction is
  2 FP32-op units, so 40.5. The old count of 12 priced only the FMAs.
- **Effect: family 1.875 / 0.496 / 0.467 → 1.572 / 0.515 / 0.402.** Rows with L ≥ 2k are now 1.0-1.16.
- **Remaining:**
  - Few-CTA rows (B·L ≤ 512, under 1 CTA per SM) are 2-4x under. Measured is about 3 µs per 4-token
    iteration for a lone CTA, against about 1.1 µs from one load trip plus issue.
  - Many-exit varlen rows (B=64, L ≥ 256) are about 0.67.
  - Both need the rc29 SASS (queued with CI).
