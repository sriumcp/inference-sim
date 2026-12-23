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

// marlinSliceIssue is the instructions a warp issues per 16-deep k-slice of the unrolled k-loop, all pipes:
// vllm 0.30.0's _moe_C_stable_libtorch.abi3.so (wheel sha256
// ef52ee58c410ead0b8afb190838fa4cbcb52075596f67862a03859d984966ac4), its compute_80 PTX compiled for sm_90
// by ptxas 13.0 and listed by nvdisasm 13.5, counted by
// substrate/registry/experiments/invariance/lowering/marlin_issue.py. Counts, no θ.
var marlinSliceIssue = map[MarlinConfig]float64{
	{false, 128, 64, 128, 8}:   97.8,
	{false, 128, 128, 64, 8}:   96.7,
	{false, 256, 128, 128, 8}:  95.5,
	{false, 128, 64, 128, 16}:  102.0,
	{false, 128, 128, 64, 16}:  97.7,
	{false, 256, 128, 128, 16}: 97.2,
	{false, 128, 64, 128, 32}:  126.7,
	{false, 128, 128, 64, 32}:  111.7,
	{false, 256, 256, 64, 32}:  104.8,
	{false, 128, 64, 128, 48}:  152.7,
	{false, 128, 128, 64, 48}:  137.5,
	{false, 256, 256, 64, 48}:  131.0,
	{false, 128, 64, 128, 64}:  184.2,
	{false, 128, 128, 64, 64}:  157.0,
	{false, 256, 256, 64, 64}:  140.7,
	{true, 128, 64, 128, 8}:    130.0,
	{true, 128, 128, 64, 8}:    126.3,
	{true, 256, 128, 128, 8}:   127.5,
	{true, 128, 64, 128, 16}:   136.3,
	{true, 128, 128, 64, 16}:   130.3,
	{true, 256, 128, 128, 16}:  130.5,
	{true, 128, 64, 128, 32}:   163.0,
	{true, 128, 128, 64, 32}:   148.3,
	{true, 256, 256, 64, 32}:   141.3,
	{true, 128, 64, 128, 48}:   187.8,
	{true, 128, 128, 64, 48}:   169.0,
	{true, 256, 256, 64, 48}:   161.2,
	{true, 128, 64, 128, 64}:   217.2,
	{true, 128, 128, 64, 64}:   191.7,
	{true, 256, 256, 64, 64}:   177.3,
}

// MarlinSliceIssue is a warp's issued instructions per 16-deep k-slice of c. An instantiation that was not
// read is an error, never a default.
func MarlinSliceIssue(c MarlinConfig) (float64, error) {
	n, ok := marlinSliceIssue[c]
	if !ok {
		return 0, fmt.Errorf("layer 2 (compiled facts): no Marlin k-loop count for %+v", c)
	}
	return n, nil
}
