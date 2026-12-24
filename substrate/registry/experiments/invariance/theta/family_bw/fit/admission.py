"""t_admit of a B200 vLLM server: the median, over gpt-oss-120b InferenceX records with 1,024-token prompts at concurrency 8 or less, of
measured median TTFT less the layered core's with no admission delay. B300's is that times the ratio of the two server types' eager kernel
issue cost on SGLang (cost-model-host-overheads.yaml, host_issue_eager_per_kernel), so no B300 vLLM record is used."""
import statistics

RESIDUAL_MS = {
    "ixb200-vllm-gpt-oss-120b-v0.22.0-tp1-1024x1024-c4": 8.0,
    "ixb200-vllm-gpt-oss-120b-v0.22.0-tp1-1024x1024-c8": 8.2,
    "ixb200-vllm-gpt-oss-120b-v0.22.0-tp2-1024x1024-c4": 8.1,
    "ixb200-vllm-gpt-oss-120b-v0.22.0-tp2-1024x1024-c8": 8.9,
    "ixb200-vllm-gpt-oss-120b-v0.22.0-tp4-1024x1024-c4": 9.4,
    "ixb200-vllm-gpt-oss-120b-v0.22.0-tp4-1024x1024-c8": 10.6,
    "ixb200-vllm-gpt-oss-120b-v0.22.0-tp8-1024x1024-c4": 9.3,
    "ixb200-vllm-gpt-oss-120b-v0.22.0-tp8-1024x1024-c8": 8.6,
}
H200_RESIDUAL_MS = {
    "ix-gpt-oss-120b-v0.20.2-tp1-1024x1024-c4": 8.0,
    "ix-gpt-oss-120b-v0.20.2-tp2-1024x1024-c4": 9.4,
    "ix-gpt-oss-120b-v0.20.2-tp2-1024x1024-c8": 7.0,
    "ix-gpt-oss-120b-v0.20.2-tp8-1024x1024-c8": 8.8,
    "ix-gpt-oss-120b-v0.21.0-tp1-1024x1024-c4": 1.6,
    "ix-gpt-oss-120b-v0.21.0-tp2-1024x1024-c4": 11.1,
    "ix-gpt-oss-120b-v0.21.0-tp2-1024x1024-c8": 6.5,
    "ix-gpt-oss-120b-v0.21.0-tp4-1024x1024-c4": 9.7,
    "ix-gpt-oss-120b-v0.21.0-tp4-1024x1024-c8": 192.9,
    "ix-gpt-oss-120b-v0.21.0-tp8-1024x1024-c4": 8.0,
    "ix-gpt-oss-120b-v0.21.0-tp8-1024x1024-c8": 8.8,
    "ix-gpt-oss-120b-v0.22.0-tp1-1024x1024-c4": 5.9,
    "ix-gpt-oss-120b-v0.22.0-tp4-1024x1024-c4": 9.7,
    "ix-gpt-oss-120b-v0.22.0-tp8-1024x1024-c4": 12.1,
}
B300_OVER_B200 = 35.7 / 102.0

b200 = statistics.median(RESIDUAL_MS.values())
print(f"b200 {b200:.1f} ms (n={len(RESIDUAL_MS)}), b300 {b200 * B300_OVER_B200:.1f} ms")
h200 = statistics.median(H200_RESIDUAL_MS.values())
print(f"h200 {h200:.1f} ms (n={len(H200_RESIDUAL_MS)}), h100 the same")
