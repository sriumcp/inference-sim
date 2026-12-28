// Original to blis. EXPERIMENTAL (substrate/registry/experiments/invariance/DESIGN_R4.md §2.3, Layer 3).

package csa

import "github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/trtform"

// Counts read from kernels' compiled code: SM clocks of a warp's dependent chain, or of a scheduler with every warp it holds,
// each instruction after the wait its assembler wrote. They are variables, so a use site holds no constant; nothing assigns them.

// The kernels' own rules (vLLM's MSA library, commits fee78315 and f355c37e: prepare_scheduler.py, build_k2q_csr.cu, api.py,
// sparse_topk_select.cuh, combine.py).
const (
	groupRows             = 128       // query rows (tokens times heads) a pass of the attention takes against a block
	maxGroups             = 512       // passes a program is given at most
	mergeRows             = 64        // a program's rows of the merge
	partialBytes          = 128*2 + 4 // a row's partial output and its log-sum
	scoreRows, scoreKeys  = 256, 128  // a tile of the scores
	bufferBytes           = 8192 * 4  // MAX_K_TILES scores
	listTokens, listWarps = 256, 4    // the list builder: a program's tokens, a warp a quarter of them
)

// The SM clocks of their loops in the code nvcc 13.0 and CuTe DSL 4.5.2 compile for compute capability 10.0. Where several
// warps share a scheduler its clocks are those of the warps run together, each unit at its published rate (lowering/msa_warps.py).
var (
	attendPass, attendExp       = 1683.0, 610.0         // attendExp in the exponential unit, at its rate on compute capability 10.0
	attendStart                 = 2982.0                // the row's metadata and query list, its keys and values from L2, and the first pass until the second warp group overlaps it
	decodePass                  = 2986.0                // the chain of a pass, two blocks of keys, of a softmax warp in the C++ attention
	mergeSplit, mergeBase       = 2 * 207.0, 2 * 1262.0 // a scheduler's clocks for a program's two warps, for each partial output and beside them
	mergeChain, mergeChainSplit = 3970.0, 431.0         // the same of a program alone
	scorePass, scoreStart       = 1667.0, 3665.0        // the softmax warps' chain; loads and the first tile
	topkRow, topkShort          = 4 * 1181.0, 4 * 264.0 // a program's share of its SM: its histogram, scan and selection, or the copy of a row with no more blocks than it may read
	topkChain, topkShortChain   = 8300.0, 1482.0
	countHead, countStep        = 1810.0, 2980.0 // the list builder's scatter takes 32 tokens in one unrolled step and the rest two at a time
	scatterHead, scatterStep    = 1300.0, 9500.0
	scatterTwo                  = 700.0
	mapChain, rowsChain         = 2225.0, 2612.0
	tilesChain                  = 3533.0
)

// The kernels of vLLM's deepseek_v4_ops at v0.21.0, by ratio (_fused_kv_compress_norm_rope_insert_sparse_attn), and one
// row of _dequantize_and_gather_k_kernel, as Triton 3.6.0 compiles them for compute capability 10.0. At ratio 128 a block holds
// the window's 128 x 512 fp32 scores and values, which its registers cannot: it spills 2,264 slots a thread, 1.2 MB where an
// SM's L1 has 256 KB, so its refills come from L2.
var (
	compressWindow = map[int64]jitted{4: {1480, 4963, 8.8}, 128: {24432, 97224, 1282.6}}
	gatherRow      = jitted{160, 877, 13}
	// halfFar is what the far die adds to a round trip on average, since half the lines are there.
	halfFar = trtform.FarDie / 2
)

// lastRound is the part of a round by which the SM that finishes last passes the mean, where programs start as SMs free up.
var lastRound = 0.5
