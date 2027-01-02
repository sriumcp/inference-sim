// Package shapeflag holds what a lowered entry's shape says beside its sizes: an engine's lowering writes these values into a
// PrimitiveShape and the operator that prices the entry reads them, so each has one definition, here, and neither side writes
// the number. A flag means what its comment says for the entries and the field the comment names; two flags of different
// entries or fields may share a value.
package shapeflag

// Experts entries.

// OwnTokens is a TRT-LLM entry's Shape.Heads where its KVHeads ranks split the experts inside one tensor-parallel
// group: every rank holds every token already and the layer's all-reduce adds the ranks' shares, so no rank takes
// another's tokens.
const OwnTokens = 1

// SeparateSelection, a bit of a TRT-LLM entry's Shape.Heads, says vLLM selects the experts itself and hands FlashInfer the
// ids and weights (TrtLlm*ExpertsModular, fused_moe/experts/trtllm_*_moe.py): its own top-k launch, then
// trtllm_moe_pack_topk_ids_weights, one Triton kernel from v0.22.0. PackInTorch says the pack is v0.21.0's and before: a shift,
// a cast and an or, each a launch.
// GroupedSelection says that top-k is the grouped router's over the gate's bf16 scores (_moe_C.grouped_topk).
// Untuned says FlashInfer's autotuner did not run at start-up, so its default configuration serves. TunedBelow and TunedAbove
// say it did, for a few token counts up to the entry's Window (0: no bound), with tokens routed evenly (torch.rand scores), and
// that a step runs the configuration of one of them: TunedBelow of the largest power of two it holds (flashinfer/fused_moe/core.py
// get_last_power_of_2_num_tokens_buckets and last_positive_power_of_2, up to 0.6.9), TunedAbove of the next count of a finer
// list (get_hybrid_num_tokens_buckets and map_to_hybrid_bucket, from 0.6.10). A step past the Window runs the Window's
// configuration, or with DefaultPast the default one: the engine asks for a count that was never timed (autotuner.py choose_one).
// PaddedToTile says the engine pads the intermediate size to a work tile's 128 rows whatever the format (SGLang's
// fused_moe_triton/layer.py); without it each format has its own multiple (vLLM's fused_moe/oracle, trtform.ExpertFormat.Inter).
// MegaMoE says DeepGEMM's MegaMoE runs the experts of the data-parallel group, with the exchange of its tokens and results.
// MegaTilesV020 and MegaTilesV026 say its tiles are chosen as sgl-deep-gemm 0.2.0 to 0.2.5 do and as 0.2.6 and later do;
// neither, as DeepGEMM 0.1 does.
const (
	SeparateSelection = 2
	PackInTorch       = 4
	GroupedSelection  = 8
	Untuned           = 16
	TunedBelow        = 32
	PaddedToTile      = 64
	MegaMoE           = 128
	QuantizedApart    = 256
	ScalesInOrder     = 512
	CastsBias         = 1024
	RoutesApart       = 2048
	MegaTilesV020     = 1 << 19
	MegaTilesV026     = 1 << 20
	LinkedToQuantizer = 4096 // FlashInfer's call is a dependent launch behind the quantizer (plan.LoweredLayer.Linked)
	// HandsOverRows: the call ends with its second product, and the layer's all-reduce adds each token's rows itself. That
	// entry (RoleAllReduceNorm) states them: Shape.M the experts a token takes, Shape.KVHeads the ranks that share them.
	HandsOverRows = 1 << 16
	TunedAbove    = 1 << 17
	DefaultPast   = 1 << 18
)

// AlikeFirst and AlikeByBias, bits of an experts entry's Shape.Heads across data-parallel ranks, say which experts the group's
// alike rows (kernel.Batch.GroupAlikeTokens) pick, whose scores order nothing: the first top_k, which one rank holds, or
// those the router's bias puts first, which differ from layer to layer and fall on the ranks by chance.
const (
	AlikeFirst  = 8192
	AlikeByBias = 16384
)

// RouterGrouped is the entry's Shape.Heads for the grouped top-k router (use_grouped_topk,
// GroupedTopKRouter, fused_moe/router/router_factory.py:172-215@3b3ffc97); 0 is topk_softmax and 1
// sigmoid with a correction bias (ScoringSigmoidBias).
const RouterGrouped = 2

// OAIRebuild, in the Shape.Heads of an experts entry on the OAI row, says the engine makes the routing data a second time
// (vLLM v0.20 and v0.21), and OAIKernels36 that its triton_kernels is v3.6.0 (v0.18 to v0.21).
const (
	OAIRebuild = 1 << iota
	OAIKernels36
)

// ActFP8Group is a Humming entry's Shape.HeadDim for block-FP8 activations: e4m3 in groups of 128
// elements of a row with an fp32 scale each (W4A8, kFp8Dynamic128Sym; DeepSeek-V4's MXFP8 MoE
// activations on sm_90, oracle/mxfp4.py:644-667@3b3ffc97). 0: bf16 activations.
const ActFP8Group = 128

// ActMXFP4 is a MegaMoE entry's Shape.HeadDim for MXFP4 activations: 4-bit elements in groups of 32 under a scale of a byte
// (deep_gemm mma_type mxf4xmxf4).
const ActMXFP4 = 32

// MarlinSigmoid and MarlinOwnTokens are bits of the Shape.Heads of an MXFP8 entry on the Marlin row: the router scores with
// a sigmoid and a correction bias over fp32 logits, and the expert-parallel ranks (Shape.KVHeads) split the experts inside
// one tensor-parallel group, as OwnTokens on the TRT-LLM row.
const (
	MarlinSigmoid   = 1
	MarlinOwnTokens = 4
)

// MarlinGroupBlocks is a bit of the Shape.Heads of an entry on the Marlin row whose experts are spread over ranks: Marlin's
// block size is picked from every token of the group over this rank's own experts, not from the tokens those experts are
// expected to get (fused_marlin_moe up to v0.25; #48144).
const MarlinGroupBlocks = 32768

// ActivationNonGated is the entry's Shape.HeadDim for a non-gated expert activation (relu², Nemotron-H's
// mlp_hidden_act relu2): w13 is the up projection alone (N the intermediate) and doActivation reads N per row.
// 0 is gated SiLU (w13 N 2·intermediate).
const ActivationNonGated = 1

// ActivationClampedGLU is the entry's Shape.HeadDim for gpt-oss's clamped SwiGLU (swiglu_limit, alpha and beta).
const ActivationClampedGLU = 2

// The router scoring functions a Triton experts entry states in Shape.Heads (the plan has no field for it).
const (
	// ScoringSoftmax: topk_softmax (FusedTopKRouter).
	ScoringSoftmax = 0
	// ScoringSigmoidBias: topk_sigmoid with a score-correction bias (fused_topk_bias,
	// router/fused_topk_bias_router.py:144-236@3b3ffc97), over fp32 router logits (MiniMax-M2's fp32 gate).
	ScoringSigmoidBias = 1
)

// ActQuantFused, in a Triton experts entry's Shape.HeadDim, states that DeepGEMM's E8M0 scales are not in
// use (is_deep_gemm_e8m0_used false, utils/deep_gemm.py:196-217@3b3ffc97), so a gated SiLU over 128-edge
// blocks runs the fused silu_and_mul_per_block_quant (triton_moe.py:661-673); 0 is the default env (E8M0
// in use: silu_and_mul, then the quantization).
const ActQuantFused = 1

// AlwaysAligned, in a Triton experts entry's Shape.HeadDim, is SGLang's launch sequence: the blocks are aligned at every
// size (no naive assignment, _prepare_fused_moe_run, fused_moe_triton/fused_moe.py:387@v0.5.12), the activation and the
// quantization are two launches, and under expert parallelism the activation skips other ranks' rows (silu_and_mul's
// expert_ids, fused_moe.py:596-606).
const AlwaysAligned = 2

// AlwaysAlignedUntuned is AlwaysAligned on a device the engine has no tuned config file for.
const AlwaysAlignedUntuned = 3

// SummedInDown, added to either, is --enable-fused-moe-sum-all-reduce above two experts a token: the second GEMM adds
// its rows into the output, which one launch zeroes before it, and no launch sums over top_k (SGLang
// moe_runner/triton_utils/fused_moe.py:662-670,952-954,1053-1060 and fused_moe_triton_kernels.py:692-698@c4af57ff).
const SummedInDown = 4

// Gate entries.

// AboveLinear, in the entry's Shape.Heads, states that above the bound the gate is F.linear over the fp32 weight (an
// fp32 GEMM and the cast of its input) instead of the bf16x3 kernel; its bound may be 0 (no other kernel).
const AboveLinear = 1

// AboveLinearTF32 is AboveLinear on a server that lets torch round fp32 products to TF32.
const AboveLinearTF32 = 2

// TinyGate states that a gate over bf16 weights runs SGLang's product for a handful of token rows, on the CUDA cores, and
// TinyGateTensor that its release also has the form on mma.sync.
const (
	TinyGate       = 3
	TinyGateTensor = 4
)

// SameLaunch says that an entry is a phase of the launch before it, one kernel to the GPU: an all-reduce's Shape.M (the sum of a
// token's expert rows before it) and a token stream's Shape.Window (the gather of its input before it).
const SameLaunch = 1

// TopKAlone, in a top-k entry's Shape.Heads, says that the entry is torch.topk by itself: its scores are ready.
const TopKAlone = 1

// Attention entries.

// MaskedVerify, in an attention entry's Shape.M, says that the engine runs a speculative verify under a full custom mask,
// on a kernel of its own (motifs.FlagMaskedVerify).
const MaskedVerify = 1

// RowsAlone is an entry's Shape.M where each row of a verify, a block drafter's among them, runs as a one-token decode over
// all of its request's keys (SGLang's TRT-LLM backend for a layer whose block attends itself both ways).
const RowsAlone = 2

// JoinsQuery, in a latent attention entry's Shape.Experts, says that one launch rotates, quantizes and joins a decode's query
// (FlashInfer's mla_rope_quantize_fp8 before an fp8 cache), so that the decode has no rotary entry of its own.
const JoinsQuery = 1

// LinkedDecode is added where the decode launch is a dependent one behind the cache write.
const LinkedDecode = 2

// FusedActivation, in a gated MLP's Shape.Heads, says that its NVFP4 up product also multiplies the gates and quantizes the
// result, which the down product takes as it is (SGLang's nvfp4_gemm_swiglu_nvfp4_quant).
const FusedActivation = 1

// GathersEachGroup is the Shape.K of an attention entry that runs its requests in Shape.N groups by length, where each group
// sorts, gathers and puts back in launches of its own (SGLang up to v0.5.23). 0: one gather and one put back for all of them.
const GathersEachGroup = 1

// Sparse attention and hyper-connection entries (DeepSeek-V4, MiniMax-M3, GLM).

// What a hyper-connection entry states.
const (
	// FirstBlock, its Shape.Heads: the first sub-block, which has none before it to post (mhc_pre).
	FirstBlock = 1
	// SeparateMix, its Shape.Heads: the post-mix and the pre-mix stay two launches whatever the tokens.
	SeparateMix = 2
	// FusedMix, its Shape.Heads: the post-mix and the pre-mix are one launch up to 32 tokens (SGLang's fma_token_threshold,
	// kernels/ops/layernorm/mhc.py mhc_fused_post_pre); without it up to 16 (vLLM's).
	FusedMix = 3
	// NormFused, its Shape.Window: the next RMSNorm runs inside the big fuse.
	NormFused = 1
)

// The parts of hyperHead an entry of a drafter runs (its Shape.M).
const (
	// HeadFinalPost is the final mhc_post alone, over the pass's tokens.
	HeadFinalPost = 1
	// HeadSampled is the hc head mix and the head's RMSNorm over the sampled rows alone: a drafter defers both to
	// compute_logits, which the proposer calls on one row a request (deepseek_v4_mtp.py compute_logits).
	HeadSampled = 2
)

// The kinds of a candidateBlocks entry (its Shape.Heads).
const (
	// CandidateScores publishes the best blocks of the keys a layer scored.
	CandidateScores = 1
	// CandidateMask sets the scores outside the published blocks to -inf before a later layer's top-k.
	CandidateMask = 2
)

// PairedRows is a sparseIndexer entry's Shape.Window where the paged-logits kernel scores a request's rows two at a time.
const PairedRows = 2

// SplitKeys joins it where DeepGEMM's later Blackwell kernel scores them, in long splits of the keys and as many rows together
// as fill a tile (impls/sm100_mqa_logits.cuh, from DeepGEMM e21c821f and sgl-deep-gemm 0.1.4.post1).
const SplitKeys = 4

// Bits of an index entry's Shape.Window.
const (
	// IndexSplitScale: the head weights are scaled in two launches.
	IndexSplitScale = 1
	// IndexPagedTopK: the paged rows' top-k is DeepSeek-V4's (kernels/ops/attention/dsv4/topk.py topk_transform_paged_v2),
	// a cluster of CTAs a row up to topkClusters rows; without it, fast_topk_transform_fused, one CTA a row.
	IndexPagedTopK = 2
	// IndexRaggedTopK: a prefill's too (topk_transform_ragged_v2), always one CTA a row.
	IndexRaggedTopK = 4
	// IndexPart, at IndexPartShift, is the one part of the index an entry runs, where the forward joins its streams between
	// the parts; 0 is the whole index.
	IndexPartShift = 3
	IndexPart      = 7 << IndexPartShift
	// IndexPairedRows: the paged scores take a verify's rows together, so its keys are read once a pair of rows
	// (nsa_indexer.py use_dg_native); IndexSplitKeys: in DeepGEMM's later Blackwell kernel, which takes as many as fill a tile.
	IndexPairedRows = 1 << 6
	IndexSplitKeys  = 1 << 7
)

// The parts of an index, in the order they run.
const (
	// IndexProjections: the head weights and the projections of the query and of the key, with the key's norm.
	IndexProjections = 1 + iota
	// IndexRotations: the rotary embedding and the rotations of the query and of the key.
	IndexRotations
	// IndexStore: the query's quantization, and the key's with its cache write.
	IndexStore
	// IndexScores: the head weights' last scale, the scores and the top-k.
	IndexScores
)

// OwnLaunches is the Shape.Window of an eager-host entry whose layer launches the same way in every step.
const OwnLaunches = 1

// LibraryBlocks is a block-sparse attention entry's Shape.M where the MSA library attends and scores and none of ScoreBuffer,
// TritonBlocks and TritonScore holds.
const LibraryBlocks = 0

// ScoreBuffer is the entry's Shape.M where one buffer holds every token's scores (motif/csa FlagScoreBuffer).
const ScoreBuffer = 1

// TritonBlocks is the entry's Shape.M where Triton kernels run the attention and its index (compute capability 9.0).
const TritonBlocks = 2

// TritonScore is the entry's Shape.M where the MSA library attends and a Triton kernel scores a prefill's blocks (compute
// capability 10.0 before indexer_msa.py).
const TritonScore = 3

// TritonDecode is added to ScoreBuffer, LibraryBlocks or TritonScore where Triton kernels attend the decode rows, in chunks
// and a merge, as every vLLM release of MiniMax-M3 does; without ScoreBuffer they score the decode's blocks and select
// every row's as well.
const TritonDecode = 1 << 2

// FillsBuffer is added to ScoreBuffer on the layer that carries the step's fill of the buffer, which its engine makes once a
// step for all of them.
const FillsBuffer = 1 << 3

// TritonTiled is added to TritonBlocks where the launchers split the blocks over the grids vLLM gives them from 3b3ffc97 on
// (common/ops/index_topk.py) and a prompt's rows attend in tiles of 16, each over the union of its rows' blocks
// (nvidia/ops/sparse_prefill.py).
const TritonTiled = 1 << 4

// The variants of a selectedAttention entry (its Shape.Window) for the rows that attend pages.
const (
	// SelectFused: one kernel stores the new keys and values and gathers each row's selected ones, which a paged kernel reads.
	SelectFused = 0
	// SelectApart: the store, the count of each row's tokens and the gather are launches of their own.
	SelectApart = 1
	// SelectVarlen: as SelectApart, with the rows' offsets summed for a kernel over rows of varying length.
	SelectVarlen = 2
)

// SelectPages, a selectedAttention entry's Shape.Window: the paged rows' kernel reads the selected tokens from the cache's own
// pages and applies the output gate, its rows split over their tokens, and no launch gathers them (vLLM's Qwen Sparse
// Attention). SelectPagesGrouped: as it, with a prefill's rows attended in groups of eight over the union of their pools
// (FlashInfer's q-token block-sparse kernel, compute capability 10).
const (
	SelectPages        = 3
	SelectPagesGrouped = 4
)

// Bits of a pooledIndex entry's Shape.Window.
const (
	// ReusedSelection: a drafter's passes after its first read the first one's selection.
	ReusedSelection = 1
	// ScoresPages: one launch prepares every row's query, key and pools, and the scores of a request's rows read the pages
	// its block table names, one program for every few columns the table can hold (vLLM's Qwen Sparse Attention).
	ScoresPages = 2
	// SampledTopK: FlashInfer's top-k under a threshold it samples from the row (gvr_2, compute capability 10).
	SampledTopK = 4
)

// Bits of a rowGEMM entry's Shape.Window, above the pipeline's stages.
const (
	// ClusterSums: the programs of a split are one cluster, which adds their partial sums in its shared memory.
	ClusterSums = 1 << 8
	// PairedCTAs: two programs run a tile together, each loading its own rows of the step and half the weight's.
	PairedCTAs = 1 << 9
	// RowGEMMStages masks the stages.
	RowGEMMStages = 1<<8 - 1
)

// TokenRows is the Shape.KVHeads of a sparse indexer, sparse attention or sparse metadata entry whose rows are the step's
// new tokens, whichever request brings them.
const TokenRows = 1

// PromptRows is that Shape.KVHeads where only decodes and verifies are such rows: a prompt attends on FlashMLA's sparse prefill,
// over its keys gathered and dequantized once for all its rows, and a lone long one is scored the same way (SGLang from v0.5.15).
const PromptRows = 3

// TritonCache is the Shape.M of a compressor entry and the Shape.KVHeads of a sparse attention entry whose engine compresses
// and gathers DeepSeek-V4's KV cache with Triton kernels (vLLM up to v0.21; from v0.22 they are CuTe DSL's).
const TritonCache = 2

// Linear attention entries (Gated DeltaNet, Kimi delta attention).

// TrackEach is a Triton entry's Shape.Window when the radix cache keeps recurrent states: a prefill chunk copies each
// request's state and convolution window out (_track_mamba_state_extend, hybrid_linear_attn_backend.py).
const TrackEach = 1

// A gdn_core entry's Shape.M is bits. PrefillTriton: SGLang's core, whose kernels are flash-linear-attention's in Triton
// but where another bit says FlashInfer's (--linear-attn-{decode,prefill,verify}-backend): the one-token update, the
// chunked delta rule, a verify's walk. FusedProjection: the core splits the projections' outputs too, a decode's
// in the convolution's launch (fused_qkvzba_causal_conv1d_update_contiguous), any other's in one of its own.
const (
	PrefillTriton     = 1
	DecodeFlashInfer  = 2
	PrefillFlashInfer = 4
	VerifyFlashInfer  = 8
	FusedProjection   = 16
	// Under --enable-linear-replayssm-spec a verify keeps no state a token: it records what the commit replays, Kimi
	// delta attention its inputs, Gated DeltaNet its updates, whatever the verify backend (gdn_backend.py:1580@c4af57ff).
	VerifyRecordsInputs  = 32
	VerifyRecordsUpdates = 64
	// FusedVerify: vLLM's core under speculation. Every request that decodes is a verify, whose walk writes the state after each
	// row and ends in the output norm where the step has no prompt tokens; beside a prompt the rows are parted first, and
	// merged after, and the norm is a launch of its own.
	FusedVerify = 128
)

// Bits of a kda_core entry's Shape.M. KDAPacked: FlashInfer's packed decode runs a step of verifies alone, output norm
// included, and the core norms its rows itself in any other step (compute capability 10). KDAPlanar: a long enough prefill
// runs the planar convolution.
const (
	KDAPacked = 1
	KDAPlanar = 2
)

// Commit entries of a hybrid model's verify.

// CommitIndexed is a commit entry's Shape.Window when the engine copies with PyTorch's advanced indexing (a gather, then a
// put) instead of one fused kernel.
const CommitIndexed = 1

// CommitFoldsRecord is a commit entry's Shape.Window when the live state takes a request's recorded updates only once its
// record might not hold two more verifies (_advance_gdn_spec_cursors_kernel without fold_every_commit, SGLang
// kernels/ops/attention/linear/gdn_replayssm_spec_decode.py:925-940@c4af57ff); the convolution windows still go at once.
const CommitFoldsRecord = 2

// The token-wise sparse attention entries (plan.RoleTokenIndex, plan.RoleTokenAttention).

// A token_index entry's Shape.K is bits. TokenPairedRows: the paged-logits kernel multiplies a verify's rows two a block.
// TokenSplitKeys: DeepGEMM's later Blackwell kernel does (SplitKeys).
// TokenSkipsWhole: a step of prompts alone, all within the top-k and with no graph, scores nothing, since the attention
// reads every row of them. TokenFirstPass: a drafter's passes after its first read the rows the first one chose. TokenWide:
// the cooperative top-k has clusters of sixteen programs for a few rows (compute capability 10). An entry that pools its keys
// (Shape.KVHeads tokens a key) also keeps the keys, and a prompt within the top-k chooses every row without a score.
const (
	TokenPairedRows = 1
	TokenSkipsWhole = 2
	TokenFirstPass  = 4
	TokenWide       = 8
	TokenSplitKeys  = 16
)

// TokenRemapped, in a token_attention entry's Shape.Experts above the ranks (TokenRanks) that split a long prompt's tokens,
// says that a layer before it has turned the chosen rows into cache rows where the step only decodes. TokenPlanned: the kernel
// is FlashInfer's for compute capability 9, whose works the host plans.
const (
	TokenRanks    = 1<<8 - 1
	TokenRemapped = 1 << 8
	TokenPlanned  = 1 << 9
)

// A token_schedule entry's Shape.K: the attention whose plan the step makes. SchedulesFlashMLA: a launch for each of its
// calls. SchedulesFlashInfer: the host's plan, its copy, and the launch that cuts its works to the rows there are.
const (
	SchedulesFlashMLA   = 1
	SchedulesFlashInfer = 2
)

// GlueVerify and GlueDraft are the Shape.M of a plan.RoleSpeculativeGlue entry: the target's step that verifies drafts, and the
// drafter's passes.
const (
	GlueVerify = 1
	GlueDraft  = 2
)

// SummedInPlace, in an all_reduce entry's Shape.Heads, says that the rows already stand in the symmetric-memory buffer the
// all-reduce runs in and that its sum is read there, so nothing is copied in or out.
const SummedInPlace = 1

// ScattersInOne is a data-parallel scatter's Shape.M where one reduce-scatter adds the ranks' shares and hands each its rows
// in every step, however the gather before it ran (SGLang's should_use_dp_reduce_scatterv).
const ScattersInOne = 2
