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
