// Original to blis. EXPERIMENTAL (substrate/registry/experiments/invariance/e2e/PREREG4.md, amendment P).

package facts

import "fmt"

// MarlinConfig identifies a Marlin MoE instantiation by what changes its k-loop: the weight type (MXFP4,
// or symmetric int4, both with scale groups of 32), the thread configuration and the block's rows.
type MarlinConfig struct {
	MXFP4           bool
	Threads, TN, TK int64 // threads per CTA, thread tile columns and depth
	BlockRows       int64 // block_size_m: 8, 16, 32, 48 or 64
}

// marlinIssueSlices is the k-slices each count covers: the unrolled k-loop holds eight 16-deep slices, and
// the counter leaves out the first and the last, which interleave with the loop's setup and write-back.
const marlinIssueSlices = 6

// marlinSliceIssue is the instructions a warp issues over marlinIssueSlices k-slices of the k-loop, all pipes:
// the _moe_C_stable_libtorch.abi3.so of the engine wheel (sha256
// ef52ee58c410ead0b8afb190838fa4cbcb52075596f67862a03859d984966ac4), its compute_80 PTX compiled for sm_90
// by ptxas 13.0 and listed by nvdisasm 13.5, counted by
// substrate/registry/experiments/invariance/lowering/marlin_issue.py. Counts, no θ.
var marlinSliceIssue = map[MarlinConfig]int64{
	{false, 128, 64, 128, 8}:   587,
	{false, 128, 128, 64, 8}:   580,
	{false, 256, 128, 128, 8}:  573,
	{false, 128, 64, 128, 16}:  612,
	{false, 128, 128, 64, 16}:  586,
	{false, 256, 128, 128, 16}: 583,
	{false, 128, 64, 128, 32}:  760,
	{false, 128, 128, 64, 32}:  670,
	{false, 256, 256, 64, 32}:  629,
	{false, 128, 64, 128, 48}:  916,
	{false, 128, 128, 64, 48}:  825,
	{false, 256, 256, 64, 48}:  786,
	{false, 128, 64, 128, 64}:  1105,
	{false, 128, 128, 64, 64}:  942,
	{false, 256, 256, 64, 64}:  844,
	{true, 128, 64, 128, 8}:    780,
	{true, 128, 128, 64, 8}:    758,
	{true, 256, 128, 128, 8}:   765,
	{true, 128, 64, 128, 16}:   818,
	{true, 128, 128, 64, 16}:   782,
	{true, 256, 128, 128, 16}:  783,
	{true, 128, 64, 128, 32}:   978,
	{true, 128, 128, 64, 32}:   890,
	{true, 256, 256, 64, 32}:   848,
	{true, 128, 64, 128, 48}:   1127,
	{true, 128, 128, 64, 48}:   1014,
	{true, 256, 256, 64, 48}:   967,
	{true, 128, 64, 128, 64}:   1303,
	{true, 128, 128, 64, 64}:   1150,
	{true, 256, 256, 64, 64}:   1064,
}

// marlinTile is a compiled thread configuration: threads, thread_n, thread_k and the block's rows.
type marlinTile struct{ threads, tn, tk, rows int64 }

// marlinMXFP8 is the same count for e4m3 weights with an e8m0 scale per 32 and bf16 activations, of the grouped GEMM
// (_moe_C_stable_libtorch.abi3.so) and of the dense marlin_gemm (_C_stable_libtorch.abi3.so) in vLLM 0.24.0's x86_64 wheel
// (sha256 2d2831aeba311292250df0132dbc4d8e9f42c654536eaec48e6fe58acb1822cf), and the registers of the grouped GEMM's
// instantiations (EIATTR_REGCOUNT). The compute_80 PTX is compiled for sm_90 by ptxas 13.0, as the driver does on compute
// capability 9.0, and listed by nvdisasm 13.1. Counts, no θ.
var marlinMXFP8 = map[marlinTile]struct{ moe, linear, moeRegs int64 }{
	{128, 64, 128, 8}:   {787, 733, 120},
	{128, 128, 64, 8}:   {772, 735, 123},
	{256, 128, 128, 8}:  {774, 737, 120},
	{128, 64, 128, 16}:  {815, 765, 153},
	{128, 128, 64, 16}:  {783, 748, 142},
	{256, 128, 128, 16}: {780, 757, 155},
	{128, 64, 128, 32}:  {978, 857, 218},
	{128, 128, 64, 32}:  {914, 824, 208},
	{256, 256, 64, 32}:  {862, 826, 206},
	{128, 64, 128, 48}:  {1141, 965, 250},
	{128, 128, 64, 48}:  {1016, 929, 249},
	{256, 256, 64, 48}:  {966, 926, 248},
	{128, 64, 128, 64}:  {1310, 1038, 255},
	{128, 128, 64, 64}:  {1133, 991, 255},
	{256, 256, 64, 64}:  {1047, 970, 255},
}

// MarlinMXFP8 is MarlinSliceIssue for MXFP8 weights, of the dense marlin_gemm where linear, else of the grouped GEMM, with
// the registers a thread of the grouped GEMM holds.
func MarlinMXFP8(threads, tn, tk, rows int64, linear bool) (instructions, slices, registers int64, err error) {
	r, ok := marlinMXFP8[marlinTile{threads, tn, tk, rows}]
	if !ok {
		return 0, 0, 0, fmt.Errorf("layer 2 (compiled facts): no MXFP8 Marlin code for %d threads, thread_n %d, thread_k %d, %d rows", threads, tn, tk, rows)
	}
	if linear {
		return r.linear, marlinIssueSlices, 0, nil
	}
	return r.moe, marlinIssueSlices, r.moeRegs, nil
}

// MarlinSliceIssue is a warp's issued instructions per 16-deep k-slice of c, as instructions over slices. An
// instantiation that was not read is an error, never a default.
func MarlinSliceIssue(c MarlinConfig) (instructions, slices int64, err error) {
	n, ok := marlinSliceIssue[c]
	if !ok {
		return 0, 0, fmt.Errorf("layer 2 (compiled facts): no Marlin k-loop count for %+v", c)
	}
	return n, marlinIssueSlices, nil
}

// ogsStepIssue is the instructions a warp issues per 128-deep k-step of triton_kernels v3.5.1's matmul_ogs on
// Hopper-layout MXFP4 weights, by BLOCK_M, at BLOCK_N 256 and 8 warps (128 weights to a thread): Triton 3.5.0's
// sm_90 code, substrate/registry/experiments/invariance/lowering/triton_ogs_kloop.py. Counts, no θ.
var ogsStepIssue = map[int64]int64{16: 920, 32: 1001, 64: 1152, 128: 1455}

// ogsStepWeights is the weights a thread decodes in that step (256 columns x 128 deep over 256 threads).
const ogsStepWeights = 128

// OGSIssuePerWeight is matmul_ogs' issued instructions per weight a thread decodes at BLOCK_M rows, as
// instructions over weights.
func OGSIssuePerWeight(blockM int64) (instructions, weights int64, err error) {
	n, ok := ogsStepIssue[blockM]
	if !ok {
		return 0, 0, fmt.Errorf("layer 2 (compiled facts): no matmul_ogs k-loop count for BLOCK_M %d", blockM)
	}
	return n, ogsStepWeights, nil
}
