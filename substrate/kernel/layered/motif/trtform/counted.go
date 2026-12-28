// Original to blis. EXPERIMENTAL (substrate/registry/experiments/invariance/DESIGN_R4.md §2.3, Layer 3).

package trtform

// The counts of FlashInfer's generated attention kernels at compute capability 10, read from the compiled kernels of its
// Apache-2.0 wheel (flashinfer_cubin 0.6.13, sha256 41e4848c2d09d220) and its launcher (fmhaKernels.cuh). No timing chose
// one; theta/family_bw/counted/LOG.txt says which rules were settled after timings were seen. SM clocks are the wait
// counts the assembler wrote, for one warp's pass of the loop.

// KeyTile is the keys of a generated attention kernel's step.
const KeyTile = 128

// DecodeTile is a decode kernel at one query tile: the softmax loop's clocks a key tile, and the final stage's clocks and
// dependent round trips a work tile.
type DecodeTile struct {
	Rows, KeyStep       int64 // queries a tile, keys a work tile's step takes (mTileSizeQ, mStepKv)
	Score, Final, Trips float64
}

// DecodeTiles are fmhaSm100fKernel_...H128PagedKv...{Q8,Q16,Q32}Kv128PersistentSwapsAbForGen and {Q64,Q128}...KeepsAbForGen.
// Every generation kernel steps 256 keys (flashInferMetaInfo.h mStepKv; 128 is the context kernels'). Its softmax loop runs an
// inner pass a key tile inside an outer pass a step, so Score is the inner pass and half of what the outer one adds.
var DecodeTiles = [...]DecodeTile{
	{8, 256, 627, 1291, 3.13}, {16, 256, 739, 1771, 4.12}, {32, 256, 1060, 2766, 6.45}, {64, 256, 1018, 1286, 2.48}, {128, 256, 1714, 1756, 2.86},
}

// LatentTiles are the same for ...HQk576HV512...: 8, 16 and 32 heads swapped, 64 in one block, 64 of 128 in each of a pair.
var LatentTiles = [...]DecodeTile{
	{8, 256, 609, 1368, 3.86}, {16, 256, 752, 1920, 4.98}, {32, 256, 895, 2472, 6.10}, {64, 128, 1291, 1382, 3.40}, {64, 128, 1409, 1006, 3.37},
}

// The rest of a decode launch: dependent round trips before its first tile (request length, block table, first keys), and to
// join the partial results of a split request (write, flag, poll, read); then PartialClocks and one trip a pass of
// PartialPass partial results.
const (
	FrontTrips    = 6
	JoinTrips     = 4
	PartialPass   = 4
	PartialClocks = 378
)

// PrefillTile is a prefill kernel (...Q128Kv128PersistentContext): query tiles a block, and clocks of its softmax loop a
// step beyond its exponentials at compute capability 10.0 and 10.3.
type PrefillTile struct {
	Dim        int64
	Tiles      int64
	Score      float64
	ScoreUltra float64
}

// PrefillTiles by head dimension.
var PrefillTiles = [...]PrefillTile{{64, 2, 562, 494}, {128, 2, 571, 409}, {256, 1, 616, 521}}

// A prefill tile's final stage: clocks, round trips, and the clocks to restart the pipeline for the next tile.
var (
	PrefillFinal   = 1398.0
	PrefillTrips   = 3.7
	PrefillRestart = 503.0
)

// ExpertRows are the token rows of the generated expert kernels' work tiles.
var ExpertRows = [...]int64{8, 16, 32, 64, 128}

// ExpertKernel is one generated expert product (bmm_..._Tr..., m128): the clocks and dependent round trips of a work tile's
// final stage, the depth of its step, the blocks of a cluster that split a tile's 128 output rows between them, and whether
// the next tile's products start under the final stage (NumStagesMmaAcrossWorkTile 2).
type ExpertKernel struct {
	Tail, Trips float64
	Depth, Pair int64
	Serial      bool
}

// ExpertFormat is the pair of products of one weight and activation format, by ExpertRows. Bytes are per element: a weight,
// an activation, an element the first product writes, and, where TMA unpacks the weights on their way into shared memory, a
// weight as the tensor cores take it (Streamed; 0: as stored). Flops is the tensor-core rate an SM a clock.
// Wait is the wait counts of one pass of the loop that converts the weights to bf16 (0: the tensor cores
// take them as stored). Inter and Hidden are what the engines round the intermediate and the hidden size up to.
type ExpertFormat struct {
	Weight, Activation, Written float64
	Streamed                    float64
	Flops, Wait                 float64
	Inter, Hidden               int64
	Deep, Largest               int64
	Up, Down                    [len(ExpertRows)]ExpertKernel
	Ungated                     [len(ExpertRows)]ExpertKernel // the up product that applies relu squared and writes every row (Depth 0: not counted)
}

// The generated expert kernels of the same wheel. The 128-row down product of int4 is not in it; its 64-row one stands in.
// Ungated are its bmm_..._relu2_..._sm100f kernels: the wait counts of the final stage's loop, without the block that polls
// again. The same count over the SwiGLU kernels gives 429 to 1587 clocks in bf16 and 687 to 4573 in NVFP4 beside Up's.
var (
	ExpertsMXFP4 = ExpertFormat{Weight: 17. / 32, Activation: 2, Written: 2, Flops: ProductFlops, Wait: 415, Inter: 256, Hidden: 256, Deep: 16, Largest: 64,
		Up:   [...]ExpertKernel{{572, 4, 256, 1, false}, {638, 4, 256, 1, false}, {777, 4, 256, 1, false}, {1107, 4, 256, 1, false}, {2429, 0, 256, 2, true}},
		Down: [...]ExpertKernel{{367, 2, 256, 1, false}, {398, 2, 256, 1, false}, {439, 2, 256, 1, false}, {503, 2, 256, 1, false}, {1619, 1, 256, 2, true}}}
	ExpertsINT4 = ExpertFormat{Weight: 9. / 16, Activation: 2, Written: 2, Flops: ProductFlops, Wait: 932, Inter: 128, Hidden: 1, Deep: 16, Largest: 128,
		Up:   [...]ExpertKernel{{388, 3, 256, 1, false}, {495, 2, 256, 1, false}, {593, 2, 256, 1, false}, {881, 2, 256, 1, false}, {1618, 2, 128, 2, false}},
		Down: [...]ExpertKernel{{172, 1, 256, 1, false}, {180, 1, 256, 1, false}, {180, 1, 256, 1, false}, {172, 1, 256, 1, false}, {172, 1, 128, 2, false}}}
	ExpertsBF16 = ExpertFormat{Weight: 2, Activation: 2, Written: 2, Flops: ProductFlops, Inter: 128, Hidden: 1, Deep: 16, Largest: 128,
		Up:      [...]ExpertKernel{{445, 2, 128, 1, false}, {503, 2, 128, 1, false}, {648, 2, 128, 1, false}, {858, 2, 128, 2, false}, {1574, 3, 64, 2, false}},
		Down:    [...]ExpertKernel{{169, 1, 128, 1, false}, {173, 1, 128, 1, false}, {178, 1, 128, 1, false}, {165, 1, 128, 2, false}, {342, 1, 64, 2, false}},
		Ungated: [...]ExpertKernel{{257, 1, 128, 1, false}, {285, 1, 128, 1, false}, {329, 1, 128, 1, false}, {411, 1, 128, 2, false}, {700, 1, 64, 2, false}}}
	ExpertsNVFP4 = ExpertFormat{Weight: 9. / 16, Activation: 9. / 16, Written: 9. / 16, Flops: FP4Flops, Inter: 16, Hidden: 256, Deep: 64, Largest: 256,
		Up:      [...]ExpertKernel{{670, 4, 512, 1, false}, {826, 4, 512, 1, false}, {1173, 4, 512, 1, false}, {2368, 4, 512, 2, false}, {4985, 4, 512, 2, false}},
		Down:    [...]ExpertKernel{{366, 2, 512, 1, false}, {427, 2, 512, 1, false}, {522, 2, 512, 2, false}, {647, 2, 512, 1, false}, {984, 3, 256, 2, false}},
		Ungated: [...]ExpertKernel{{525, 2, 512, 1, false}, {617, 2, 512, 1, false}, {859, 2, 512, 1, false}, {1454, 2, 512, 2, false}, {2721, 2, 512, 2, false}}}
	// MXFP8 activations, with MXFP8 and with MXFP4 weights: one final stage, two stored sizes.
	ExpertsMXFP8  = microscaled(33./32, 128)
	ExpertsMXFP48 = microscaled(17./32, 256)
)

// microscaled takes the multiple the intermediate size has to be: nobody pads MXFP8 weights beyond the launcher's own 128
// (trtllm_fused_moe_kernel_launcher.cu:767; vLLM's _shuffle_mxfp8_moe_weights stores them as loaded).
func microscaled(weight float64, inter int64) ExpertFormat {
	return ExpertFormat{Weight: weight, Streamed: 33. / 32, Activation: 33. / 32, Written: 33. / 32, Flops: FP8Flops, Inter: inter, Hidden: 256, Deep: 32, Largest: 256,
		Up:   [...]ExpertKernel{{749, 4, 512, 1, false}, {882, 4, 256, 1, false}, {1138, 4, 256, 1, false}, {1709, 4, 256, 2, false}, {3866, 4, 256, 2, false}},
		Down: [...]ExpertKernel{{400, 2, 512, 1, false}, {406, 2, 256, 1, false}, {442, 2, 256, 1, false}, {499, 2, 256, 2, false}, {760, 2, 256, 2, false}}}
}

// ScaledStep is the clocks of the loop that applies the block scales of fp8 weights (one fp32 a 128 by 128 block) to the
// partial products of a depth step of 128, both of its passes, by ExpertRows, and ScaledTail and ScaledTrips the final stage
// (bmm_Bfloat16_E4m3E4m3_..._dsFp8). The loop's wait counts, with 20 clocks for a read of tensor memory to return.
var (
	ScaledStep = [len(ExpertRows)]float64{292, 336, 424, 630, 1434}
	ScaledTail = [len(ExpertRows)]float64{451, 476, 546, 691, 982}
)

// The rest of the launches around the two products. ScaledTrips, and per intermediate element of the separate activation of
// block-scaled fp8 its clocks and its fp32 scale's bytes over the element's.
var (
	ScaledTrips     = 2.0
	ActivationClock = 0.25
)

// ScaledDeep is ExpertFormat.Deep of block-scaled fp8.
const ScaledDeep = 32

// ConvertDepth is the elements of depth a pass of the conversion loop takes.
const ConvertDepth = 256

// OGSBlock is a block of triton_kernels' matmul_ogs at compute capability 9 with MXFP4 weights and bf16 activations, eight
// warps, as the launcher's own Triton compiles it: a depth step of OGSDepth expands the weights between two barriers and
// then runs OGSProducts tensor instructions of 64 columns by the block's token rows by 16. Loop is the clocks a step takes
// outside those products, two warps of a scheduler sharing its issue slot; Up and Down the clocks before and after the
// loop, of the up projection, which activates, and of the down projection.
type OGSBlock struct{ Loop, Product, Up, Down float64 }

// OGSBlocks is OGSBlock by the block's token rows (lowering/triton_ogs_kloop.py, warp_pair.py). Product is the published
// clocks of the block's tensor instruction, wgmma.m64nNk16.f32.f16.f16 with its 64-row operand in registers, whose N is the
// token rows (Luo et al., Dissecting the NVIDIA Hopper Architecture through Microbenchmarking, Table 9,
// https://arxiv.org/abs/2501.12084: latency 13 at N = 16, 32 at 64 and 64 at 128; at 32, 710 TFLOPS, or 16.5).
var OGSBlocks = map[int64]OGSBlock{
	16:  {1093, 13, 1188, 1180},
	32:  {1082, 16.5, 1780, 1154},
	64:  {1168, 32, 2662, 1530},
	128: {1140, 64, 4553, 2288},
}

// OGSProducts is the tensor instructions a step runs, one after the other on the SM's tensor cores.
const OGSProducts = 32

// Step is the clocks of a depth step.
func (b OGSBlock) Step() float64 { return b.Loop + OGSProducts*b.Product }

// The depth step and the output columns of its blocks; a block with fewer columns is charged the whole loop.
const (
	OGSDepth = 128
	OGSCols  = 256
)

// ScaledLoop is a Triton GEMM loop over block-scaled operands: its tile, the blocks an SM's shared memory holds, and the
// clocks of a depth step beyond its loads.
type ScaledLoop struct {
	Rows, Cols, Depth, Share int64
	Step                     float64
}

// TritonFP8Loop is the loop of _w8a8_block_fp8_matmul with its default configuration, which Triton 3.6.0 compiles
// for compute capability 10.0: Step is one warp's wait counts and scoreboards between the end of the loads and
// the next loads, Share the 74 KB of three load stages in 228 KB (theta/family_bw/counted/tritonfp8.py).
var TritonFP8Loop = ScaledLoop{Rows: 64, Cols: 128, Depth: 128, Share: 3, Step: 204}

// StateWalk is one block of FlashInfer's gated_delta_rule on a bf16 state (gdn_kernels/gdn_decode_bf16_state.py), compiled
// for compute capability 10.0: Rows of the 128 rows of a head's state. One is the instructions a warp issues for one token and
// Path the clocks of their dependent chain, with Trips memory round trips. For a verify's tokens a warp issues First, Turn
// more for each further pass over the rows, and Token a pass and a token, whose chain is TokenPath.
type StateWalk struct {
	Rows, Passes                  int64
	One, Path, Trips              float64
	First, Turn, Token, TokenPath float64
}

// The blocks of its two kernels: the baseline's with 16 rows and with more, and the wide one's.
var (
	StateWalkSmall = StateWalk{Rows: 16, Passes: 1, One: 327, Path: 978, Trips: 2, First: 190, Token: 170, TokenPath: 616}
	StateWalkBase  = [...]StateWalk{{Rows: 64, Passes: 4, One: 1169, Path: 3252, Trips: 5}, {Rows: 32, Passes: 2, One: 616, Path: 1730, Trips: 3}}
	StateWalkWide  = [...]StateWalk{
		{Rows: 128, Passes: 4, One: 1232, Path: 3334, Trips: 5, First: 277, Turn: 76, Token: 231, TokenPath: 868},
		{Rows: 64, Passes: 2, One: 724, Path: 2107, Trips: 4, First: 281, Turn: 87, Token: 233, TokenPath: 879},
		{Rows: 32, Passes: 1, First: 281, Token: 236, TokenPath: 645, Trips: 3}}
)

// ChunkProgram is one program of the Triton chunk_gated_delta_rule (python/sglang/srt/layers/attention/fla at v0.5.14),
// compiled by Triton 3.6.0 for compute capability 10.0: the dependent chain of a warp and the issue slots of the program's
// warps, in clocks, the programs an SM holds at once, the bytes a program loads and the products it waits for in turn.
// Step and StepIssue are the same of each chunk the state scan walks after its first.
type ChunkProgram struct {
	Chain, Issue, Held, Load, Products float64
	Step, StepIssue                    float64
}

// The programs in launch order: the gates' running sum, the normalized queries and keys, the triangular solve in the
// configuration that is fastest on one short prompt (its autotuner's key, chunk_fwd.py:36, holds neither the tokens nor the
// batch, so the first call decides for all), w and u, the state scan and the output.
var (
	ChunkSum   = ChunkProgram{Chain: 1199, Issue: 111, Held: 32, Load: 512}
	ChunkNorm  = ChunkProgram{Chain: 613, Issue: 344, Held: 10, Load: 4096}
	ChunkSolve = ChunkProgram{Chain: 25120, Issue: 6694, Held: 4, Load: 16640}
	ChunkWU    = ChunkProgram{Chain: 3109, Issue: 1629, Held: 4, Load: 33024, Products: 2}
	ChunkScan  = ChunkProgram{Chain: 3678, Issue: 1833, Held: 3, Load: 24576, Products: 3, Step: 1328, StepIssue: 896}
	ChunkOut   = ChunkProgram{Chain: 5806, Issue: 2544, Held: 4, Load: 65536, Products: 2}
)

// The value rows a program of the scan and of the output takes, the tokens a program of the normalization takes, and the
// buffers PyTorch zeroes around them.
const (
	ChunkScanRows, ChunkOutRows = 32, 64
	ChunkNormTokens             = 16
	ChunkZeroed                 = 2
)

// TopKForm is SGLang's fused top-k with its index remap (sgl-kernel csrc/elementwise/topk.cu at v0.5.14), a program a row
// longer than k: the clocks its warps take to issue and its longest chain, each fixed and for a score of the row. An SM
// holds two programs. The public timings (score_mode top_last) stop after the first of its counts, since exactly k scores
// lie above their threshold; served scores differ, so the kernel refines by two more digits, which is what is counted.
type TopKForm struct{ Row, Score, Chain, ChainScore float64 }

// TopK is counted from the code nvcc 13.0 compiles for compute capability 10.0; a score's 0.330 clocks of
// issue and its contended atomic in the histogram overlap as an SM's paths do; a chosen one takes another atomic.
var TopK = TopKForm{Row: 6614, Score: 0.51, Chain: 7656, ChainScore: 0.494}

// RowBox is the bytes of a cache row FlashInfer's sparse decode kernel asks for at a time (its 0.6.13 wheel).
const RowBox = 128

// FusedBlock is a block of the engines' Triton fused_moe_kernel over block-scaled fp8 weights at compute capability 9, as the
// launcher compiles it for the up and the down projection. Step is one warp's clocks a depth step outside its tensor
// instructions, from the wait counts the compiler wrote; a scale is four bytes a step, so its read hits L1 but once in 32 steps.
// Ends is the clocks before and after the loop, with every dependent read from L2.
type FusedBlock struct{ Step, Ends [2]float64 }

// FusedBlocks is FusedBlock by BLOCK_SIZE_M, _N and _K (SGLang v0.5.12's fused_moe_kernel, Triton 3.6.0; the mean over the
// stage counts of the tuned files, which move a step by under a tenth: lowering/triton_fused_kloop.py).
var FusedBlocks = map[[3]int64]FusedBlock{
	{16, 32, 128}:   {Step: [2]float64{303, 327}, Ends: [2]float64{1657, 1994}},
	{16, 64, 128}:   {Step: [2]float64{207, 198}, Ends: [2]float64{1955, 2338}},
	{16, 128, 128}:  {Step: [2]float64{276, 288}, Ends: [2]float64{2709, 3072}},
	{16, 128, 256}:  {Step: [2]float64{287, 279}, Ends: [2]float64{4137, 4471}},
	{16, 256, 64}:   {Step: [2]float64{311, 306}, Ends: [2]float64{3099, 3486}},
	{16, 256, 128}:  {Step: [2]float64{357, 358}, Ends: [2]float64{4354, 4754}},
	{32, 64, 128}:   {Step: [2]float64{223, 232}, Ends: [2]float64{2041, 2468}},
	{32, 128, 128}:  {Step: [2]float64{337, 315}, Ends: [2]float64{2858, 3276}},
	{64, 32, 128}:   {Step: [2]float64{290, 221}, Ends: [2]float64{1682, 2098}},
	{64, 64, 128}:   {Step: [2]float64{270, 215}, Ends: [2]float64{2155, 2534}},
	{64, 128, 128}:  {Step: [2]float64{315, 279}, Ends: [2]float64{3042, 3395}},
	{128, 64, 128}:  {Step: [2]float64{408, 392}, Ends: [2]float64{3032, 3488}},
	{128, 128, 128}: {Step: [2]float64{278, 260}, Ends: [2]float64{2315, 2721}},
}
