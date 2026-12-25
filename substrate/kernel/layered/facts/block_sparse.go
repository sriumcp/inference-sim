// Original to blis. EXPERIMENTAL (substrate/registry/experiments/invariance/DESIGN_R4.md §2, Layer 2).

package facts

import "fmt"

// BlockSparseCode names a Triton kernel of MiniMax-M3's block-sparse attention on compute capability 9.0 (vLLM 93d8f834
// vllm/models/minimax_m3/common/ops/sparse_attn.py and index_topk.py).
type BlockSparseCode uint8

// The kernels, with what tells their instantiations apart.
const (
	CodeAttend       BlockSparseCode = iota // _gqa_sparse_fwd_kernel: the padded query heads of a key-value head
	CodeAttendDecode                        // _gqa_sparse_decode_kernel: likewise
	CodeAttendMerge                         // _merge_topk_attn_out_kernel: the chunks merged
	CodeScore                               // _index_block_score_kernel: the query tile
	CodeScoreDecode                         // _decode_index_score_kernel: the index heads, the query tile
	CodeTopK                                // _topk_index_kernel: the block tile
	CodeTopKPartial                         // _topk_index_partial_kernel: the block tile
	CodeTopKMerge                           // _topk_index_merge_kernel: the candidates sorted
)

// BlockSparseKernel is what one CTA of a compiled instantiation runs: its warps, a thread's registers, its shared memory
// in bytes, and a warp's instructions and barriers outside the main loop (Fixed), in the loop's first step (First) and in
// every later one (Step). SFU, a thread's special-function instructions, and Tensor, the CTA's tensor operations, are a
// step's; SFU is the whole program's where there is no loop. Sync is 1 where the tensor instructions are mma.sync.
type BlockSparseKernel struct {
	Warps, Regs, Smem, Fixed, FixedBars, SFU, Tensor, Sync int64
	First, FirstBars, Step, StepBars                       int64
}

type blockSparseKey struct {
	code BlockSparseCode
	a, b int64
}

// blockSparse is read from the kernels compiled for sm_90 by Triton 3.6.0, the version that release pins, and listed by
// nvdisasm 13.1: substrate/registry/experiments/invariance/lowering/m3_sparse_triton.py. Counts, no θ.
var blockSparse = map[blockSparseKey]BlockSparseKernel{
	{CodeAttend, 4, 0}:        {Warps: 4, Regs: 255, Smem: 34824, Fixed: 641, FixedBars: 2, SFU: 10, Tensor: 1048576, Sync: 1, First: 3131, FirstBars: 10, Step: 3131, StepBars: 10},
	{CodeAttend, 8, 0}:        {Warps: 4, Regs: 255, Smem: 36872, Fixed: 735, FixedBars: 3, SFU: 10, Tensor: 1048576, Sync: 1, First: 3099, FirstBars: 10, Step: 3099, StepBars: 10},
	{CodeAttend, 16, 0}:       {Warps: 4, Regs: 255, Smem: 40968, Fixed: 960, FixedBars: 3, SFU: 20, Tensor: 1048576, Sync: 1, First: 3023, FirstBars: 10, Step: 3023, StepBars: 10},
	{CodeAttendDecode, 16, 0}: {Warps: 4, Regs: 255, Smem: 40968, Fixed: 1226, FixedBars: 3, SFU: 20, Tensor: 1048576, Sync: 1, First: 2832, FirstBars: 10, Step: 2832, StepBars: 10},
	{CodeAttendMerge, 1, 0}:   {Warps: 4, Regs: 11, Fixed: 71, SFU: 2},
	{CodeAttendMerge, 2, 0}:   {Warps: 4, Regs: 16, Smem: 256, Fixed: 116, FixedBars: 1, SFU: 2},
	{CodeAttendMerge, 4, 0}:   {Warps: 4, Regs: 24, Smem: 256, Fixed: 158, FixedBars: 1, SFU: 2},
	{CodeAttendMerge, 8, 0}:   {Warps: 4, Regs: 30, Smem: 256, Fixed: 248, FixedBars: 1, SFU: 2},
	{CodeAttendMerge, 16, 0}:  {Warps: 4, Regs: 32, Smem: 256, Fixed: 428, FixedBars: 1, SFU: 2},
	{CodeScore, 64, 0}:        {Warps: 4, Regs: 255, Smem: 49152, Fixed: 892, Tensor: 2097152, First: 1093, FirstBars: 4, Step: 1093, StepBars: 4},
	{CodeTopK, 64, 0}:         {Warps: 2, Regs: 48, Smem: 256, Fixed: 152, FixedBars: 3, First: 449, FirstBars: 12, Step: 595, StepBars: 24},
	{CodeTopK, 128, 0}:        {Warps: 4, Regs: 56, Smem: 512, Fixed: 177, FixedBars: 3, First: 636, FirstBars: 36, Step: 829, StepBars: 60},
	{CodeTopK, 256, 0}:        {Warps: 8, Regs: 63, Smem: 1024, Fixed: 188, FixedBars: 3, First: 875, FirstBars: 72, Step: 1115, StepBars: 108},
	{CodeTopK, 512, 0}:        {Warps: 8, Regs: 64, Smem: 2048, Fixed: 187, FixedBars: 3, First: 2075, FirstBars: 108, Step: 2475, StepBars: 144},
	{CodeTopKPartial, 64, 0}:  {Warps: 2, Regs: 53, Smem: 256, Fixed: 211, FixedBars: 6, First: 443, FirstBars: 12, Step: 589, StepBars: 24},
	{CodeTopKPartial, 128, 0}: {Warps: 4, Regs: 56, Smem: 512, Fixed: 234, FixedBars: 6, First: 634, FirstBars: 36, Step: 828, StepBars: 60},
	{CodeTopKPartial, 256, 0}: {Warps: 4, Regs: 56, Smem: 1024, Fixed: 231, FixedBars: 6, First: 1552, FirstBars: 60, Step: 1872, StepBars: 84},
	{CodeTopKMerge, 16, 0}:    {Warps: 4, Regs: 30, Fixed: 302, SFU: 1},
	{CodeTopKMerge, 32, 0}:    {Warps: 4, Regs: 32, Fixed: 416, SFU: 1},
	{CodeTopKMerge, 64, 0}:    {Warps: 4, Regs: 48, Smem: 256, Fixed: 590, FixedBars: 14, SFU: 1},
	{CodeTopKMerge, 128, 0}:   {Warps: 4, Regs: 48, Smem: 512, Fixed: 795, FixedBars: 38, SFU: 1},
	{CodeTopKMerge, 256, 0}:   {Warps: 4, Regs: 48, Smem: 1024, Fixed: 1663, FixedBars: 62, SFU: 1},
	{CodeScoreDecode, 1, 1}:   {Warps: 4, Regs: 168, Smem: 33024, Fixed: 186, Tensor: 262144, Sync: 1, First: 1105, FirstBars: 5, Step: 1105, StepBars: 5},
	{CodeScoreDecode, 1, 2}:   {Warps: 4, Regs: 168, Smem: 33280, Fixed: 199, Tensor: 262144, Sync: 1, First: 1153, FirstBars: 5, Step: 1153, StepBars: 5},
	{CodeScoreDecode, 1, 4}:   {Warps: 4, Regs: 255, Smem: 33792, Fixed: 291, Tensor: 262144, Sync: 1, First: 998, FirstBars: 5, Step: 998, StepBars: 5},
	{CodeScoreDecode, 1, 8}:   {Warps: 4, Regs: 255, Smem: 34816, Fixed: 324, Tensor: 262144, Sync: 1, First: 1000, FirstBars: 5, Step: 1000, StepBars: 5},
	{CodeScoreDecode, 2, 1}:   {Warps: 4, Regs: 255, Smem: 33280, Fixed: 335, Tensor: 262144, Sync: 1, First: 931, FirstBars: 5, Step: 931, StepBars: 5},
	{CodeScoreDecode, 2, 2}:   {Warps: 4, Regs: 255, Smem: 33792, Fixed: 365, Tensor: 262144, Sync: 1, First: 974, FirstBars: 5, Step: 974, StepBars: 5},
	{CodeScoreDecode, 2, 4}:   {Warps: 4, Regs: 255, Smem: 34816, Fixed: 381, Tensor: 262144, Sync: 1, First: 997, FirstBars: 5, Step: 997, StepBars: 5},
	{CodeScoreDecode, 2, 8}:   {Warps: 4, Regs: 255, Smem: 36864, Fixed: 481, Tensor: 524288, First: 1053, FirstBars: 7, Step: 1053, StepBars: 7},
	{CodeScoreDecode, 4, 1}:   {Warps: 4, Regs: 255, Smem: 33792, Fixed: 365, Tensor: 262144, Sync: 1, First: 944, FirstBars: 5, Step: 944, StepBars: 5},
	{CodeScoreDecode, 4, 2}:   {Warps: 4, Regs: 255, Smem: 34816, Fixed: 386, Tensor: 262144, Sync: 1, First: 976, FirstBars: 5, Step: 976, StepBars: 5},
	{CodeScoreDecode, 4, 4}:   {Warps: 4, Regs: 255, Smem: 36864, Fixed: 460, Tensor: 524288, First: 1065, FirstBars: 7, Step: 1065, StepBars: 7},
	{CodeScoreDecode, 4, 8}:   {Warps: 4, Regs: 255, Smem: 40960, Fixed: 544, Tensor: 1048576, First: 1202, FirstBars: 7, Step: 1202, StepBars: 7},
}

// BlockSparse is instantiation (a, b) of code; one that was not compiled is an error.
func BlockSparse(code BlockSparseCode, a, b int64) (BlockSparseKernel, error) {
	k, ok := blockSparse[blockSparseKey{code, a, b}]
	if !ok {
		return k, fmt.Errorf("layer 2 (compiled facts): block-sparse kernel %d is not compiled at (%d, %d)", code, a, b)
	}
	return k, nil
}
