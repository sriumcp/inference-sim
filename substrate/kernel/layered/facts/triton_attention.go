// Original to blis. EXPERIMENTAL (substrate/registry/experiments/invariance/DESIGN_R4.md §2, Layer 2).

package facts

import "fmt"

// TritonAttentionCode names a kernel of SGLang c4af57ff's Triton attention (python/sglang/kernels/ops/attention/
// extend_attention.py and decode_attention.py).
type TritonAttentionCode uint8

// The kernels. The extend's loop over the cached keys and its loop over the new ones are two codes; the first carries what the
// program does outside both.
const (
	TritonExtendCached TritonAttentionCode = iota // _fwd_kernel, the loop over the prefix
	TritonExtendNew                               // _fwd_kernel, the loop over the causal triangle
	TritonDecodeSplit                             // _fwd_grouped_kernel_stage1
	TritonDecodeMerge                             // _fwd_kernel_stage2 over 8 splits
)

type tritonAttentionKey struct {
	code    TritonAttentionCode
	headDim int64
}

// tritonAttention is read from the kernels compiled for sm_100a by Triton 3.8.0, the version that commit's Torch 2.14.1 pins, and
// listed by nvdisasm: substrate/registry/experiments/invariance/lowering/sglang_triton_attention.py. bf16 cache of page size 1,
// one warp group of four, at the block sizes SGLang gives each head width on that architecture. Counts, no θ.
var tritonAttention = map[tritonAttentionKey]BlockSparseKernel{
	{TritonExtendCached, 128}: {Warps: 4, Regs: 255, Smem: 32776, Fixed: 1677, FixedBars: 7, SFU: 33, Tensor: 2097152, First: 2683, FirstBars: 9, Step: 2683, StepBars: 9},
	{TritonExtendCached, 256}: {Warps: 4, Regs: 255, Smem: 65544, Fixed: 2761, FixedBars: 7, SFU: 33, Tensor: 4194304, First: 3825, FirstBars: 9, Step: 3825, StepBars: 9},
	{TritonExtendNew, 128}:    {Warps: 4, Regs: 255, Smem: 32776, SFU: 33, Tensor: 2097152, First: 1785, FirstBars: 10, Step: 1785, StepBars: 10},
	{TritonExtendNew, 256}:    {Warps: 4, Regs: 255, Smem: 65544, SFU: 33, Tensor: 4194304, First: 2308, FirstBars: 10, Step: 2308, StepBars: 10},
	{TritonDecodeSplit, 128}:  {Warps: 4, Regs: 180, Smem: 13312, Fixed: 654, FixedBars: 2, SFU: 6, Tensor: 262144, Sync: 1, First: 1219, FirstBars: 8, Step: 1219, StepBars: 8},
	{TritonDecodeSplit, 256}:  {Warps: 4, Regs: 206, Smem: 25600, Fixed: 815, FixedBars: 2, SFU: 6, Tensor: 524288, Sync: 1, First: 1618, FirstBars: 8, Step: 1618, StepBars: 8},
	{TritonDecodeMerge, 128}:  {Warps: 4, Regs: 26, Fixed: 345, SFU: 18},
	{TritonDecodeMerge, 256}:  {Warps: 4, Regs: 29, Fixed: 435, SFU: 18},
}

// TritonAttention is code compiled for a head width; one that was not compiled is an error.
func TritonAttention(code TritonAttentionCode, headDim int64) (BlockSparseKernel, error) {
	k, ok := tritonAttention[tritonAttentionKey{code, headDim}]
	if !ok {
		return k, fmt.Errorf("layer 2 (compiled facts): SGLang's Triton attention kernel %d is not compiled at head width %d", code, headDim)
	}
	return k, nil
}
