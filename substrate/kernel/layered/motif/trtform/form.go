// Original to blis. EXPERIMENTAL (substrate/registry/experiments/invariance/DESIGN_R4.md §2.3, §2.7.2, Layer 3).

// Package trtform is the measured form of the kernels FlashInfer ships for compute capability 10 as compiled
// binaries, without source (TRT-LLM's generated attention and fused experts). Their work per unit cannot be read, so
// it is fitted, on B200 rows only; the other Blackwell chips are predicted from the same numbers. TritonChunk,
// TritonExperts, CuteChunk and CuteDecode are the forms here of kernels with source, whose instruction counts a compiler
// decides at run time.
//
// It is a file on the pricing path where a numeric constant may appear (the P1 test's allowlist,
// internal/repocheck/layered_rules_test.go). None is a time: each is a count of SM clocks, of dependent round
// trips or of bytes per byte, which θ and the chip's clock price. They are variables, so a use site holds no constant;
// nothing assigns them.
package trtform

import "github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"

// AttentionForm is a generated attention launch.
type AttentionForm struct {
	// A decode: round trips per launch, SM clocks per wave of (request, KV head) and of (request, query head) pairs over
	// the SMs, and HBM traffic over the cache bytes read, for a bf16 and an fp8 cache. The waves and the read overlap.
	DecodeTrips, DecodeKV, DecodeQ, ReadBF16, ReadFP8 float64
	// A prefill is bound by its scores, not by the tensor pipe: at a fixed score count, head dimension 128 costs 11%
	// more than 64. Round trips per launch, SM clocks per score outside and inside the exponential unit (the second
	// divided by ExpRate), the factor of scores evaluated over a causal triangle, the key rows a window or a triangle's
	// edge is widened by, HBM traffic over the query, key, value and output bytes.
	PrefillTrips, ScoreClocks, ExpClocks, Causal, Tile, IO float64
}

// ExpRate is the exponential unit's throughput over compute capability 10.0's: NVIDIA doubled it on Blackwell Ultra
// (https://developer.nvidia.com/blog/inside-nvidia-blackwell-ultra-the-chip-powering-the-ai-factory-era). A capability
// not listed runs at 1.
var ExpRate = map[string]float64{"10.3": 2}

// Attention is fitted on AISimulate's attention tables (vllm 0.25.0, commit 8ae6b658): the decode on 21122 B200 rows
// (theta/family_bw/fit/att4.py; median error 6.8%, and with the same numbers B300 6.6%, GB200 8.7%, GB300 7.9%), the prefill on every fourth of 41680 rows of B200 and of B300, whose difference
// separates the exponential unit from the rest (ultra_fit.py). ExpClocks comes out at 1/15.6: 16 exponentials per
// clock and SM. Median prefill error 13.6% on B200 and 15.3% on B300; 14.8% on GB200 and 14.4% on GB300, not fitted.
var Attention = AttentionForm{
	DecodeTrips: 40.1, DecodeKV: 2196, DecodeQ: 56.3, ReadBF16: 1.072, ReadFP8: 1.162,
	PrefillTrips: 55.1, ScoreClocks: 0.0313, ExpClocks: 0.0639, Causal: 1.048, Tile: 145.2, IO: 3.24,
}

// LatentDecodeForm is the generated decode over one shared latent cache row (FlashInfer trtllm_batch_decode_with_kv_cache_mla).
type LatentDecodeForm struct {
	// Round trips per launch and per doubling of the keys above 256, SM clocks per query tile and per query head of a
	// request, HBM traffic over the cache bytes for a bf16 and an fp8 cache, and the share of the cache each further
	// query tile of a request reads again.
	Trips, KeyTrips, Tile, Head, ReadBF16, ReadFP8, Again float64
}

// LatentDecode is fitted on 4706 B200 rows of AISimulate's generation_mla_perf (sglang 0.5.21, commit 8ae6b658;
// theta/family_bw/fit/mla_decode.py): median error 5.5%, and with the same numbers B300 8.1%, GB200 6.4%, GB300 6.8%.
var LatentDecode = LatentDecodeForm{Trips: 45.25, KeyTrips: 7.075, Tile: 7370, Head: 157.4, ReadBF16: 1.305, ReadFP8: 1.166, Again: 0.44}

// SparseForm is the latent attention over chosen cache rows with one query token a request, as a sparse prefill runs it
// (thousands of rows a launch): SM clocks per cache row read by a token, and per query head on such a row.
type SparseForm struct{ Key, HeadKey float64 }

// Sparse is fitted on 1956 B200 rows of AISimulate's dsa_context_module_perf (sglang 0.5.21, GLM-5.2 with its indexer
// skipped, commit 8ae6b658; theta/family_bw/fit/dsa.py), less the module's dense projections: median error of the module
// 2.7%, and with a fit of its own on each chip the first number moves by less than 8% on B300, GB200 and GB300.
var Sparse = SparseForm{Key: 21.2, HeadKey: 0.127}

// TopKForm is SGLang's fused top-k with its index remap (sgl_kernel fast_topk_transform_fused): SM clocks per row, and per
// score of the row. A row no longer than k only writes its indices.
type TopKForm struct{ Row, Score float64 }

// TopK is fitted on 1572 B200 rows of AISimulate's glm5_topk_module_perf whose scores differ (sglang 0.5.14, score_mode
// top_last, commit 8ae6b658; theta/family_bw/fit/dsa.py): median error 9.3%; a fit of its own on each chip gives 3250 to
// 3520 and 0.39 to 0.42. Scores all equal (score_mode flat), which no served token has, cost 10950 and 0.767.
var TopK = TopKForm{Row: 3440, Score: 0.415}

// LatentPrefillForm is a causal attention launch at query and key head dimension 192 and value dimension 128 (a latent
// model's prefill).
type LatentPrefillForm struct {
	// Round trips per launch and per doubling of the queries above 64, SM clocks per score outside and inside the
	// exponential unit (as AttentionForm), the key rows the triangle's edge is widened by, SM clocks per head of a request.
	Trips, QueryTrips, ScoreClocks, ExpClocks, Edge, Head float64
}

// LatentPrefill is FlashInfer's generated kernel (trtllm_ragged_attention_deepseek), fitted on the bf16 rows of
// context_mla_perf of B200 and B300, whose difference separates the exponential unit (theta/family_bw/fit/mla_prefill.py): median
// error 5.9 and 6.1%; GB200 7.3% and GB300 7.5%, not fitted.
var LatentPrefill = LatentPrefillForm{Trips: 52.97, QueryTrips: 18.88, ScoreClocks: 0.0993, ExpClocks: 0.0367, Edge: 856.5, Head: 5404}

// LatentPrefillFA4 is FlashAttention 4 on the same problem. No table times it alone: it is the difference of vLLM
// 0.25.0's mla_context_module_perf rows on its two prefill backends, FLASH_ATTN and TRTLLM_RAGGED, at the same shapes on
// B200 (4068 pairs; residual 1.5% of the module). The exponential unit's share is LatentPrefill's.
var LatentPrefillFA4 = LatentPrefillForm{Trips: 52.97, QueryTrips: 18.88, ScoreClocks: 0.0635, ExpClocks: 0.0367, Edge: 10.9, Head: 11740}

// FP4LinearForm is FlashInfer's CuTe DSL NVFP4 linear with its activation quantization, whose tile is chosen at start-up
// by timing.
type FP4LinearForm struct {
	// The tile's rows, columns and depth step; round trips per launch, SM clocks per step and per tile, and HBM traffic
	// over the operand bytes.
	Rows, Cols, Depth     int64
	Trips, Step, Tile, IO float64
}

// FP4Linear is fitted on 20128 B200 rows of AISimulate's gemm_perf (vllm 0.25.0 FlashInferCuteDslNvFp4LinearKernel, commit
// 8ae6b658, N and K from 256 and 512; theta/family_bw/fit/nvfp4_linear.py): median error 6.4%, B300 7.7%, GB200 7.6%,
// GB300 7.7%.
var FP4Linear = FP4LinearForm{Rows: 128, Cols: 64, Depth: 128, Trips: 29.9, Step: 143.0, Tile: 592.7, IO: 0.336}

// MXFP8Linear is the same launcher's MXFP8 linear, which no public table times: FP4Linear's tile and trips, with the clocks
// and traffic of the fp8 tensor-core instruction fitted on 9248 B200 rows of DeepGEMM's block-FP8 GEMM (vllm 0.25.0
// gemm_perf, commit 8ae6b658; theta/family_bw/fit/mxfp8_linear.py): median error 12.3%, B300 12.6%, GB200 14.3%, GB300 16.6%.
var MXFP8Linear = FP4LinearForm{Rows: 128, Cols: 64, Depth: 128, Trips: 29.9, Step: 234.9, Tile: 1104, IO: 0.906}

// FP4LinearCutlass is FlashInfer's CUTLASS NVFP4 linear, which the engines ran before the CuTe DSL one: its time grows with
// depth and hardly with the rows of a small step. It is fitted on 20128 B200 rows of AISimulate's gemm_perf (trtllm 1.3.0rc29
// torch_flow, commit 8ae6b658; theta/family_bw/fit/nvfp4_linear_cutlass.py): median error 7.9%, B300 12.6%, GB200 8.6%,
// GB300 13.0%.
var FP4LinearCutlass = FP4LinearForm{Rows: 128, Cols: 128, Depth: 128, Trips: 30.5, Step: 407.7, Tile: 0, IO: 1.266}

// MXFP8LinearCutlass is that launcher's MXFP8 linear, which no public table times: FP4LinearCutlass with the clocks the fp8
// instruction takes beyond the 4-bit one in MXFP8Linear, over tiles twice as wide.
var MXFP8LinearCutlass = FP4LinearForm{Rows: 128, Cols: 128, Depth: 128, Trips: 30.5, Step: 591.5, Tile: 0, IO: 1.266}

// BlockSparseForm is vLLM's MiniMax-M3 attention: the index scores, the block top-k and the attention over the chosen
// blocks. SM clocks unless said otherwise; an index head is one key-value head.
type BlockSparseForm struct {
	// A decode: HBM traffic over the index keys read, clocks per request and index head of the top-k, clocks per request
	// of the attention and per query head and chosen key, and the round trips the launches wait beyond their own.
	DecodeIO, DecodeTopK, DecodeRow, DecodeKey, DecodeTrips float64
	// A prefill: clocks per index score, per token of the top-k (and per index head), per request of the block lists,
	// per query head and chosen key, per query head and token, and the round trips.
	Score, TopK, TopKHead, Lists, Key, Query, Trips float64
}

// BlockSparseTriton scores and selects a decode's blocks in Triton kernels (vLLM up to v0.24.0), BlockSparseBuffer scores in
// CuTe DSL and selects over one buffer of 8192 blocks a token (MAX_K_TILES, nvidia/indexer_msa.py, after it). They are fitted
// on B200 rows of AISimulate's msa_generation_module_perf (1472) and msa_context_module_perf (1360, at most 32768 tokens) of
// vllm 0.24.0 and 0.30.0 (commit 8ae6b658), less the module's linears (theta/family_bw/fit/msa.py). Median error of the
// module, decode and prefill: B200 4.7 and 5.3% (0.30.0: 5.4 and 5.6), and not fitted, B300 6.9 and 7.6 (8.3 and 8.2), GB200
// 5.0 and 6.6 (6.5 and 8.2), GB300 5.0 and 6.9 (7.7 and 9.2). The module's fixed time is that of fewer launches than it
// makes, since they overlap; the round trips are what is left of it, or 0.
var (
	BlockSparseTriton = BlockSparseForm{
		DecodeIO: 1.126, DecodeTopK: 7308, DecodeKey: 1.836, DecodeTrips: 5.2,
		Score: 0.2092, TopK: 1450, TopKHead: 758, Lists: 161240, Key: 0.1346, Query: 315, Trips: 195,
	}
	BlockSparseBuffer = BlockSparseForm{
		DecodeIO: 1.109, DecodeTopK: 6711, DecodeRow: 52115, DecodeKey: 2.392,
		Score: 0.388, TopK: 307, TopKHead: 2636, Lists: 204830, Key: 0.2279, Query: 310.3, Trips: 167,
	}
)

// TritonFP8Form is SGLang's Triton block-FP8 linear: its tile, how many tiles share an SM, round trips per launch, SM clocks
// of a tile's depth step alone, and the bytes per SM clock at which all running tiles load their operands.
type TritonFP8Form struct {
	Rows, Cols, Depth, Share int64
	Trips, Step, Load        float64
}

// TritonFP8 is fitted on 1702 B300 rows of AISimulate's gemm_perf (sglang 0.5.20 sglang_triton_w8a8_block_fp8, commit
// 8ae6b658, K from 512 to 16384; theta/family_bw/fit/triton_fp8.py): median error 7.9%, GB200 9.8% and GB300 10.0%, not
// fitted. The tile is the kernel's default (fp8_kernel.py w8a8_block_fp8_matmul_triton@v0.5.12).
var TritonFP8 = TritonFP8Form{Rows: 64, Cols: 128, Depth: 128, Share: 8, Trips: 10.4, Step: 1337.8, Load: 3864.8}

// L2LoadForm is what the L2 cache delivers, in bytes per SM clock: to one SM, and to the whole chip.
type L2LoadForm struct{ SM, Chip float64 }

// L2Load is DeepGEMM's own model of a Blackwell or Hopper GPU, which its tile selection uses
// (https://github.com/deepseek-ai/DeepGEMM csrc/jit_kernels/heuristics/sm90.hpp:212: min(64. * num_sms, 8e6 / 1.3e3)).
// It is not fitted here.
var L2Load = L2LoadForm{SM: 64, Chip: 8e6 / 1.3e3}

// ExpertsForm is the fused experts of one weight and activation type: the depth of a work tile's step, SM clocks per
// step, the factor of a step above 32 rows, clocks per CTA and per launch, and the HBM traffic over the bytes of the
// token rows the launches write and read. Where Row is set, a step takes Row clocks per token row of the tile instead of
// Step and Wide.
type ExpertsForm struct {
	Depth                      int64
	Step, Wide, CTA, Fixed, IO float64
	Row                        float64
}

// Experts is fitted on AISimulate's B200 rows (vllm 0.25.0 moe_perf, balanced routing, commit 8ae6b658: 324, 3537
// and 324 rows; theta/family_bw/fit/trt4.py: median error 6.4, 15.2 and 7.1%; with the same numbers B300 6.4, 14.4 and
// 7.7%, GB200 5.9, 14.6 and 8.5%, GB300 7.3, 14.2 and 9.0%). Clocks are at the 1.965 GHz the fit used. An IO of 1 was
// kept where freeing it changed nothing.
// The fp8 entry is the kernel for one quantization scale per block, the layout of every fp8 checkpoint lowered here. The
// 3537 rows above mix it with the kernel for one scale per tensor, which is up to three times faster; it is refitted on its own
// 1269 rows (theta/family_bw/fit/trt_row.py): median error B200 7.5%, and not fitted, B300 7.7%, GB200 8.1%, GB300 8.2%, and
// SGLang 0.5.21's rows of the same kernel 8.6, 8.1, 8.3 and 8.6%.
var Experts = map[plan.Dtype]map[plan.Dtype]ExpertsForm{
	plan.DtypeMXFP4: {
		plan.DtypeBF16: {Depth: 16, Step: 37.26, Wide: 2.68, CTA: 1175, Fixed: 11527, IO: 2.68},
		plan.DtypeFP8:  {Depth: 32, Step: 5.70, Wide: 8.00, CTA: 376, Fixed: 23207, IO: 1},
	},
	plan.DtypeFP8: {plan.DtypeFP8: {Depth: 32, Row: 2.269, Fixed: 21931, IO: 0.492}},
	// int4 weights with a bf16 scale per 32 elements, bf16 activations: 108 B200 rows of Kimi-K2.5's shape, sglang 0.5.21
	// (theta/family_bw/fit/trt_int4.py; median error B200 4.7%, and predicted with these numbers B300 8.9%, GB200 9.5%,
	// GB300 11.4%).
	plan.DtypeINT4: {plan.DtypeBF16: {Depth: 64, Step: 237.8, Wide: 1.544, CTA: 0.5, Fixed: 10552, IO: 0.05}},
	// NVFP4 weights and activations: 2214 of the same rows (theta/family_bw/fit/trt_nvfp4.py; median error B200 14.3%,
	// and predicted with these numbers B300 13.5%, GB200 15.6%, GB300 15.9%).
	plan.DtypeNVFP4: {plan.DtypeNVFP4: {Depth: 64, Step: 7.32, Wide: 8.00, CTA: 0.5, Fixed: 5859, IO: 1}},
	// bf16 weights and activations: 1836 of the same rows (theta/family_bw/fit/trt_bf16.py; median error B200 10.9%,
	// and predicted with these numbers B300 10.7%, GB200 12.0%, GB300 11.8%).
	plan.DtypeBF16: {plan.DtypeBF16: {Depth: 32, Step: 24.92, Wide: 4.50, CTA: 0.5, Fixed: 8267, IO: 1}},
}

// FP8LinearStep is the SM clocks a depth step of FlashInfer's fp8 linear takes at least, on tiles of at most 32 rows: the
// experts' step before their two fp8 kernels were told apart. The linear's operand load bounds a long prompt instead.
var FP8LinearStep = 20.97

// TunerOpsPerClock is one SM's peak tensor-core operations per clock at compute capability 10, by which the tile
// FlashInfer's autotuner picks is predicted: bf16 at the B200 datasheet rate, 2250 TFLOPS over 148 SMs at 1.98 GHz (fp8
// doubles both it and the step's depth). It only ranks tiles.
var TunerOpsPerClock = 7680.0

// TritonChunkForm is the Triton chunk_gated_delta_rule of flash-linear-attention, as SGLang launches it
// (python/sglang/srt/layers/attention/fla/chunk.py chunk_gated_delta_rule_fwd at v0.5.14): the beta and h, inverse,
// w and u, s-u-w and output programs, one per (request, value head, 64-token chunk), and the state scan, which walks
// the longest request's chunks in turn. SM clocks: Launch the seven launches, Walk each chunk of the longest request,
// Chunk one (request, value head, chunk) on one SM.
type TritonChunkForm struct{ Launch, Walk, Chunk float64 }

// TritonChunk is fitted on AISimulate's B200 rows (sglang 0.5.14 gdn_perf, commit 8ae6b658: 4004 rows, median error
// 9.1%; theta/family_bw/fit/triton_gdn.py, which predicts B300 at 11.7%, GB200 12.2%, GB300 12.9%).
var TritonChunk = TritonChunkForm{Launch: 44705, Walk: 3363, Chunk: 29426}

// CuteChunkForm is FlashInfer's chunk_gated_delta_rule at compute capability 10 (flashinfer 0.6.18 gdn_prefill.py, its two
// CuTe DSL paths). SM clocks. Fused: Start once and Step a 64-token chunk of the longest request, in as many waves as the
// (request, value head) programs take over the SMs. Context-parallel: CPStart once, CPStep a chunk of one piece of the
// prompt, Fix a piece in the walk that joins them, Share a (request, value head, chunk) on one SM.
type CuteChunkForm struct{ Start, Step, CPStart, CPStep, Fix, Share float64 }

// CuteChunk is fitted on AISimulate's B200 rows (vllm 0.30.0 gdn_perf, kernel source chunk_gated_delta_rule_flashinfer,
// commit 8ae6b658: 4704 rows, median error 5.6%; theta/family_bw/fit/fi_gdn.py, which predicts B300 at 5.8%, GB200 5.4%,
// GB300 6.5%).
var CuteChunk = CuteChunkForm{Start: 33220, Step: 3749, CPStart: 59650, CPStep: 8040, Fix: 5760, Share: 3687}

// CuteDecodeForm is FlashInfer's one-token gated_delta_rule on a bf16 state pool at compute capability 10
// (gdn_kernels/gdn_decode_bf16_state.py): SM clocks a (request, value head, token) on one SM, and HBM traffic over the state's bytes.
type CuteDecodeForm struct{ Head, Read float64 }

// CuteDecode is fitted on AISimulate's B200 rows (sglang 0.5.17 gdn_perf, flashinfer_gated_delta_rule_decode, commit
// 8ae6b658: 52 rows, median error 13.9%, most of it at few requests; the same script predicts B300 at 16.2%, GB200 13.8%,
// GB300 15.8%).
var CuteDecode = CuteDecodeForm{Head: 688, Read: 1.018}

// TritonExpertsForm is triton_kernels' matmul_ogs over MXFP4 weights and bf16 activations at compute capability 9, where
// the kernel expands the weights on the CUDA cores (vLLM's default gpt-oss experts there). A work tile walks its depth in
// block_k chunks. SM clocks: Launch once per launch, Step per chunk (256 output rows of weights read and expanded), Row per
// chunk and token row.
type TritonExpertsForm struct{ Launch, Step, Row float64 }

// TritonExperts is fitted on AISimulate's H200 rows with balanced routing (vllm 0.24.0, 0.25.0 and 0.30.0 moe_perf, commit
// 8ae6b658: 648 rows, median error 4.0%; theta/r13/fit/triton_ogs.py, which predicts H100 at 3.1% and H200's skewed
// routing at 5.5%, neither fitted).
var TritonExperts = TritonExpertsForm{Step: 1395, Row: 16.78}

// TritonExperts36 is the form of triton_kernels v3.6.0: v3.5.1's with one factor on both counts and a fixed cost per
// launch, two numbers fitted on H200 rows of vllm 0.19.0 (216 rows, median error 5.2%, 13.7% with v3.5.1's numbers).
var TritonExperts36 = TritonExpertsForm{Launch: 20434, Step: 1546, Row: 18.60}

// SGEMMCall is the SM clocks one cuBLAS fp32 GEMM (torch F.linear at the default matmul precision) takes before its
// products: its time is flat, about 16 us, up to 64 token rows whatever the operand sizes. One number fitted on 60 H200
// timings of six router shapes at 8 to 4096 tokens (https://github.com/vllm-project/vllm/issues/63650): median error
// 5.4%, 51% without it; the same number predicts that issue's ten H100 timings at 4.7%.
var SGEMMCall = 18000.0

// FusedWait is the link round trips a GPU of compute capability 10 waits for the slowest one in a fused all-reduce. The
// public rows time GPUs that arrive together; a serving step's do not. It is the one number here fitted on end-to-end
// runs: 12 gpt-oss-120b B200 setups of vLLM v0.22.0 at 4 and 8 users (experiments/invariance/e2e/PREREG4.md, amendment
// OO), and kept because the median error of the other 79 fell.
var FusedWait = 0.64
