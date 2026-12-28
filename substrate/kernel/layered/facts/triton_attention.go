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

// TritonProgram is a compiled program and its loop: warps, registers a thread, shared bytes, the instructions a warp issues and
// the barriers it meets outside the loop and in a step of it, a step's special-function instructions a warp and its tensor
// operations, and whether those run on mma.sync.
type TritonProgram struct {
	Warps, Regs, Smem, Fixed, FixedBars, SFU, Tensor, Sync int64
	Step, StepBars                                         int64
}

type tritonAttentionKey struct {
	code    TritonAttentionCode
	headDim int64
}

// tritonAttention is read from the kernels compiled for sm_100a by Triton 3.8.0, the version that commit's Torch 2.14.1 pins, and
// listed by nvdisasm: substrate/registry/experiments/invariance/lowering/sglang_triton_attention.py. bf16 cache of page size 1,
// with pointers and strides marked as multiples of 16, as Triton's launcher marks them; one warp group of four, at the block sizes SGLang gives each head width on that architecture. Counts, no θ.
var tritonAttention = map[tritonAttentionKey]TritonProgram{
	{TritonExtendCached, 128}: {Warps: 4, Regs: 222, Smem: 32776, Fixed: 944, FixedBars: 13, SFU: 33, Tensor: 2097152, Step: 818, StepBars: 9},
	{TritonExtendCached, 256}: {Warps: 4, Regs: 255, Smem: 65544, Fixed: 1949, FixedBars: 13, SFU: 33, Tensor: 4194304, Step: 1429, StepBars: 9},
	{TritonExtendNew, 128}:    {Warps: 4, Regs: 222, Smem: 32776, SFU: 33, Tensor: 2097152, Step: 930, StepBars: 10},
	{TritonExtendNew, 256}:    {Warps: 4, Regs: 255, Smem: 65544, SFU: 33, Tensor: 4194304, Step: 1210, StepBars: 10},
	{TritonDecodeSplit, 128}:  {Warps: 4, Regs: 80, Smem: 21504, Fixed: 536, FixedBars: 3, SFU: 6, Tensor: 262144, Sync: 1, Step: 266, StepBars: 6},
	{TritonDecodeSplit, 256}:  {Warps: 4, Regs: 140, Smem: 41984, Fixed: 765, FixedBars: 3, SFU: 6, Tensor: 524288, Sync: 1, Step: 416, StepBars: 6},
	{TritonDecodeMerge, 128}:  {Warps: 4, Regs: 26, Fixed: 345, SFU: 18},
	{TritonDecodeMerge, 256}:  {Warps: 4, Regs: 26, Fixed: 421, SFU: 18},
}

// TritonAttention is code compiled for a head width; one that was not compiled is an error.
func TritonAttention(code TritonAttentionCode, headDim int64) (TritonProgram, error) {
	k, ok := tritonAttention[tritonAttentionKey{code, headDim}]
	if !ok {
		return k, fmt.Errorf("layer 2 (compiled facts): SGLang's Triton attention kernel %d is not compiled at head width %d", code, headDim)
	}
	return k, nil
}
