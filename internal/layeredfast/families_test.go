package layeredfast

// family is one architecture the engine lowers onto the layered core (lowerForward's switch),
// as a deployment that selects the core.
type family struct{ name, arch, doc string }

const coeffs = "coefficients: [cost-model-primitives, cost-model-collectives, cost-model-host-overheads, cost-model-attention, cost-model-recurrent, cost-model-memory]\n"

var families = []family{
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
}
