// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: Copyright 2023-2024 SGLang Team
// Derived from python/sglang/srt/model_executor/pool_configurator.py at SGLang v1.0.0+c4af57ff93f3 (c4af57ff93f301846fa1da4c31f8523c08c7510d).
// Derived from python/sglang/srt/mem_cache/minimax_m3_nvfp4_pool.py at SGLang v1.0.0+c4af57ff93f3 (c4af57ff93f301846fa1da4c31f8523c08c7510d).

package lower

import (
	"github.com/inference-sim/inference-sim/engines/sglang/config"
	"github.com/inference-sim/inference-sim/substrate/contracts/spec/model"
)

// Packed NVFP4 keeps a 4-bit element and one scale byte for each 16 of them (minimax_m3_nvfp4_pool.py:32,37-55), so
// 16 elements take 9 bytes.
const (
	packedGroup      = 16
	packedGroupBytes = 9
	packedElement    = float64(packedGroupBytes) / packedGroup
)

// packsNVFP4KV is uses_minimax_m3_packed_nvfp4_kv (configs/model_config.py:535-546) on CUDA: the KV cache of a
// server that runs quantization minimax_m3_nvfp4 on Blackwell is MiniMaxM3Nvfp4KVPool, packed whatever element
// kv_cache_dtype names. Below Blackwell the resolution leaves the cache at the model's dtype.
func packsNVFP4KV(a *config.ServerArgs, chip config.Chip) bool {
	return a.Quantization != nil && *a.Quantization == "minimax_m3_nvfp4" && chip.Capability[0] >= 10
}

// MiniMaxSparseCellBytes is the KV bytes one token takes on a rank under MiniMax-M3's sparse-attention pool
// (pool_configurator.py:490-573@c4af57ff): each layer keeps every token's keys and values, whatever number of blocks its
// attention reads, and beside them the index keys the blocks are chosen by. Zero is another model.
func MiniMaxSparseCellBytes(g *model.Graph, a *config.ServerArgs, chip config.Chip) (int64, error) {
	if !config.IsMiniMaxM3(g.Global.Architecture) {
		return 0, nil
	}
	attnTP := ParallelOf(a).AttnTPSize
	elem, err := poolElementBytes(attnTP, a.KvCacheDtype)
	if err != nil {
		return 0, err
	}
	// get_minimax_sparse_index_dtype (mem_cache/memory_pool.py:6170-6183): the index keys take the cache's element on
	// Hopper and where the attention runs in FP8 (m3_fp8_attn_gemm_enabled, server_args.py:598-616), else the model's.
	index := bf16Bytes
	fp8Attention := chip.Capability[0] == 10 && a.AttentionBackend != nil && *a.AttentionBackend == "trtllm_mha"
	if a.KvCacheDtype == "fp8_e4m3" && (chip.Capability[0] == 9 || fp8Attention) {
		index = elem
	}
	packed := packsNVFP4KV(a, chip)
	kinds := map[string]int64{}
	for _, k := range g.LayerKinds {
		for _, n := range k.Nodes {
			if n.Op != model.OpAttention {
				continue
			}
			if n.ReadsEngineKV() {
				b := layerKVBytes(n, attnTP, elem)
				if packed {
					b = layerKVBytes(n, attnTP, 1) * packedGroupBytes / packedGroup
				}
				kinds[k.ID] += b
			}
			for _, c := range n.Caches {
				elements := int64(c.BytesPerEntry / bf16Bytes)
				if packed {
					kinds[k.ID] += elements * packedGroupBytes / packedGroup
				} else {
					kinds[k.ID] += elements * int64(index)
				}
			}
		}
	}
	var cell int64
	for _, id := range g.Stack.Expand() {
		cell += kinds[id]
	}
	return cell, nil
}

// DraftCellBytes is the KV bytes one token takes in a block drafter's own pool on a rank
// (dflash_draft_cell_size_per_token, speculative/dflash_utils.py:122-158@c4af57ff): its layers at the element that pool
// resolves, windowed or not, the target's where draftKV states none.
func DraftCellBytes(g *model.Graph, attnTP int, kvCacheDtype string, draftKV *string) (int64, error) {
	if g.Speculator == nil {
		return 0, nil
	}
	if draftKV != nil {
		kvCacheDtype = *draftKV
	}
	elem, err := poolElementBytes(attnTP, kvCacheDtype)
	if err != nil {
		return 0, err
	}
	var cell int64
	for _, id := range g.Speculator.Stack.Expand() {
		for _, k := range g.LayerKinds {
			for _, n := range k.Nodes {
				if k.ID == id && n.ReadsEngineKV() {
					cell += layerKVBytes(n, attnTP, elem)
				}
			}
		}
	}
	return cell, nil
}
