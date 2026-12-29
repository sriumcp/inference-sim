// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: Copyright 2023-2024 SGLang Team
// Derived from python/sglang/srt/model_executor/pool_configurator.py at SGLang v1.0.0+c4af57ff93f3 (c4af57ff93f301846fa1da4c31f8523c08c7510d).
// Derived from python/sglang/srt/models/gpt_oss.py at SGLang v1.0.0+c4af57ff93f3 (c4af57ff93f301846fa1da4c31f8523c08c7510d).

package lower

import (
	"fmt"

	"github.com/inference-sim/inference-sim/engines/sglang/config"
	"github.com/inference-sim/inference-sim/substrate/contracts/spec/model"
)

// EagleFullCellBytes sizes the full pool for a per-head KV cache. Both the
// default and hybrid SWA configurators charge each full draft layer at the
// target's per-layer size (model_executor/pool_configurator.py:314-378,
// 584-595,833-844,857-889,912-919@c4af57ff). Zero keeps the kernel's sizing
// for a pool without a full draft layer or with a specialized cache layout.
func EagleFullCellBytes(g *model.Graph, attnTP int, kvCacheDtype string) (int64, error) {
	if g.Speculator == nil || archTable[g.Global.Architecture].compressedKV {
		return 0, nil
	}
	elem, err := poolElementBytes(attnTP, kvCacheDtype)
	if err != nil {
		return 0, err
	}
	full := make(map[string]int64, len(g.LayerKinds))
	for _, k := range g.LayerKinds {
		for _, n := range k.Nodes {
			if !n.ReadsEngineKV() || n.Window > 0 {
				continue
			}
			if n.AttentionKind.LatentKV() || len(n.Caches) > 0 {
				return 0, nil
			}
			full[k.ID] = layerKVBytes(n, attnTP, elem)
		}
	}
	// Count only layers that keep full KV. A draft stack can also contain
	// non-attention layers, and it runs multiple times over the same pool.
	var targetBytes, targetLayers, draftLayers int64
	for _, id := range g.Stack.Expand() {
		if b := full[id]; b > 0 {
			targetBytes += b
			targetLayers++
		}
	}
	for _, id := range g.Speculator.Stack.Expand() {
		if full[id] > 0 {
			draftLayers++
		}
	}
	if targetLayers == 0 || draftLayers == 0 {
		return 0, nil
	}
	return targetBytes + targetBytes*draftLayers/targetLayers, nil
}

// DSparkCellDelta is what DSpark's drafter adds to a token's KV bytes beyond the kernel's count, which holds the
// drafter's layers at the target's element: SGLang charges the drafter's own heads and layers at the element the
// drafter's pool resolves (dflash_draft_cell_size_per_token, speculative/dflash_utils.py:122-158; resolve_dflash_
// draft_cell_size, mem_cache/draft_kv_budget.py:14-55; configure_kv_cache_dtype, mem_cache/kv_cache_dtype.py:
// 38-120@c4af57ff). An unstated draftKV is the target's. The kernel holds a windowed layer as a bounded ring and counts
// no byte of it per token, while the drafter's pool keeps a row for every token of the target's
// (dflash_draft_cell_size_per_token reads no window), so such a layer is charged whole.
func DSparkCellDelta(g *model.Graph, attnTP int, kvCacheDtype string, draftKV *string) (int64, error) {
	if g.Speculator == nil {
		return 0, nil
	}
	drafts := kvCacheDtype
	if draftKV != nil {
		drafts = *draftKV
	}
	target, err := poolElementBytes(attnTP, kvCacheDtype)
	if err != nil {
		return 0, err
	}
	own, err := poolElementBytes(attnTP, drafts)
	if err != nil {
		return 0, err
	}
	var delta int64
	for _, id := range g.Speculator.Stack.Expand() {
		for _, k := range g.LayerKinds {
			for _, n := range k.Nodes {
				if k.ID != id || !n.ReadsEngineKV() {
					continue
				}
				if n.AttentionKind.LatentKV() {
					if draftKV == nil {
						continue
					}
					return 0, &NotLowered{Name: "speculative_draft_kv_cache_dtype=" + *draftKV + " on a drafter with latent attention", Issue: issueLower}
				}
				delta += layerKVBytes(n, attnTP, own)
				if n.Window <= 0 {
					delta -= layerKVBytes(n, attnTP, target)
				}
			}
		}
	}
	return delta, nil
}

// SWACellBytes is HybridSWAPoolConfigurator._swa_cell_bytes on one attention rank: the bytes one token
// takes in the SWA pool, swa_per_token = max(1, kv_heads // attn_tp_size) x (head_dim + v_head_dim) x the
// KV element, times the main stack's sliding-window attention layers (pool_configurator.py:790-793,
// 839-844, 920-926@c4af57ff). The window of a layer is its graph node's; the layer kinds a drafter adds are
// not counted.
//
// Zero is a model SGLang does not size with that configurator: one whose stack does not mix
// sliding-window and full attention layers (is_hybrid_swa_model, configs/model_config.py:2960-3027@c4af57ff,
// whose listed architectures, GPT-OSS and Laguna among them, are mixed stacks, and Laguna only with a
// sliding window), or one on the compressed-KV path, whose own configurator create_memory_pool_configurator
// picks first (pool_configurator.py:1893-1901@c4af57ff).
func SWACellBytes(g *model.Graph, attnTP int, kvCacheDtype string) (int64, error) {
	elem, err := poolElementBytes(attnTP, kvCacheDtype)
	if err != nil {
		return 0, err
	}
	kinds := map[string]*model.LayerKind{}
	for i := range g.LayerKinds {
		kinds[g.LayerKinds[i].ID] = &g.LayerKinds[i]
	}
	var total int64
	full := false
	for _, id := range g.Stack.Expand() {
		k, ok := kinds[id]
		if !ok {
			continue
		}
		for _, n := range k.Nodes {
			if n.Op != model.OpAttention {
				continue
			}
			if n.Window <= 0 {
				full = true
				continue
			}
			total += layerKVBytes(n, attnTP, elem)
		}
	}
	// MiniMax-M3's window is the blocks a query chooses anywhere in its context, not a sliding window: the model is
	// none of the listed ones and its pool keeps every token (MiniMaxSparseCellBytes).
	if !full || archTable[g.Global.Architecture].compressedKV || config.IsMiniMaxM3(g.Global.Architecture) {
		return 0, nil
	}
	return total, nil
}

func poolElementBytes(attnTP int, kvCacheDtype string) (int, error) {
	if attnTP < 1 {
		return 0, fmt.Errorf("lower: attention tensor parallel width %d", attnTP)
	}
	elem, ok := kvElementBytes(kvCacheDtype)
	if !ok {
		return 0, &NotLowered{Name: "kv_cache_dtype=" + kvCacheDtype, Issue: issueLower}
	}
	return elem, nil
}

func layerKVBytes(n model.Node, attnTP, elem int) int64 {
	return int64(max(1, n.NumKVHeads/attnTP)) * 2 * int64(n.HeadDim) * int64(elem)
}

// SlidingWindowSize is the KV cache configurator's sliding_window_size, the window its SWA request cap
// is sized from: a model with get_attention_sliding_window_size states its own (GPT-OSS's and Inkling's are the
// configuration's sliding window less one, gpt_oss.py:126-127, inkling.py:1104-1105@c4af57ff), and any other hybrid SWA model
// reads the configuration's sliding_window (resolve_sliding_window_size,
// model_runner_components/load_model_utils.py:213-226@c4af57ff), which the graph states as the window.
// Zero is a model with no sliding-window layer.
func SlidingWindowSize(g *model.Graph) int {
	w := 0
	for _, r := range model.WindowRings(g) {
		w = max(w, r.Window)
	}
	if a := g.Global.Architecture; w > 0 && (a == "GptOssForCausalLM" || a == config.InklingArch) {
		return w - 1
	}
	return w
}

// kvElementBytes is the KV element kv_cache_dtype names (kv_cache_hook.py:40-47@297e54fd); false is a
// dtype the lowering does not take.
func kvElementBytes(kvCacheDtype string) (int, bool) {
	switch kvCacheDtype {
	case "auto", "bf16", "bfloat16", "float16", "half":
		return 2, true
	case "fp8_e4m3", "fp8_e5m2":
		return 1, true
	}
	return 0, false
}
