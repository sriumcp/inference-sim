// Original to blis-vllm.

package kernelmodel

import (
	"fmt"

	"github.com/inference-sim/inference-sim/engines/vllm/core/engineconfig"
)

const archMiniMaxM3 = "MiniMaxM3SparseForConditionalGeneration"

// m3PackedKeyBytes is the bytes of a key of headDim elements in NVFP4: two elements to the byte and a block scale of one
// byte for 16 of them (nvfp4_kv_cache_full_dim, vllm/utils/torch_utils.py:543-545@3b3ffc97; the same for the indexer's keys,
// vllm/models/minimax_m3/common/indexer.py:146@3b3ffc97).
func m3PackedKeyBytes(headDim int) int { return headDim/2 + headDim/16 }

// m3PageBytes states the bytes of a token in one head of MiniMax-M3's caches where the target's and the drafter's differ, or
// the target's is packed: an NVFP4 cache keeps a head's keys and values in two slots of m3PackedKeyBytes a token
// (MiniMaxM3SparseMSANvfp4Backend.customize_spec, vllm/models/minimax_m3/nvidia/sparse_attention_msa.py@3b3ffc97), and the
// drafter's is speculative_config.kv_cache_dtype, or the target's where none is stated (vllm/config/speculative.py:431-438@3b3ffc97).
// The indexer's runs state their own. Where one plain dtype covers every layer it states nothing: the memory model's bytes do.
func m3PageBytes(runs []KVLayerRun, engine engineconfig.Engine, target string) error {
	draft := target
	if s := engine.Speculative; s != nil && s.KVCacheDType != "" {
		draft = s.KVCacheDType
	}
	if target != "nvfp4" && draft == target {
		return nil
	}
	head := func(dtype string, headDim int) (int, error) {
		switch dtype {
		case "nvfp4":
			return 2 * m3PackedKeyBytes(headDim), nil
		case "", "auto", "bfloat16", "float16":
			return 4 * headDim, nil
		case "fp8", "fp8_e4m3", "fp8_e5m2":
			return 2 * headDim, nil
		}
		return 0, fmt.Errorf("cache dtype %q is not sized for MiniMax-M3's attention layers", dtype)
	}
	for i := range runs {
		r := &runs[i]
		if r.Spec == "indexer" {
			continue
		}
		dtype := target
		if r.Draft {
			dtype = draft
		}
		b, err := head(dtype, r.HeadSize)
		if err != nil {
			return err
		}
		r.StateBytes = b
	}
	return nil
}
