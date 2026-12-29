// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: Copyright 2023-2024 SGLang Team
// Derived from python/sglang/srt/configs/mamba_utils.py at SGLang v1.0.0+c4af57ff93f3 (c4af57ff93f301846fa1da4c31f8523c08c7510d).
// Derived from python/sglang/srt/mem_cache/allocation_sizing.py at SGLang v1.0.0+c4af57ff93f3 (c4af57ff93f301846fa1da4c31f8523c08c7510d).

package lower

import (
	"fmt"
	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/contracts/spec/model"

	"github.com/inference-sim/inference-sim/engines/sglang/config"
	"github.com/inference-sim/inference-sim/engines/sglang/core/cache"
)

// issueHybrid is the issue that models the hybrid (Gated DeltaNet plus attention) model's cache.
const issueHybrid = "inference-sim/inference-sim#2366"

// lowerRecurrent states, for a model with recurrent layers, the width of the recurrent state's
// element and how many states a request keeps.
//
// The state's element is the temporal state's dtype: mamba2_state_dtype
// (configs/mamba_utils.py:47-110@297e54fd) takes SGLANG_MAMBA_SSM_DTYPE, which --mamba-ssm-dtype
// sets (arg_groups/serving_hook.py:439), then the model configuration's mamba_ssm_dtype, which
// the graph carries as the recurrent node's state_dtype, then float32. The convolution state is
// bfloat16 unless SGLANG_MAMBA_CONV_DTYPE names another width; that variable is not an input of
// Resolve (the oracle clears every SGLANG_ variable), so the width is bfloat16. The plan carries
// one state width, so the convolution state, a few percent of the state's elements, is priced at
// the temporal state's width; the plan notes it.
//
// With the radix cache off a request holds one slot of the mamba pool, the latest state
// (RecurrentLatest). With it on, SGLang keeps the states of cached prefixes in that pool by the
// mamba radix-cache strategy. For extra_buffer a request also holds tracking slots beside its
// working slot (get_mamba_tracking_slots, mem_cache/allocation_sizing.py:11-19): 2 with the
// overlap schedule, 1 without it or with extra_buffer_lazy, so 3 states a request with overlap and
// 2 otherwise. The plan's page-aligned word prices 2 (memory.go RecurrentStateBytes: two pages
// plus speculation and prefill checkpoints), so it is one state short with overlap, and it states
// neither the snapshot interval (mamba_track_interval) nor the pool's share of the cache budget.
// The pool is refused by name until the scheduler's side of it is lowered (#2366).
func lowerRecurrent(a *config.ServerArgs, g *model.Graph, c *plan.CacheFormat, note func(name, value, reason string)) error {
	var graphDType model.DType
	mixed := false
	g.EachNode(func(_ string, n model.Node) {
		if n.Op != model.OpRecurrentUpdate || n.RecurrentKind == model.RecurrentShortConv {
			// The short convolution of the per-layer embedding is not a mamba-pool state: it lives in the
			// PLE side-state pool at the convolution width (StatePerRequestBytes).
			return
		}
		if graphDType != "" && n.StateDType != graphDType {
			mixed = true
		}
		graphDType = n.StateDType
	})
	if mixed {
		return &NotLowered{Name: "recurrent layers with different state dtypes", Issue: issueHybrid}
	}
	temporal := model.DTypeFP32 // mamba2_state_dtype's default
	if graphDType != "" {
		temporal = graphDType
	}
	if a.MambaSsmDtype != nil {
		switch *a.MambaSsmDtype {
		case "float32":
			temporal = model.DTypeFP32
		case "bfloat16":
			temporal = model.DTypeBF16
		case "float16":
			temporal = model.DTypeFP16
		default:
			return &NotLowered{Name: "mamba_ssm_dtype=" + *a.MambaSsmDtype, Issue: issueHybrid}
		}
	}
	c.StateElementBytes = temporal.Bytes()
	note("recurrent_state_width", string(temporal),
		"the temporal state's dtype (mamba_ssm_dtype); the bfloat16 convolution state is priced at the same width")
	if a.DisableRadixCache {
		c.Recurrent = plan.RecurrentLatest
		return nil
	}
	if a.EnableInt8MambaCheckpoint {
		return &NotLowered{Name: "int8 mamba checkpoints", Issue: "inference-sim/inference-sim#2460"}
	}
	switch a.MambaRadixCacheStrategy {
	case "extra_buffer", "extra_buffer_lazy":
		c.Recurrent = plan.RecurrentTracked
		c.TrackingSlots = cache.MambaTrackingSlots(true, !a.DisableOverlapSchedule, a.MambaRadixCacheStrategy == "extra_buffer_lazy")
	case "no_buffer":
		// The cached states of prefixes are slots of the same pool, which the engine sizes; a request
		// itself holds its working state alone.
		c.Recurrent = plan.RecurrentLatest
	default:
		return &NotLowered{Name: "the mamba radix cache (strategy " + a.MambaRadixCacheStrategy + ")", Issue: issueHybrid}
	}
	return nil
}

// StatePerRequestBytes is mamba_cache_per_req (Mamba2CacheParams.mamba_cache_per_req, configs/mamba_utils.py)
// of a Gated-DeltaNet model on one rank: for every recurrent layer, its convolution state (the
// layer's intermediate width over tp, by the kernel less one, in bfloat16) and its temporal state
// (value heads over tp, by the head width squared, in the temporal dtype). The graph states the
// dimensions of the whole model; the head and width counts must divide by tp (SGLang pads the key
// groups when they do not; a graph that states no group count is taken to have the 16 of the catalog's
// Gated-DeltaNet models, so a width above 16 is refused). A recurrent family other than
// Gated DeltaNet, Mamba2 and Kimi delta attention is refused by name. mambaSsmDtype is --mamba-ssm-dtype, nil when unset.
func StatePerRequestBytes(g *model.Graph, tp int, mambaSsmDtype *string) (int64, error) {
	if tp < 1 {
		return 0, fmt.Errorf("lower: tensor parallel width %d", tp)
	}
	if g.Global.Architecture == config.InklingArch {
		return inklingStateBytes(g, tp), nil
	}
	kinds := map[string]*model.LayerKind{}
	for i := range g.LayerKinds {
		kinds[g.LayerKinds[i].ID] = &g.LayerKinds[i]
	}
	var total int64
	ngram := false
	for _, id := range g.Stack.Expand() {
		k, ok := kinds[id]
		if !ok {
			continue
		}
		for _, n := range k.Nodes {
			if n.Op != model.OpRecurrentUpdate {
				continue
			}
			if n.RecurrentKind == model.RecurrentMamba2 {
				b, err := mamba2StateBytes(n, tp, mambaSsmDtype)
				if err != nil {
					return 0, err
				}
				total += b
				continue
			}
			if n.RecurrentKind == model.RecurrentShortConv {
				// ShortConvPool (mem_cache/ple_state_pool.py@c4af57ff): per layer a replicated state of
				// intermediate_size channels by (kernel - 1) x dilation positions in the convolution dtype
				// (bfloat16), short_conv_state_shape (configs/qwen4_exp.py:102-109); and once per request the
				// N-gram context of dilation - 1 int64 token ids, the part ngram_context_len states.
				total += int64(n.IntermediateSize) * int64(n.ConvKernel-1) * int64(max(n.ConvDilation, 1)) * 2
				if !ngram {
					ngram = true
					total += 8 * int64(max(n.ConvDilation-1, 0))
				}
				continue
			}
			if n.RecurrentKind == model.RecurrentKDA {
				b, err := kdaStateBytes(n, tp, mambaSsmDtype)
				if err != nil {
					return 0, err
				}
				total += b
				continue
			}
			if n.RecurrentKind != model.RecurrentGDN {
				return 0, &NotLowered{Name: "the state of recurrent family " + string(n.RecurrentKind), Issue: issueHybrid}
			}
			if n.IntermediateSize%tp != 0 || n.NumHeads%tp != 0 || (n.NumGroups > 0 && n.NumGroups%tp != 0) || (n.NumGroups == 0 && tp > 16) {
				return 0, &NotLowered{Name: fmt.Sprintf("a state of %d channels and %d heads at tensor parallel width %d", n.IntermediateSize, n.NumHeads, tp), Issue: issueHybrid}
			}
			temporal := temporalDType(n, mambaSsmDtype)
			conv := int64(n.IntermediateSize/tp) * int64(n.ConvKernel-1) * 2
			total += conv + int64(float64(n.NumHeads/tp*n.StateSize*n.StateSize)*temporal.Bytes())
		}
	}
	return total, nil
}

// ReplayRecordBytes is replayssm_ring_bytes_per_req (configs/mamba_utils.py:127-160@c4af57ff) over a graph's delta nets on
// one rank: what a request records of rows tokens under --enable-linear-replayssm-spec, in bfloat16 with fp32 gates.
// Gated DeltaNet records updates and keys in two halves and a gate a head; Kimi delta attention its raw inputs, the same
// updates and keys, and a gate a channel, and every state slot holds its record (perSlot).
func ReplayRecordBytes(g *model.Graph, tp, rows int) (bytes int64, perSlot bool, err error) {
	kinds := map[string]*model.LayerKind{}
	for i := range g.LayerKinds {
		kinds[g.LayerKinds[i].ID] = &g.LayerKinds[i]
	}
	for _, id := range g.Stack.Expand() {
		k, ok := kinds[id]
		if !ok {
			continue
		}
		for _, n := range k.Nodes {
			if n.Op != model.OpRecurrentUpdate || n.RecurrentKind != model.RecurrentGDN && n.RecurrentKind != model.RecurrentKDA {
				continue
			}
			keys, vector := (n.IntermediateSize/n.StateSize-n.NumHeads)/2, 0 // the convolution's channels are q, k and v
			if n.RecurrentKind == model.RecurrentKDA {
				keys, vector, perSlot = n.NumHeads, n.NumHeads*n.StateSize*4, true
			}
			if keys <= 0 || keys%tp != 0 || n.NumHeads%tp != 0 {
				return 0, false, &NotLowered{Name: fmt.Sprintf("a replayed state of %d and %d heads at tensor parallel width %d", keys, n.NumHeads, tp), Issue: issueHybrid}
			}
			bytes += int64(rows) * int64(2*(keys+n.NumHeads)*n.StateSize*bf16Bytes+n.NumHeads*4+vector) / int64(tp)
		}
	}
	return bytes, perSlot, nil
}

// kdaStateBytes is one Kimi delta attention layer's part of mamba_cache_per_req on one rank (KimiLinearStateShape.create,
// configs/mamba_utils.py:323-367): the convolution window is conv_kernel-1 rows of the query, key and value widths,
// each heads x head_dim over tp, in bfloat16, and the temporal state is heads/tp by head_dim by head_dim in the
// temporal dtype. state_size is head_dim.
func kdaStateBytes(n model.Node, tp int, mambaSsmDtype *string) (int64, error) {
	if n.NumHeads <= 0 || n.NumHeads%tp != 0 || n.StateSize <= 0 || n.ConvKernel < 1 {
		return 0, &NotLowered{Name: fmt.Sprintf("a KDA state of %d heads at tensor parallel width %d", n.NumHeads, tp), Issue: issueHybrid}
	}
	heads := n.NumHeads / tp
	conv := int64(3*heads*n.StateSize) * int64(n.ConvKernel-1) * 2
	return conv + int64(float64(heads*n.StateSize*n.StateSize)*temporalDType(n, mambaSsmDtype).Bytes()), nil
}

// temporalDType is mamba2_state_dtype's temporal element (configs/mamba_utils.py:47-110): --mamba-ssm-dtype,
// then the recurrent node's state_dtype, then float32.
func temporalDType(n model.Node, mambaSsmDtype *string) model.DType {
	temporal := n.StateDType
	if temporal == "" {
		temporal = model.DTypeFP32
	}
	if mambaSsmDtype != nil {
		switch *mambaSsmDtype {
		case "float32":
			temporal = model.DTypeFP32
		case "bfloat16":
			temporal = model.DTypeBF16
		case "float16":
			temporal = model.DTypeFP16
		}
	}
	return temporal
}

// mamba2StateBytes is one Mamba2 layer's part of mamba_cache_per_req (Mamba2CacheParams, configs/
// mamba_utils.py:116-125) on one rank of the attention tensor-parallel group, the shape Nemotron-H builds
// (NemotronHConfig.mamba2_cache_params, configs/nemotron_h.py:444-458; Mamba2StateShape.create,
// configs/mamba_utils.py:194-243): the convolution state is conv_dim/tp by conv_kernel-1 in bfloat16, with
// conv_dim = intermediate_size + 2 n_groups state_size, and the temporal state is num_heads/tp by head_dim
// (intermediate_size/num_heads) by state_size in the temporal dtype. SGLang widens n_groups to cover each
// head shard when tp does not divide it (extra_groups_for_head_shards, to tp groups); heads that tp does not
// divide are refused by name.
func mamba2StateBytes(n model.Node, tp int, mambaSsmDtype *string) (int64, error) {
	if n.NumHeads <= 0 || n.IntermediateSize%n.NumHeads != 0 || n.NumHeads%tp != 0 || n.NumGroups <= 0 {
		return 0, &NotLowered{Name: fmt.Sprintf("a Mamba2 state of %d heads and %d groups at tensor parallel width %d", n.NumHeads, n.NumGroups, tp), Issue: issueHybrid}
	}
	headDim := n.IntermediateSize / n.NumHeads
	groups := n.NumGroups
	if groups%tp != 0 {
		// extra_groups_for_head_shards (configs/mamba_utils.py:29-38): the groups are replicated up to tp.
		groups += tp - groups
	}
	convDim := n.IntermediateSize + 2*groups*n.StateSize
	if convDim%tp != 0 {
		return 0, &NotLowered{Name: fmt.Sprintf("a Mamba2 convolution of %d channels at tensor parallel width %d", convDim, tp), Issue: issueHybrid}
	}
	conv := int64(convDim/tp) * int64(n.ConvKernel-1) * 2
	temporal := float64(n.NumHeads/tp*headDim*n.StateSize) * temporalDType(n, mambaSsmDtype).Bytes()
	return conv + int64(temporal), nil
}
