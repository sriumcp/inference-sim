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
  dispatch selects with `Version2312` and NVLS disabled (`cmd/sglang_layered.go`, `ncclsel.RuleIn`):
  SGLang sets `NCCL_NVLS_ENABLE` to `int(enable_nccl_nvls or enable_symm_mem)`, 0 by default, when the
  variable is unset (`entrypoints/engine.py:1959-1967`), and the image sets none.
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
Layer 6. This section is Kimi-K2.5 on sm_9x (fa3, page size 1, bf16 KV, no PP/CP), at tensor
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

### Kimi-K2.5 on compute capability 10

`lower/forward_deepseek.go` lowers it with the DeepSeek-V3 family: `trtllm_mla` over a bf16 cache, `flashinfer_trtllm` experts over
int4 weights (`compressed_tensors_w4a4_mxint4_moe.py`: one call that routes, runs both products and reduces), bf16 linears, at
tensor parallelism alone or with attention data parallelism over every rank. The class is not `DeepseekV3ForCausalLM`, so its
prefills stay in breakable graphs (`cuda_graph_hook.py:285-317`), where the backend hands them to FlashInfer's planned wrapper
(`trtllm_mla_backend.py` init_forward_metadata, `fallback_to_flashinfer_impl`). SGLang passes that wrapper its flat metadata, whose
layouts are "split": every backend but FA2 refuses them (`flashinfer/mla/_batch_mla/_wrapper.py`, `_backends/*` requires_packed_*
@v0.7.4), so a captured prefill runs `include/flashinfer/attention/mla.cuh` (`mla.KernelPlannedFA2`). A step past the captured
8,192 tokens runs eager and multi-head, as DeepSeek-R1's. Assumptions:

- The host's schedule is walked as written; a step's requests are taken at their mean lengths.
- `mma.sync` runs at the family's fitted rate for it (eps_mma2). Its shared-memory reads are counted beside it.
- Not priced: the plan's copies of the step's lengths to the host, and its int32 page list.

### gpt-oss and MiniMax-M2 (grouped-query attention over routed experts, tp 8)

`lower/forward_gqamoe.go` lowers both on sm_90 and sm_100 over a bf16 cache: gpt-oss with MXFP4 experts at tensor
parallelism, plain or drafting with an EAGLE3 head of its own checkpoint, and MiniMax-M2 with block-FP8 weights, plain or
with attention data parallelism. Assumptions:

- FlashInfer's mixed-input CUTLASS tactic (MXFP4 weights, bf16 activations, sm_90) is the autotuner's: the rule takes the
  smallest token tile that holds an active expert's expected rows, a feature tile of 128 and the smallest K tile.
  Its warp-groups unpack the weights at 15 operations for 8 of them and scale each 32-element group's partial sum once.
  No public kernel timing covers it. Unverified.
- The clamped SwiGLU counts 12 operations per element, from its clamps, alpha, beta and conversions. Unverified.
- The cache write is its own launch: the one fused with the rotary embedding refuses a pool with a sliding window.
- MiniMax-M2's experts run on Triton's default tiles: SGLang ships no tuned file for 32 local experts by 1536.
- The drafter's projection of the target's hidden states runs once a step, at the end of the target's forward.

### Triton attention, FA3 and attention data parallelism (Qwen3.5)
- `attention_backend triton` on compute capability 10 (`dispatch/tritonattn.go`, motif ids 175 and 176): a warp's instructions, barriers,
  registers and shared memory are compiled (`lowering/sglang_triton_attention.py`, Triton 3.8.0, head widths 128 and 256).
  Compiled with 16 query heads per key-value head; a group of 4 differs by 3% a step. No public timing of these kernels exists, so
  the price is not checked against one. Assumed: a prompt step waits for the key's index, the keys and the values in turn;
  a decode step waits for the index only, its keys being prefetched. `get_num_kv_splits` is evaluated at the batch's mean context.
  The step's `get_num_kv_splits` and `kv_indices` launches are not priced.
- Refused on Triton attention: drafts, an fp8 cache, key splits other than the default 8.
- Under attention data parallelism each rank mixes its own tokens and the experts run over the group's, between a gather and a scatter
  (as GLM-5.2). FA3 on Hopper is vLLM's decision at page 1.

### Nemotron-H (Nemotron-3 Super)

`lower/forward_nemotron_h.go` lowers NemotronH at tensor parallelism alone, with the radix cache off, Triton Mamba over an
fp32 state and either no speculative decoding or the checkpoint's own MTP drafter as an EAGLE/NEXTN chain at top-k 1
(`num_draft_tokens` = steps + 1, single-layer): on sm_90 in bf16 with fa3, page size 1, bf16 KV and `flashinfer_cutlass`
experts; on sm_100, at c4af57ff alone, in bf16 or NVFP4 with `trtllm_mha`, page size 64, bf16 or fp8 KV and
`flashinfer_trtllm` experts. Every other deployment is refused naming Layer 6. Assumptions on sm_100:

- A checkpoint's graph does not record a KV-cache algorithm, which `kv_cache_dtype auto` would follow. `auto` is priced as bf16.
- FlashInfer's per-tensor `bmm_fp8` is cuBLASLt's product, closed. It runs the bf16 product's tiles at the fp8 tensor rate, with
  the bf16 product's measured loop step; every price is marked extrapolated.
- The experts' relu2 is inside the up product (`trtform.ExpertFormat.Ungated`, counted). The routing with the fp32 bias and the
  scaling are inside FlashInfer's call. The bf16 experts take its default tile, as every format but the 4-bit ones here.
- The prefill is eager: `supports_hybrid_prefill_graph` (`models/nemotron_h.py:853-862`) reads the user's own flag, None by default.

Assumptions on both, and on sm_90:

- The chunked scan's kernels (chunk state, bmm, chunk scan, state passing, cumsum) are autotuned on
  the head dims, so the process keeps the config fastest at its warm-up request; the rule takes the
  config that spreads one chunk over the most programs (`dispatch/mamba2.go`). Unverified.
  `selective_state_update` (BLOCK_SIZE_M 8, one warp) is fixed in source and verified.
- FlashInfer's bf16 `cutlass_fused_moe` tactic is the autotuner's. The rule takes swap-AB with the
  smallest token tile of {16, 32, 64, 128, 256} holding an active expert's expected rows while they
  are at most 128, else 128x128 (`substrate/kernel/layered/dispatch/fimoe/unscaled.go`). Unverified.
- The router's top-k is the JIT Triton `moe_fused_gate` (512 experts, top 22, one group); it is
  priced on the grouped-top-k motif through the experts role's routing alias.
- sgl-flash-attn3 `v1` on GQA takes vllm-flash-attn's Hopper decision (`fa3hopper`) at page 1,
  with no split cap and no ahead-of-time scheduling.
- The shared expert's main stream and the routed experts' alternate stream overlap perfectly
  (the compose rule's max over lanes), at every token count, as `_forward_core_shared_routed_overlap`
  launches them. Contention for SMs between the lanes is not priced.
- Host actions are Kimi's, plus the hybrid backend's `_replay_metadata` on a graphed decode
  (`hybrid_linear_attn_backend.py:856-898`): {3 ops, 4 views, 18 frames}, counted from those lines.
  The prefill runs eager whole, so no piecewise pieces are stated.
- MTP (EAGLE v2, `speculative/eagle_worker_v2.py`): the drafter (`models/nemotron_h_mtp.py`) is
  `Plan.DraftLayers`, which the core runs `Drafts.Chain` times a step. The first pass is the draft
  extend over the scheduled rows: 4 rows per verifying request, or the prompt rows of a prefill
  step. The later passes run one row per drafting request at its graph bucket.
  - The verify runs the Mamba conv and state updates over every row, with per-row intermediate
    writes. One commit then scatters the accepted state and conv window over all 40 layers
    (`mamba_state_scatter_triton.py`, kernel ids 160 and 161).
  - The verify's head samples every row. The verify is priced as greedy: it uses the argmax
    sampler and not the tree-verify kernel.
  - On a batch-keyed graph, a verify of n requests runs bucket(n) x 4 rows.
  - The draft passes on a prefill step follow the standard core's convention
    (`substrate/kernel/draft.go`).
  - Acceptance comes from the run (`--speculative-acceptance-length`).
  - SGLang's speculative host actions (draft and verify input prep, the accept-length bookkeeping)
    are not counted. The host chain is the plain decode's.

### MiniMax-M3.1-Flash (NVFP4, Blackwell) and its DSpark drafter

`lower/forward_minimax_m3.go` lowers MiniMax-M3 under quantization `minimax_m3_nvfp4` on sm_100 at tensor parallelism alone, with
the routed experts on `flashinfer_trtllm_routed` or on MegaMoE, a decode in full graphs, and no drafter or DSpark's. Every other
deployment is refused naming Layer 6. Assumptions:

- The sparse attention's kernels are priced with the constants fitted on the same library's FP8 kernels
  (`trtform.BlockSparseBuffer`), reading the packed cache's bytes. No public timing of the NVFP4 forms was found. Each verified
  row chooses blocks of its own, so it is priced as a decode of its own.
- A prefill unpacks every cached index key to FP8 before it scores (`_dequantize_prefill_nvfp4`): a streaming pass, 4 operations
  an element.
- The all-reduce fused with the residual and the norm (`layers/layer_boundary/fusions/custom_all_reduce_fusion.py`) runs up to 4 MiB
  of rows, outside prefill graphs. It is priced as TRT-LLM's fused all-reduce. The routed experts' last kernel, which SGLang
  folds into it, is priced apart.
- MegaMoE overlaps its dispatch, experts and combine inside one launch. They are priced one after another, an upper bound.
- The drafter's query rows attend the window and the whole block, and run as one-token decodes
  (`trtllm_mha_backend.py:2010-2034`). Its acceptance is sampled, so each step's kept logits are gathered whole over the
  vocabulary (`markov_sample.py:385-399`).
- The context commit is inside the decode's graph and eager in a prefill; its host time in the prefill is not counted.

### LongCat-Flash-Lite on compute capability 9

`lower/forward_longcat.go` lowers it at tensor parallelism with the experts split over the same ranks, on `fa3` over a bf16 cache and the
Triton experts, both of which `auto` resolves to. A layer (`models/longcat_flash.py`) is two of DeepSeek's latent attentions and two dense
MLPs in a row, with one routed MoE on the first MLP's input, whose output is added after the second; everything runs on one stream.
FlashInfer's all-reduce fusion is not enabled for the class, so each of the five sums a layer is SGLang's own all-reduce. Every step fits
the captures, so every prefill runs absorbed.

- **Zero experts.** The router scores 384, of which 128 compute nothing; a pick of one is sent to expert 0 with a zero weight
  (`kernels/ops/moe/ep_moe_kernels.py` zero_experts_compute_triton) and the Triton kernel multiplies its row all the same. The rank that
  holds expert 0 is thus the busiest: its even share of the routed picks and all of these. Taking every scored expert as picked alike, they
  are 4 of a token's 12 (`moe.Routing.Sink`). This share is the model's, and is assumed.
- **Router.** From 128 tokens (below: cuBLAS in TF32) HPC-Ops's `gemm_bf16xfp32`, whose weight is two bf16 halves (`gate.KernelHalves`):
  tiles, splits and warp groups are its source's (`src/gemm/sm90/entry.cc` select_config@ab1a4027). A step of its loop is priced by its
  products and reads; the wait it makes between the two products is not.
- **Top-k.** `torch.topk` over 384 scores (`gate.KernelRowTopK`, PyTorch v2.14.1 TensorTopK.cu, SortingRadixSelect.cuh): a block a row, two
  bits a pass. The passes are bounded by the sign, the exponent and log2 384 bits; the operations of a score are counted from the source.
- **n-gram embedding.** 12 table rows a token beside the word's, both all-reduced, a batched product to the hidden width and a mean.

### Mistral-Large-3 on compute capability 10

`lower/forward_mistral.go` lowers its FP8 and NVFP4 checkpoints at tensor parallelism on `trtllm_mla` over a bf16 cache and FlashInfer's
TRT-LLM experts. SGLang reads `params.json` as DeepSeek-V3's text model inside Pixtral's class (`hf_transformers/mistral_utils.py`), so
the layers are `models/deepseek_v2.py`'s, but the class is outside the lists that fuse the all-reduce with the norm and that capture a
multimodal model's prefill: the sums are SGLang's own all-reduce and prefills run eager, multi-head.

- **Choice of the experts.** Grouped, with no bias, so FlashInfer's kernel cannot make it (`layers/moe/topk.py` _can_bypass_trtllm_routing):
  the gate's scores go through `grouped_topk_gpu`, which Inductor compiles around two `torch.topk` (the best group of one, then 4 of 128).
  Eight launches are stated; the pointwise loops are taken as Inductor fuses them, by shared shape and data, not read from its output.
- **Experts.** compressed-tensors' own methods over the kernels DeepSeek-V3 (FP8) and ModelOpt (NVFP4) run, given ids. Neither defers the
  last reduction to add the shared expert's output, and no kernel fuses the shared expert's activation: both are ModelOpt's alone.
- **Linears.** FP8 blocks on FlashInfer's TRT-LLM products: the benchmark turns DeepGEMM off and `auto` falls to them
  (`layers/quantization/fp8_utils.py` _dispatch_auto_backend). NVFP4 on the 4-bit linear; its attention's projections are bf16.
- **Position scale.** Computed in six launches a step (`_get_llama_4_scaling`); the backend applies it only over an FP8 cache.

### Laguna (bf16, and NVFP4 by compressed-tensors, Blackwell)

`lower/forward_laguna.go` lowers Laguna on sm_100, at c4af57ff alone, at tensor parallelism over a bf16 cache. A layer whose
experts are stored in NVFP4 runs FlashInfer's CUTLASS fused MoE (`CompressedTensorsW4A4Nvfp4MoE` under `moe_runner_backend auto`);
one the method ignores runs Triton's. Below sm_100 the NVFP4 checkpoints run FP4 Marlin and are refused. Assumptions:

- The two NVFP4 products (`substrate/kernel/layered/motif/moe/ficutlass_nvfp4.go`) are CUTLASS's persistent block-scaled kernels:
  an SM streams each tile's operands and writes it while the next streams, at the 4-bit tensor rate and the shared speeds of
  `trtform`. Their tile is the autotuner's, taken as the fewest clocks of the busiest SM. No public timing covers them. Unverified.
- The gate runs `F.linear` over fp32 weights at torch's default precision, cuBLAS's SGEMM: SGLang declares no override for the model.
- `moe_routed_scaling_factor` and `moe_router_logit_softcapping`, which the graph does not carry, are LagunaConfig's defaults
  (1 and 0), where neither launches anything; another value would add one or three streaming launches a layer.
- The heads' gate counts PyTorch's four launches (cast, softplus, cast, product); a softplus is 3 operations and 2 special functions.

### Inkling (NVFP4, Blackwell, eight ranks)

`lower/forward_inkling.go` lowers Inkling on sm_100, at c4af57ff alone, at tp 8 as SGLang's nightly servers run it: `fa4` over a
bf16 cache in pages of 128, `flashinfer_trtllm_routed`, `--enable-torch-symm-mem`, the extra buffer of convolution states, and
full graphs for decode and prefill. Every other setting it names is refused. The graph carries no short convolution and no
relative bias; their sizes (`sconv_kernel_size` 4, `d_rel` 16, `rel_extent` 1024) are the checkpoint's `config.json`. Assumptions:

- FlashAttention 4's kernel (`motifs.FA4Bias`) takes the softmax loop, final stage and restart of TRT-LLM's generated prefill at
  the same tile (128 by 128, two query tiles a block); what the bias adds (its conversion, 512 clocks a tile, and a packed scale,
  64, on tiles past its reach) and the splits (`num_splits_heuristic`) are counted. A full layer's pool holds over 16384 tokens.
- An all-reduce in the symmetric buffer moves what PyTorch's multimem one does without its copies, whichever of SGLang's three
  in-place kernels its table names; the table gives the blocks. The fused decode kernel is a push whose copies the switch makes.
  The shared experts' output it also reads (a row a token) is not counted.
- The routed experts of layer 2, which the checkpoint leaves in bf16, run Inkling's own Triton functions: SGLang's Triton MoE
  at their blocks (16 rows up to 6144 routed rows, 128 above). Their one-launch preprocessing is priced as that MoE's sort.
- The bf16 linears are on cuBLAS, as in every other forward here, though `bf16_gemm_backend auto` prefers a CuTe kernel on sm_100.
- The log-scaling factor, computed once a step, and the queries it does not scale are not counted.
- The SWA pool's own token count bounds no admission (as for gpt-oss and Laguna).

### GLM-4.6 (bf16, Hopper and Blackwell)

`lower/forward_glm4moe.go` lowers GLM-4.6 at c4af57ff alone, tensor parallel over a bf16 cache: FlashAttention 3 and SGLang's
Triton experts on sm_90, TRT-LLM's attention and experts on sm_100 (`_glm4_moe_overrides`). No kernel is new. Assumptions:

- `use_qk_norm` and `norm_topk_prob`, which the graph does not carry, are true: the first as the checkpoint's configuration sets
  it, the second as the configuration class defaults. With the second TRT-LLM's kernel chooses the experts itself.
- SGLang ships no tuned Triton configuration for 160 experts of 192 rows, so `get_default_config` holds.
