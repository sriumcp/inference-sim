// Original to blis-vllm. EXPERIMENTAL (substrate/registry/experiments/invariance/DESIGN_R4.md §2, Layer 6).
// MiniMax-M3's NVFP4 caches on compute capability 10, by code analysis of vLLM 3b3ffc97 (vllm/models/minimax_m3, M3 below)
// and of the MSA library it vendors (vllm-project/MSA 14437868, python/fmha_sm100, MSA below).
//
// With a packed main and a packed index cache every kernel of the block-sparse attention is the library's and reads the
// queries in fp8:
//
//   - Decode rows (M3/nvidia/indexer_nvfp4.py, MSA/cute/q8_indexer_interface.py BatchDecodeIndexerQ8KV4Wrapper.run): one
//     launch scores a request's packed keys for its rows, up to eight, reading them once, and one picks the blocks; one
//     launch attends them (M3/nvidia/msa_cutlass_sparse_decode.py, MSA/decode_q8kv4).
//   - Prompt rows: one launch unpacks the requests' index keys to fp8 (M3/nvidia/ops/gather_nvfp4_index_k.py), one scores
//     them and one picks the blocks (BatchPrefillIndexerQ8KV8Wrapper), then the lists of the queries of each block, the
//     attention over the packed blocks and the merge of its partial outputs (MSA/prefill_q8kv4/interface.py run_prefill).
//
// They are the launches csa.blockSparse makes of a packed cache. Stated simplifications:
//
//   - From 512 tokens the first projection and the kernel after it are one launch (M3/nvidia/ops/qkv_index_fused_epilogue.py),
//     priced as the two.
//   - Up to 32 tokens the last kernel of the routed experts is folded in the next norm (M3/nvidia/ops/finalize_allreduce_norm.py),
//     priced where it was.
//   - The decode's plans, a few launches a step outside the graph (the wrappers' plan), are not priced.
//   - The Python at the attention's break of a step with prompt rows is that of the fp8 path (m3BreakPrefill).

package lowering

import (
	"fmt"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan/shapeflag"
	"github.com/inference-sim/inference-sim/substrate/contracts/spec/model"
)

// The packed kernels' limits: rows a request the decode's scores take (indexer_nvfp4.py DECODE_QUERY_LEN), and query heads per
// key-value head the prompt's attention takes (MSA/q8kv4_prefill_adapter.py _GQA_RATIO).
const (
	m3PackedRows  = 8
	m3PackedRatio = 16
)

// m3Packed is whether the deployment's caches of block-sparse attention are packed in NVFP4, or why they are not lowered.
func (f *forwardBuilder) m3Packed(kind *model.LayerKind, hq, hk int) (bool, error) {
	main, index := f.eng.CacheDType == "nvfp4", f.eng.IndexerKVDType == "nvfp4"
	if !main && !index {
		return false, nil
	}
	refuse := func(format string, a ...any) (bool, error) {
		return false, fmt.Errorf("layer 6 (engine lowering): MiniMax-M3's NVFP4 caches "+format, a...)
	}
	rows := 1
	if s := f.eng.Speculative; s != nil {
		rows += s.NumSpecTokens
	}
	switch {
	case !computeCapability10(f.arch):
		return refuse("need compute capability 10, not %s (vLLM refuses them there)", f.arch)
	case f.eng.VLLMBuild != "":
		return refuse("are lowered for the vLLM release modelled, not build %q", f.eng.VLLMBuild)
	case !main || !index:
		return refuse("are lowered packed together, not kv_cache_dtype %q beside indexer_kv_dtype %q", f.eng.CacheDType, f.eng.IndexerKVDType)
	case hq != m3PackedRatio*hk || hk != 1 && hk != 2 && hk != 4:
		return refuse("are read at 16 query heads a key-value head and 1, 2 or 4 key-value heads a rank, not %d and %d", hq, hk)
	case rows > m3PackedRows:
		return refuse("are scored for up to 8 rows a request, not %d (num_speculative_tokens)", rows)
	case nodeOf(kind, model.Op("Attention"), "block_index_scores") == nil:
		return refuse("are lowered where every layer selects its blocks: layer kind %q has ordinary attention", kind.ID)
	}
	return true, nil
}

// m3PackedKernels are the kernels of the packed caches: the library's, over a buffer of every row's scores.
const m3PackedKernels = shapeflag.ScoreBuffer

// packedBytes is the bytes of n elements in NVFP4, a block scale of one byte for 16 of them.
func packedBytes(n int) int { return n/2 + n/16 }
