// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: Copyright 2023-2024 SGLang Team
// Derived from python/sglang/srt/arg_groups/validation_hook.py at SGLang v1.0.0+c4af57ff93f3 (c4af57ff93f301846fa1da4c31f8523c08c7510d).
// Derived from python/sglang/srt/arg_groups/overrides.py at SGLang v1.0.0+c4af57ff93f3 (c4af57ff93f301846fa1da4c31f8523c08c7510d).
// Derived from python/sglang/srt/layers/attention/attention_registry.py at SGLang v1.0.0+c4af57ff93f3 (c4af57ff93f301846fa1da4c31f8523c08c7510d).
// Derived from python/sglang/srt/model_executor/model_runner_components/attention_backend_setup.py at SGLang v1.0.0+c4af57ff93f3 (c4af57ff93f301846fa1da4c31f8523c08c7510d).

package config

import (
	"fmt"
	"strings"
)

// CheckServerArgs is the part of check_server_args (validation_hook.py:172+) that reads the
// scheduler's priority settings. SGLang runs it after resolution (engine.py:1165, server_args.py:508),
// not inside resolve_once, so Resolve does not call it; the engine does, on the resolved arguments.
// The other checks of that function are not yet ported (inference-sim/inference-sim#2344).
func CheckServerArgs(a *ServerArgs) error {
	const site = "sglang/srt/arg_groups/validation_hook.py:check_server_args"
	if a.EnablePriorityScheduling {
		if a.SchedulePolicy != "fcfs" && a.SchedulePolicy != "lof" {
			return &UpstreamRefusal{Site: site, Message: "To use priority scheduling, schedule_policy must be 'fcfs' or 'lof'. '" +
				a.SchedulePolicy + "' is not supported."}
		}
	}
	if a.RetractionPolicy == "priority" && !a.EnablePriorityScheduling {
		return &UpstreamRefusal{Site: site, Message: "--retraction-policy priority requires --enable-priority-scheduling"}
	}
	// :298-301.
	if a.PpMaxMicroBatchSize != nil && *a.PpMaxMicroBatchSize < 1 {
		return &UpstreamRefusal{Site: site, Message: fmt.Sprintf("pp_max_micro_batch_size must be a positive integer or None (for auto-compute). Got: %d", *a.PpMaxMicroBatchSize)}
	}
	if a.PpSize > 1 {
		return checkPipelineParallelCompat(a)
	}
	return nil
}

// checkPipelineParallelCompat is check_pipeline_parallel_compat (validation_hook.py:221-285@c4af57ff), which
// check_server_args runs when pp_size is above 1 (:335-336), with SGLANG_ENABLE_PP_SPEC unset (a scenario
// states no environment for it). Each rule is an assert.
func checkPipelineParallelCompat(a *ServerArgs) error {
	const site = "sglang/srt/arg_groups/validation_hook.py:check_pipeline_parallel_compat"
	fail := func(msg string) error { return &UpstreamRefusal{Site: site, Message: msg} }
	if !a.DisableOverlapSchedule {
		return fail("Pipeline parallelism is not compatible with overlap schedule")
	}
	if alg := a.SpeculativeAlgorithm; alg != nil {
		switch u := strings.ToUpper(*alg); {
		case u == "DSPARK" || u == "DFLASH":
			if a.DisaggregationMode != "prefill" {
				return fail(fmt.Sprintf("Pipeline parallel %s requires disaggregation-mode=prefill", *alg))
			}
		case u != "EAGLE" || a.EnableMultiLayerEagle:
			return fail("Pipeline parallelism currently only supports EAGLE (non-multi-layer) speculative decoding")
		case a.DisaggregationMode != "prefill":
			return fail("PP + speculative decoding (MTP) is only supported on prefill nodes (disaggregation-mode=prefill)")
		}
	}
	if a.SchedulerRecvInterval > 1 {
		return fail("--scheduler-recv-interval > 1 is not supported with pipeline parallelism; use --scheduler-recv-interval 1")
	}
	if a.MinFreeSlotsDelay != nil {
		return fail("--min-free-slots-delay is not supported with pipeline parallelism: allocatable slots per microbatch are bounded by pp-max-micro-batch-size, so the threshold may never be reached")
	}
	return nil
}

// pipelineParallelOverlapDisable is _pipeline_parallel_overlap_disable (overrides.py:1936-1940@c4af57ff),
// the post-process pass the pipeline runs before handle_speculative_decoding (pipeline.py:335): pipeline
// parallelism turns the overlap schedule off.
func (r *resolver) pipelineParallelOverlapDisable() {
	if r.cfg.PpSize > 1 {
		r.declare("_pipeline_parallel_overlap_disable", "disable_overlap_schedule", true)
	}
}

// CheckAttentionBackendBuild is the part of ModelRunner's attention-backend build that refuses a
// backend server-args resolution accepted: _build_resolved_backend
// (model_runner_components/attention_backend_setup.py:188-252@c4af57ff) builds the decode backend,
// then the prefill one when they differ, each by ATTENTION_BACKENDS[name](runner) (:278-284), and an
// SSM model builds none (:92-102). The builders' checks on a CUDA device (attention_registry.py@c4af57ff;
// inference-sim/inference-sim#3168):
//   - fa3 asserts (major == 8 and not use_mla_backend) or major == 9 (:292-301);
//   - trtllm_mla raises ValueError on a model that is not MLA (:114-117);
//   - trtllm_mha raises ValueError on an MLA model (:340-344).
//
// use_mla_backend is attention_arch == MLA (model_runner.py:434). trtllm_mla's refusal of decode
// context parallelism with speculation (:118-127) is not here: dcp_size is not accepted.
func CheckAttentionBackendBuild(prefill, decode string, chip Chip, m ModelFacts) error {
	const site = "sglang/srt/layers/attention/attention_registry.py"
	if m.AttentionArch == "SSM" {
		return nil
	}
	backends := []string{decode}
	if prefill != decode {
		backends = append(backends, prefill)
	}
	for _, b := range backends {
		switch major := chip.Capability[0]; b {
		case "fa3":
			if (major != 8 || m.useMLA()) && major != 9 {
				return &UpstreamRefusal{Site: site + ":create_flashattention_v3_backend",
					Message: "FlashAttention v3 Backend requires SM>=80 and SM<=90. Please use `--attention-backend flashinfer`."}
			}
		case "trtllm_mla":
			if !m.useMLA() {
				return &UpstreamRefusal{Site: site + ":create_trtllm_mla_backend",
					Message: "trtllm_mla backend can only be used with MLA models."}
			}
		case "trtllm_mha":
			if m.useMLA() {
				return &UpstreamRefusal{Site: site + ":create_trtllm_mha_backend",
					Message: "trtllm_mha backend can only be used with non-MLA models."}
			}
		}
	}
	return nil
}
