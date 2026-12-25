// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: Copyright 2023-2024 SGLang Team
// Derived from python/sglang/srt/arg_groups/speculative_hook.py at SGLang v1.0.0+c4af57ff93f3 (c4af57ff93f301846fa1da4c31f8523c08c7510d).
// Derived from python/sglang/srt/arg_groups/overrides.py at SGLang v1.0.0+c4af57ff93f3 (c4af57ff93f301846fa1da4c31f8523c08c7510d).

package config

import (
	"fmt"
	"path"
	"slices"
	"strings"
)

// eagleDraftInTarget are the architectures whose MTP draft layers ship inside the target
// checkpoint, so the draft model path defaults to the target's (speculative_hook.py:1121-1136).
var eagleDraftInTarget = map[string]bool{
	"DeepseekV32ForCausalLM": true, "DeepseekV3ForCausalLM": true, "DeepseekV4ForCausalLM": true,
	"Glm4MoeForCausalLM": true, "Glm4MoeLiteForCausalLM": true, "GlmMoeDsaForCausalLM": true,
	"BailingMoeForCausalLM": true, "BailingMoeV2ForCausalLM": true, "BailingMoeV2_5ForCausalLM": true,
	"MistralLarge3ForCausalLM": true, "PixtralForConditionalGeneration": true, "HYV3ForCausalLM": true,
	"HYV4ForCausalLM": true, "Qwen4ExpForConditionalGeneration": true,
}

// eagleDraftPathless are the architectures whose NextN/MTP draft layer also ships in the target
// checkpoint but is not in the list above, so the draft path stays None and the draft is the target
// checkpoint read in draft mode (spec_aux_hidden_state.py:146-176@297e54fd; Qwen3.5 recipes pass
// no draft path; the oracle's nemotron3super-*-mtp cases resolve none for Nemotron-H).
var eagleDraftPathless = map[string]bool{"Qwen3_5MoeForConditionalGeneration": true, "NemotronHForCausalLM": true, "Glm5NextForConditionalGeneration": true,
	// The oracle's cov-muse-* cases with EAGLE resolve with no draft path.
	"MuseSparkForConditionalGeneration": true}

// eagleSeparateDraft are the architectures whose EAGLE3 draft is a separate checkpoint the user names with
// speculative_draft_model_path, as the oracle's cases gptoss-*-eagle3 state it (the draft's own configuration is
// read from that path; the model facts of the target are unchanged).
var eagleSeparateDraft = map[string]bool{"GptOssForCausalLM": true}

// DraftsBlock says whether an algorithm drafts a block in one pass of a drafter that reads the target's hidden
// states (is_dflash_family, speculative/spec_info.py@c4af57ff), of the algorithms Resolve takes.
func DraftsBlock(algorithm *string) bool {
	return algorithm != nil && (upper(*algorithm) == "DSPARK" || upper(*algorithm) == "DFLASH")
}

// dflashTargets are the target architectures whose DFlash drafter the lowering prices, a separate checkpoint.
var dflashTargets = map[string]bool{"MuseSparkForConditionalGeneration": true}

// dsparkTargets are the target architectures whose DSpark drafter the lowering prices: the one the
// checkpoint carries (DeepSeek-V4 and V4.1) or ships in its dspark/ subfolder (MiniMax-M3.1).
var dsparkTargets = map[string]bool{"DeepseekV4ForCausalLM": true, "MiniMaxM3SparseForConditionalGeneration": true}

// DSparkSubfolder is the folder of a target checkpoint that holds a drafter with its own
// configuration (_DSPARK_DRAFT_SUBFOLDER, speculative_hook.py:613).
const DSparkSubfolder = "dspark"

// handleSpeculativeDecoding is handle_speculative_decoding (speculative_hook.py:121-284) for the
// accepted algorithms, EAGLE and its alias NEXTN, with no separate draft checkpoint.
func (r *resolver) handleSpeculativeDecoding() {
	const src = "handle_speculative_decoding"
	// A stated draft checkpoint with no revision resolves at "main" (speculative_hook.py:131-141).
	if r.cfg.SpeculativeDraftModelPath != nil && r.cfg.SpeculativeDraftModelRevision == nil {
		r.declare(src, "speculative_draft_model_revision", "main")
	}
	// _speculative_moe_runner_default (overrides.py:1631-1656).
	if r.cfg.SpeculativeMoeRunnerBackend == nil {
		d := r.cfg.MoeRunnerBackend
		switch {
		case d == "flashinfer_megamoe":
			d = "flashinfer_trtllm"
		case len(d) >= 5 && d[:5] == "lora_":
			d = "auto"
		}
		r.declare("_speculative_moe_runner_default", "speculative_moe_runner_backend", d)
	}
	if r.cfg.SpeculativeAlgorithm == nil {
		return
	}
	// The algorithm upper-cased, then _resolve_speculative_algorithm_alias
	// (speculative_hook.py:81-118): NEXTN is EAGLE.
	algo := upper(*r.cfg.SpeculativeAlgorithm)
	if algo == "NEXTN" {
		algo = "EAGLE"
	}
	r.declare(src, "speculative_algorithm", algo)
	switch algo {
	case "DSPARK":
		r.handleDSpark()
		return
	case "DFLASH":
		r.handleDFlash()
		return
	}
	r.handleEagleFamily()
}

// handleDFlash is _handle_dflash (speculative_hook.py:298-450@c4af57ff) on CUDA without attention data parallelism,
// for a pool that states its drafter and its verify width, which the drafter's checkpoint states otherwise.
func (r *resolver) handleDFlash() {
	const src, site = "_handle_dflash", "speculative_hook.py:_handle_dflash"
	if r.cfg.PpSize != 1 && r.cfg.DisaggregationMode != "prefill" {
		r.raise(site, "DFLASH pipeline parallelism requires PD prefill; decode and non-disaggregated serving require pp_size == 1.")
	}
	if r.cfg.SpeculativeDraftModelPath == nil {
		r.raise(site, "DFLASH speculative decoding requires setting --speculative-draft-model-path.")
	}
	switch n := r.cfg.SpeculativeNumSteps; {
	case n == nil:
		r.declare(src, "speculative_num_steps", 1)
	case *n != 1:
		r.raise(site, fmt.Sprintf("DFLASH only supports --speculative-num-steps 1, got %d.", *n))
	}
	if k := r.cfg.SpeculativeEagleTopk; k == nil || *k != 1 {
		r.declare(src, "speculative_eagle_topk", 1)
	}
	if b := r.cfg.SpeculativeDflashBlockSize; b != nil {
		if *b <= 0 {
			r.raise(site, fmt.Sprintf("DFLASH requires --speculative-dflash-block-size to be positive, got %d.", *b))
		}
		if n := r.cfg.SpeculativeNumDraftTokens; n != nil && *n != *b {
			r.raise(site, fmt.Sprintf("Both --speculative-num-draft-tokens and --speculative-dflash-block-size are set but they differ. For DFLASH they must match. speculative_num_draft_tokens=%d, speculative_dflash_block_size=%d.", *n, *b))
		}
		r.declare(src, "speculative_num_draft_tokens", *b)
	}
	if r.cfg.MaxRunningRequests == nil {
		r.declare(src, "max_running_requests", 48)
	}
}

// handleDSpark is _handle_dspark (speculative_hook.py:680-898) on CUDA, with SGLANG_RAGGED_VERIFY_MODE at its
// default, static, and speculative_dspark_lm_head_dtype and speculative_moe_a2a_backend unset (not accepted).
// A drafter resolves to the target's own checkpoint where it is bundled there, else to the checkpoint's
// dspark/ subfolder: whether that folder exists is the catalog's to say (lower.DrafterOf names its entry).
func (r *resolver) handleDSpark() {
	const src, site = "_handle_dspark", "speculative_hook.py:_handle_dspark"
	if r.cfg.AttnDpSize > 1 {
		if !r.cfg.EnableDpLmHead {
			r.raise(site, "DSpark with dp attention requires --enable-dp-lm-head.")
		}
		allowed := []string{"none", "megamoe", "mori"} // DSPARK_DP_A2A_BACKENDS_DEFAULT (model_override_base.py:63)
		if !slices.Contains(allowed, r.cfg.MoeA2aBackend) {
			r.raise(site, fmt.Sprintf("DSpark with dp attention supports moe_a2a_backend '%s' for this model, got '%s'.",
				strings.Join(allowed, "', '"), r.cfg.MoeA2aBackend))
		}
	}
	if r.cfg.PpSize != 1 && r.cfg.DisaggregationMode != "prefill" {
		r.raise(site, "DSpark pipeline parallelism requires PD prefill; decode and non-disaggregated serving require pp_size == 1.")
	}
	if r.cfg.SpeculativeDraftModelPath == nil {
		if r.model.BundlesDSpark {
			r.declare(src, "speculative_draft_model_path", r.cfg.ModelPath)
			r.declare(src, "speculative_draft_model_revision", clonePtr(r.cfg.Revision))
		} else {
			r.declare(src, "speculative_draft_model_path", path.Join(r.cfg.ModelPath, DSparkSubfolder))
		}
	}
	switch n := r.cfg.SpeculativeNumSteps; {
	case n == nil:
		r.declare(src, "speculative_num_steps", 1)
	case *n != 1:
		r.raise(site, fmt.Sprintf("DSpark only supports --speculative-num-steps 1, got %d.", *n))
	}
	if k := r.cfg.SpeculativeEagleTopk; k == nil || *k != 1 {
		r.declare(src, "speculative_eagle_topk", 1)
	}
	gamma := r.cfg.SpeculativeDsparkBlockSize
	switch {
	case gamma != nil && *gamma <= 0:
		r.raise(site, fmt.Sprintf("DSpark requires --speculative-dspark-block-size to be positive, got %d.", *gamma))
	case gamma == nil:
		// The drafter checkpoint's own block size (read_draft_checkpoint_config).
		gamma = r.model.DSparkGamma
	}
	if gamma != nil {
		window := *gamma + 1
		if n := r.cfg.SpeculativeNumDraftTokens; n != nil && *n != window {
			r.raise(site, fmt.Sprintf("DSpark speculative_num_draft_tokens must equal gamma + 1 (= %d for gamma=%d), but got speculative_num_draft_tokens=%d.",
				window, *gamma, *n))
		}
		r.declare(src, "speculative_num_draft_tokens", window)
	}
	if n := r.cfg.SpeculativeNumDraftTokens; n != nil && *n < 2 {
		r.raise(site, fmt.Sprintf("DSpark speculative_num_draft_tokens must be >= 2 (= gamma + 1), got %d.", *n))
	}
	if r.cfg.MaxRunningRequests == nil {
		r.declare(src, "max_running_requests", 48)
	}
}

// handleEagleFamily is _handle_eagle_family (speculative_hook.py:1072-1282), which the EAGLE
// algorithm's registry entry runs (handle_server_args).
func (r *resolver) handleEagleFamily() {
	const src = "_handle_eagle_family"
	if r.cfg.MaxRunningRequests == nil {
		r.declare(src, "max_running_requests", 48)
	}
	if eagleDraftInTarget[r.model.Architecture] && r.cfg.SpeculativeDraftModelPath == nil {
		r.declare(src, "speculative_draft_model_path", r.cfg.ModelPath,
			"speculative_draft_model_revision", clonePtr(r.cfg.Revision))
	}
	topk, steps, draft := *r.cfg.SpeculativeEagleTopk, *r.cfg.SpeculativeNumSteps, *r.cfg.SpeculativeNumDraftTokens
	if p, d := r.attentionBackends(); (is(p, "trtllm_mha") || is(d, "trtllm_mha")) && topk > 1 {
		r.raise("speculative_hook.py:_handle_eagle_family", "trtllm_mha backend only supports topk = 1 for speculative decoding.")
	}
	if topk == 1 && draft != steps+1 {
		r.declare(src, "speculative_num_draft_tokens", steps+1)
	}
	if topk > 1 && *r.cfg.PageSize > 1 {
		a := ""
		if r.cfg.AttentionBackend != nil {
			a = *r.cfg.AttentionBackend
		}
		if a != "flashinfer" && a != "fa3" && a != "triton" {
			r.raise("speculative_hook.py:_handle_eagle_family",
				"speculative_eagle_topk > 1 with page_size > 1 is only supported on ('flashinfer', 'fa3', 'triton'); got attention_backend='"+a+"'. Use page_size == 1 or one of those backends.")
		}
	}
}
