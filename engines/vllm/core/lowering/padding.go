// Original to blis-vllm.

package lowering

import "github.com/inference-sim/inference-sim/substrate/contracts/engine/plan/shapeflag"

// paddingPicks is what an experts entry states of the rows that pad the ranks of a data-parallel group to one width
// (shapeflag.AlikeFirst, AlikeByBias), in a build that sends them to the experts; 0 elsewhere.
//
// Inside a CUDA graph the attention writes no output for such a row, so its hidden state is what the memory held and its router
// scores are not numbers ("NaN gating (from degenerate hidden states in CUDA graph padding)", topk_softmax_kernels.cu topkGating
// @7f616c32). A top-k that compares them as they are ranks the experts by index: FlashInfer's own by the key's bits, whose ties
// go to the lower index (RoutingKernelTopK.cuh makeCmpVal), vLLM's because no comparison with them holds. Since v0.20.0
// topk_softmax and topk_sigmoid clear them first (28c222157b): the router's bias then ranks the experts, where it has one
// (byBias), and the index where it has none.
//
// Only MiniMax-M2 and M3 state it. DeepSeek-V4's attention leaves those rows unwritten too, but its measured servers do not
// show the crowd: they are up to 1.6 times as fast as ones whose padding rows all went to expert 0. Why is not known.
func (f *forwardBuilder) paddingPicks(byBias bool) int {
	switch {
	case !f.build.RoutesPadding || f.ep < 2 || f.tp != 1:
		return 0
	case byBias:
		return shapeflag.AlikeByBias
	}
	return shapeflag.AlikeFirst
}
