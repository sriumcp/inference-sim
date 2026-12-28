// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: Copyright 2023-2024 SGLang Team
// Derived from python/sglang/srt/model_executor/pool_configurator.py at SGLang v1.0.0+c4af57ff93f3 (c4af57ff93f301846fa1da4c31f8523c08c7510d).

package lower

import (
	"github.com/inference-sim/inference-sim/engines/sglang/config"
	"github.com/inference-sim/inference-sim/substrate/contracts/spec/model"
)

// An index key is kept in FP8 beside one fp32 scale for each quantized block of its elements, whatever the cache's own element
// (DSATokenToKVPool.quant_block_size, index_k_with_scale_buffer_dtype, mem_cache/memory_pool.py:5479-5485@c4af57ff).
const (
	indexKeyBlock      = 128
	indexKeyScaleBytes = 4
)

// DSAIndexCellBytes is what the index keys of DeepSeek's sparse attention add to a token's KV bytes on a rank, beside the latent
// row the kernel counts (_compute_dsa_indexer_cell_size, model_executor/pool_configurator.py:663-760@c4af57ff): one key a layer
// that ranks the cache, over the tokens it stands for. A layer that reads the rows an earlier one chose keeps none, but a
// release that allocates them all the same counts them too (config.Release.IndexKeysEverywhere), and a drafter's layers count
// always. Zero is another model.
func DSAIndexCellBytes(g *model.Graph, rel config.Release, drafting bool) int64 {
	if archTable[g.Global.Architecture].compressedKV {
		return 0
	}
	key, sparse := map[string]int64{}, map[string]bool{}
	var widest int64
	for i := range g.LayerKinds {
		k := &g.LayerKinds[i]
		for _, n := range k.Nodes {
			sparse[k.ID] = sparse[k.ID] || n.ReadsEngineKV() && n.AttentionKind == model.AttentionSparseMLA
		}
		if ix := nodeOf(k, model.OpAttention, "block_index_scores"); ix != nil && sparse[k.ID] {
			per := int64(ix.HeadDim + ix.HeadDim/indexKeyBlock*indexKeyScaleBytes)
			pool := int64(max(ix.CompressRatio, 1))
			key[k.ID] = (per + pool - 1) / pool
			widest = max(widest, key[k.ID])
		}
	}
	var cell int64
	count := func(ids []string, every bool) {
		for _, id := range ids {
			if every && sparse[id] {
				cell += widest
			} else {
				cell += key[id]
			}
		}
	}
	count(g.Stack.Expand(), rel.IndexKeysEverywhere)
	if drafting && g.Speculator != nil {
		count(g.Speculator.Stack.Expand(), true)
	}
	return cell
}
