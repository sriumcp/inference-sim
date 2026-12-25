// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: Copyright 2023-2024 SGLang Team
// Derived from python/sglang/srt/arg_groups/layernorm_sp_hook.py at SGLang v1.0.0+c4af57ff93f3 (c4af57ff93f301846fa1da4c31f8523c08c7510d).

package config

import (
	"fmt"
	"slices"
)

// megaMoETokensPerRank is SGLANG_OPT_DEEPGEMM_MEGA_MOE_NUM_MAX_TOKENS_PER_RANK's default (environ.py:1705).
const megaMoETokensPerRank = 8192

// handleLayernormSp is handle_layernorm_sp (layernorm_sp_hook.py:15-124) for Muse Spark, the one architecture
// checkAccepted lets state the flag: what its tensor parallelism, weights and runner must be, and the prefill graphs that
// remain. With MegaMoE a breakable prefill graph stays where its largest capture covers a chunk; any other is dropped.
func (r *resolver) handleLayernormSp() {
	const site = "layernorm_sp_hook.py:handle_layernorm_sp"
	mega := r.cfg.EnableMegamoeForLayernormSp != nil && *r.cfg.EnableMegamoeForLayernormSp
	fail := func(format string, args ...any) { r.raise(site, fmt.Sprintf(format, args...)) }
	if !r.cfg.EnableLayernormSp {
		if mega {
			fail("--enable-megamoe-for-layernorm-sp requires --enable-layernorm-sp.")
		}
		return
	}
	quant := ""
	if r.cfg.Quantization != nil {
		quant = *r.cfg.Quantization
	}
	tp, ep, a2a := r.cfg.TpSize, r.cfg.EpSize, r.cfg.MoeA2aBackend
	switch {
	case tp != ep || tp != 4 && tp != 8:
		fail("Muse Spark --enable-layernorm-sp requires TP4/EP4 or TP8/EP8; got TP%d/EP%d.", tp, ep)
	case quant != "modelopt_fp4" && !(quant == "" && mega):
		fail("Muse Spark --enable-layernorm-sp requires serialized NVFP4 weights with --quantization modelopt_fp4, or BF16 weights with --enable-megamoe-for-layernorm-sp.")
	case mega && a2a != "none" && a2a != "flashinfer_nvlink_one_sided":
		fail("Muse MegaMoE prefill requires --moe-a2a-backend none or flashinfer_nvlink_one_sided; MegaMoE performs its own dispatch/combine and decode uses all-reduce.")
	case !mega && a2a != "flashinfer_nvlink_one_sided":
		fail("Muse Spark --enable-layernorm-sp requires --moe-a2a-backend flashinfer_nvlink_one_sided.")
	case r.cfg.MoeRunnerBackend != "flashinfer_trtllm":
		fail("Muse Spark --enable-layernorm-sp requires --moe-runner-backend flashinfer_trtllm.")
	case r.cfg.AttnDpSize > 1:
		fail("--enable-layernorm-sp is not compatible with attention DP: SP shards the sequence across the full TP group, which under DP attention spans data-parallel groups holding different sequences.")
	case r.cfg.SpeculativeAlgorithm != nil && *r.cfg.SpeculativeAlgorithm != "DFLASH":
		fail("--enable-layernorm-sp supports speculative decoding only with Muse Spark DFLASH and Kimi-K3 DFLASH / DSPARK: other models/algorithms do not gather the sequence-sharded auxiliary hidden states.")
	case r.cfg.PpSize > 1:
		fail("--enable-layernorm-sp is not compatible with pipeline parallelism: only the first rank's stack starts the sequence-sharded region, so the next rank would receive a stream it does not expect.")
	}
	if !mega {
		return
	}
	if r.cfg.EnableMixedChunk {
		fail("--enable-megamoe-for-layernorm-sp is incompatible with --enable-mixed-chunk: mixed batches bypass SP prefill.")
	}
	chunk := 0
	if r.cfg.ChunkedPrefillSize != nil {
		chunk = *r.cfg.ChunkedPrefillSize
	}
	budget := chunk
	if budget <= 0 {
		budget = r.cfg.MaxPrefillTokens
	}
	if share := (budget + tp - 1) / tp; budget <= 0 || share > megaMoETokensPerRank {
		fail("Muse MegaMoE needs %d tokens per rank, exceeding capacity %d; increase SGLANG_OPT_DEEPGEMM_MEGA_MOE_NUM_MAX_TOKENS_PER_RANK or reduce --chunked-prefill-size.", share, megaMoETokensPerRank)
	}
	pre := r.cfg.CudaGraphConfig.Prefill
	if pre.Backend == backendBreakable {
		if chunk <= 0 {
			fail("Muse MegaMoE breakable prefill requires a positive --chunked-prefill-size to bound SP workspace growth.")
		}
		if len(pre.Bs) == 0 || slices.Max(pre.Bs) < chunk {
			fail("Muse MegaMoE breakable prefill requires the largest prefill capture bucket to cover --chunked-prefill-size; a larger eager prefill could replace captured SP workspaces.")
		}
	} else if pre.Backend != backendDisabled {
		r.declare("handle_layernorm_sp", "cuda_graph_config",
			r.cfg.CudaGraphConfig.withPhase("prefill", func(p *PhaseConfig) { p.Backend = backendDisabled }))
	}
}
