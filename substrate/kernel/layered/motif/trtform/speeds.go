// Original to blis. EXPERIMENTAL (substrate/registry/experiments/invariance/DESIGN_R4.md §2.3, Layer 3).

package trtform

// The speeds of an SM that kernels share, in SM clocks, apart from those θ holds. Each belongs to the GPU: no value here was
// chosen for one kernel. They are variables, so a use site holds no constant; nothing assigns them.

// Published. The 16-bit, 8-bit and 4-bit tensor operations of an SM a clock at compute capability 10, of which the datasheet's
// rates at the boost clock are 15/16; the rest from Table 5 of the CUDA C++ Best Practices Guide
// (https://docs.nvidia.com/cuda/cuda-c-best-practices-guide/).
var (
	ProductFlops = 8192.0
	FP8Flops     = 16384.0
	FP4Flops     = 32768.0
	// Exponentials, conversions to bf16, the bf16 elements a reduction reads and writes, and additions, a clock.
	ExpClock      = 16.0
	CastsPerClock = 16.0
	FromBF16      = 32.0
	ToBF16        = 16.0
	Adds          = 128.0
	// Bytes an SM moves a clock to or from its shared memory, and out of its tensor memory.
	SharedBytes    = 128.0
	TensorMemBytes = 256.0
	// TileElement is the clocks an element of a finished tile takes: converted, read from tensor memory in four bytes and
	// written to shared memory in two.
	TileElement = 1.0/CastsPerClock + 4.0/TensorMemBytes + 2.0/SharedBytes
)

// ExpRate is the exponential unit's published throughput over compute capability 10.0's: NVIDIA doubled it on Blackwell Ultra
// (https://developer.nvidia.com/blog/inside-nvidia-blackwell-ultra-the-chip-powering-the-ai-factory-era). A capability
// not listed runs at 1.
var ExpRate = map[string]float64{"10.3": 2}

// MMASync is the published part of Hopper's tensor throughput that mma.sync, the pre-Hopper instruction, can reach: "about
// 2/3 the peak throughput of Hopper Tensor Cores" (the authors of FlashAttention-3, https://tridao.me/blog/2024/flash3/).
var MMASync = 2.0 / 3

// MMASyncBlackwell is that part of Blackwell's, whose tensor cores are twice as fast and still take the same instruction.
var MMASyncBlackwell = MMASync / 2

// FarDie is the clocks the far die's L2 adds to a round trip on Blackwell, whose GPU is two dies: "more than 300 cycles"
// between an SM's two groups of L2 slices (B200; https://newsletter.semianalysis.com/p/dissecting-nvidia-blackwell-tensor).
// A loop that drains copies scattered over many lines before it goes on waits for the last of them, which is there.
var FarDie = 300.0

// Not published by NVIDIA, so read from public timings of a kernel whose work was counted first, and used for every kernel of
// compute capability 10 that meets them.
var (
	// ProductClocks is the least clocks a tensor-core instruction takes however few rows it has: DeepGEMM's kernel with 16
	// token rows takes 172 clocks a depth step of 128, four instructions (AISimulate's B200 gemm table, sglang 0.5.14).
	ProductClocks = 43.0
	// ProductLatency is the clocks between a tensor-core product's launch and its barrier; a program that waits for one
	// product before it launches the next pays it each time. Set on half of AISimulate's B200 rows of the Triton programs of
	// chunk_gated_delta_rule (sglang 0.5.14 gdn_perf); from 500 to 1000 their median error moves by 2 points.
	ProductLatency = 600.0
	// AtomicClocks is the clocks an SM takes for one lane's shared-memory atomic where a warp's lanes share an address, from
	// two B200 timings of one kernel that differ only in how many scores share one (AISimulate's glm5_topk_module_perf,
	// score_mode flat and top_last); within 5% on B300, GB200 and GB300.
	AtomicClocks = 0.344
	// ScatterBytes is the bytes a clock an SM takes in from rows scattered over memory. Two kernels of two libraries read
	// chosen cache rows at it, FlashInfer's (fp8 and bf16 caches) and FlashMLA's (bf16), 61 to 70 on B200, B300, GB200 and
	// GB300 (AISimulate's dsa_context_module_perf, vllm 0.30.0; the cached rows are all that varies).
	ScatterBytes = 64.0
)
