package layeredfast

// fixture is a deployment of one catalog model on the layered core, stated where the derived
// scenario (families_test.go) cannot be: a model that needs engine settings the ladder does not
// try (a KV dtype and capture size, a MoE backend, sampling defaults), or a second deployment
// of a model that selects a different kernel (deepseek-v4-pro-auto).
type fixture struct{ name, arch, doc string }

const coeffs = "coefficients: [cost-model-primitives, cost-model-collectives, cost-model-host-overheads, cost-model-attention, cost-model-recurrent, cost-model-memory]\n"

var fixtures = []fixture{
	{"gpt-oss-120b", "GptOssForCausalLM", `kind: Scenario
name: f
model: gpt-oss-120b
engine: {kind: vllm}
cluster: {hardware: h200, nodes: 1, gpus_per_node: 8}
` + coeffs + `---
kind: Deployment
name: f
pricing: {core: layered}
pools:
  - role: colocated
    nodes: 1
    parallel: {tp: 2, pp: 1, dp: 1}
    engine: {max_num_seqs: 1024, max_num_batched_tokens: 8192, max_cudagraph_capture_size: 1024, enable_prefix_caching: false, max_model_len: 131072}
`},
	{"minimax-m2.5", "MiniMaxM2ForCausalLM", `kind: Scenario
name: f
model: minimax-m2.5
engine: {kind: vllm}
cluster: {hardware: h200, nodes: 1, gpus_per_node: 8}
` + coeffs + `---
kind: Deployment
name: f
pricing: {core: layered}
pools:
  - role: colocated
    nodes: 1
    parallel: {tp: 4, pp: 1, dp: 1}
    engine: {max_num_seqs: 1024, max_num_batched_tokens: 8192, max_cudagraph_capture_size: 512, enable_prefix_caching: false, max_model_len: 131072, moe_backend: triton, block_size: 64,
      override_generation_config: {temperature: 0.7, top_k: 40, top_p: 0.95}}
`},
	{"deepseek-v4-pro", "DeepseekV4ForCausalLM", `kind: Scenario
name: f
model: deepseek-v4-pro
engine: {kind: vllm}
cluster: {hardware: h200, nodes: 1, gpus_per_node: 8}
` + coeffs + `---
kind: Deployment
name: f
pricing: {core: layered}
pools:
  - role: colocated
    nodes: 1
    parallel: {tp: 8, pp: 1, dp: 1}
    engine: {max_num_seqs: 1024, max_num_batched_tokens: 8192, enable_prefix_caching: false, max_model_len: 131072, kv_cache_dtype: fp8,
      compilation_config: {cudagraph_mode: FULL_DECODE_ONLY}, moe_backend: marlin}
`},
	// DeepSeek-V4 with moe_backend unset: auto selects Humming on sm90 (block-FP8 activations over MXFP4).
	{"deepseek-v4-pro-auto", "DeepseekV4ForCausalLM", `kind: Scenario
name: f
model: deepseek-v4-pro
engine: {kind: vllm}
cluster: {hardware: h200, nodes: 1, gpus_per_node: 8}
` + coeffs + `---
kind: Deployment
name: f
pricing: {core: layered}
pools:
  - role: colocated
    nodes: 1
    parallel: {tp: 8, pp: 1, dp: 1}
    engine: {max_num_seqs: 1024, max_num_batched_tokens: 8192, enable_prefix_caching: false, max_model_len: 131072, kv_cache_dtype: fp8,
      compilation_config: {cudagraph_mode: FULL_DECODE_ONLY}}
`},
	{"kimi-k2.5", "KimiK25ForConditionalGeneration", `kind: Scenario
name: f
model: kimi-k2.5
engine: {kind: vllm}
cluster: {hardware: h200, nodes: 1, gpus_per_node: 8}
` + coeffs + `---
kind: Deployment
name: f
pricing: {core: layered}
pools:
  - role: colocated
    nodes: 1
    parallel: {tp: 8, pp: 1, dp: 1}
    engine: {max_num_seqs: 1024, max_num_batched_tokens: 8192, max_cudagraph_capture_size: 512, enable_prefix_caching: false, block_size: 64, max_model_len: 131072}
`},
	{"gemma-4-31b", "Gemma4ForConditionalGeneration", `kind: Scenario
name: f
model: gemma-4-31b-it-fp8-dynamic
engine: {kind: vllm}
cluster: {hardware: h200, nodes: 1, gpus_per_node: 8}
` + coeffs + `---
kind: Deployment
name: f
pricing: {core: layered}
pools:
  - role: colocated
    nodes: 1
    parallel: {tp: 1, pp: 1, dp: 1}
    engine: {max_num_seqs: 1024, max_num_batched_tokens: 8192, max_cudagraph_capture_size: 512, enable_prefix_caching: false, max_model_len: 131072, block_size: 64, kv_cache_dtype: fp8,
      override_generation_config: {temperature: 1.0, top_k: 64, top_p: 0.95}}
`},
	{"qwen3.5-397b-fp8", "Qwen3_5MoeForConditionalGeneration", `kind: Scenario
name: f
model: qwen3.5-397b-a17b-fp8
engine: {kind: vllm}
cluster: {hardware: h200, nodes: 1, gpus_per_node: 8}
` + coeffs + `---
kind: Deployment
name: f
pricing: {core: layered}
pools:
  - role: colocated
    nodes: 1
    parallel: {tp: 8, pp: 1, dp: 1}
    engine: {max_num_seqs: 1024, max_num_batched_tokens: 8192, max_cudagraph_capture_size: 512, enable_prefix_caching: false, max_model_len: 131072}
`},
	{"qwen3.8-27b", "Qwen3_5ForConditionalGeneration", `kind: Scenario
name: f
model: qwen3.8-27b
engine: {kind: vllm}
cluster: {hardware: h200, nodes: 1, gpus_per_node: 8}
` + coeffs + `---
kind: Deployment
name: f
pricing: {core: layered}
pools:
  - role: colocated
    nodes: 1
    parallel: {tp: 1, pp: 1, dp: 1}
    engine: {max_num_seqs: 1024, max_num_batched_tokens: 8192, max_cudagraph_capture_size: 512, enable_prefix_caching: false, max_model_len: 131072}
`},
	// Expert parallelism, inside a tensor-parallel group and across data-parallel ranks, and an older release's layer.
	{"deepseek-v4-pro-ep", "DeepseekV4ForCausalLM", blackwellDoc("deepseek-v4-pro", 8, 1, true, "")},
	{"deepseek-v4-pro-dp8", "DeepseekV4ForCausalLM", blackwellDoc("deepseek-v4-pro", 1, 8, true, ", moe_backend: deep_gemm_mega_moe")},
	{"deepseek-v4-pro-v0.20", "DeepseekV4ForCausalLM", blackwellDoc("deepseek-v4-pro", 8, 1, false, ", vllm_build: deepseek-v4-v0.20")},
	{"minimax-m2.5-nvfp4-dp2", "MiniMaxM2ForCausalLM", blackwellDoc("minimax-m2.5-nvfp4", 1, 2, true, "")},
}
