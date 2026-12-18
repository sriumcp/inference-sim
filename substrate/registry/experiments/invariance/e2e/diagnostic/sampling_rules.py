import json, sys, hashlib
D = sys.argv[1]
# cell model key -> (HF repo, HF main revision fetched 2026-12-18, generation_config.json lastCommit date)
CI = {
 "gemma-4-31b-it-fp8-dynamic": "RedHatAI/gemma-4-31B-it-FP8-dynamic", "glm-5.1-fp8": "zai-org/GLM-5.1-FP8",
 "gpt-oss-120b": "openai/gpt-oss-120b", "kimi-k2.5": "moonshotai/Kimi-K2.5",
 "nemotron-3-super-120b-a12b-fp8": "nvidia/NVIDIA-Nemotron-3-Super-120B-A12B-FP8",
 "qwen3.5-397b-a17b-fp8": "Qwen/Qwen3.5-397B-A17B-FP8", "qwen3.8-flash-next-fp8": "Qwen/Qwen3.8-Flash-Next-FP8",
 "minimax-m2.5": "MiniMaxAI/MiniMax-M2.5", "minimax-m3": "MiniMaxAI/MiniMax-M3",
 "deepseek-v4-pro": "deepseek-ai/DeepSeek-V4-Pro", "glm-5.3": "zai-org/GLM-5.3"}
DEF = {"temperature": 1.0, "top_k": 0, "top_p": 1.0}   # completion/protocol.py:320-328 (no generation_config value)
L = []
for m, repo in CI.items():
    n = repo.replace("/", "_")
    b = open(f"{D}/gen_{n}.json", "rb").read(); g = json.loads(b)
    rev = json.load(open(f"{D}/rev_{n}.json"))["sha"]
    lc = json.load(open(f"{D}/pi_{n}.json"))[0]["lastCommit"]
    s = {k: (g[k] if k in g else DEF[k]) for k in ("temperature", "top_k", "top_p")}
    src = ", ".join(f"{k} {g[k]}" for k in ("temperature", "top_k", "top_p") if k in g) or "no sampling field"
    L.append(f"""  - model: {m}
    id_regex: '^ci-'
    settings: {{sampling: {{temperature: {s['temperature']}, top_k: {s['top_k']}, top_p: {s['top_p']}}}}}
    derivation: >-
      vllm bench serve (perf-eval run_vllm_bench.sh, backend openai, no sampling flag or extra_body in
      the H200 workload) sends no sampling field, so the server's generation_config 'auto' default
      applies: {repo} generation_config.json has {src}; absent fields take the completion API's
      neutral default (temperature 1.0, top_k 0 = off, top_p 1.0). The file is unchanged since
      {lc['date'][:10]}, before every CI row date (2026-12), so the fetched revision is the one that ran.
    citations:
      - "https://huggingface.co/{repo}/resolve/{rev}/generation_config.json sha256 {hashlib.sha256(b).hexdigest()}"
      - vllm-project/vllm@2ef14f90f01f:vllm/benchmarks/serve.py:2313-2341 (same lines at 899943466f2d, c0e35334b8c4, f07ca06331e1, f8d351340508)
      - vllm-project/vllm@2ef14f90f01f:vllm/config/model.py:373,2130-2175 (generation_config auto; get_diff_sampling_param)
      - vllm-project/vllm@2ef14f90f01f:vllm/entrypoints/openai/completion/protocol.py:320-328,340
      - vllm-project/perf-eval@a685abb587da:lib/run_vllm_bench.sh:151-216""")
print("\n".join(L))
