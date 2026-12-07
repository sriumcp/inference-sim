// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: Copyright 2023-2024 SGLang Team
// Derived from python/sglang/srt/hf_transformers/common.py (CONTEXT_LENGTH_KEYS, get_context_length,
// :679-716) and python/sglang/srt/configs/model_config.py (_derive_context_length, :1477-1521) at
// SGLang v1.0.0+c4af57ff93f3 (c4af57ff93f301846fa1da4c31f8523c08c7510d).

package lower

import "github.com/inference-sim/inference-sim/substrate/contracts/spec/model"

// contextLengthKeys is CONTEXT_LENGTH_KEYS in SGLang's order of preference (common.py:679-691).
var contextLengthKeys = []string{"max_sequence_length", "seq_length", "max_seq_len", "model_max_length",
	"max_position_embeddings"}

// DerivedContextLength is get_context_length(hf_text_config) (common.py:693-716@c4af57ff), read from
// the graph's position facts. A non-empty RoPE scaling block multiplies the first stated length key
// by its factor (1 when unstated), unless the block states original_max_position_embeddings or
// rope_type llama3, in which case the factor is 1. With no length key stated it is 2048. ok is
// false for a graph that carries no position facts; the caller then falls back on the graph's
// context window, which predates them.
//
// The graph records the block under rope_parameters where the configuration uses that spelling.
// SGLang reads the attribute rope_scaling, which the image's transformers serves from either
// spelling. That is read here as the same block, an assumption the Positions key names.
func DerivedContextLength(g *model.Graph) (n int, ok bool) {
	p := g.Global.Positions
	if p == nil {
		return 0, false
	}
	factor := 1.0
	if r := p.RopeScaling; r != nil {
		if r.Factor != nil {
			factor = *r.Factor
		}
		if r.OriginalMaxPositionEmbeddings != nil || r.RopeType == "llama3" {
			factor = 1
		}
	}
	for _, k := range contextLengthKeys {
		if v, stated := p.LengthKeys[k]; stated {
			return int(factor * float64(v)), true
		}
	}
	return 2048, true
}
