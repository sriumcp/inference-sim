"""Recipe: vLLM v0.21.0 (vllm-project/vllm@ad7125a431e176d4161099480a66f0169609a690), H200 (sm90), `vllm serve`, mp executor, DP 1.

The pin recipe (vllm-0.35.0.py, vllm@3b3ffc977c2a) loaded as BASE plus the cited diff of what differs at this tag
(shared overrides in _vdiff.py; derived with `git diff v0.21.0 3b3ffc977c2a -- <paths each op dispatches through>`).

Overrides vs the pin (cited in _vdiff.py, line numbers _vdiff.FACTS["0.21.0"]):
  runner MRV1 (T:vllm/envs.py:1711-1713); capture rule (T:vllm/config/vllm.py:1476-1645; cudagraph_dispatcher.py:165-217);
  gpt-oss capture override only without user size (T:vllm/model_executor/models/config.py:159-171); block 16;
  gpt-oss Marlin MXFP4 MoE via VLLM_MXFP4_USE_MARLIN (T:.../oracle/mxfp4.py:421-429,569-574);
  sampler MRV1 with FlashInfer sampler default on (T:vllm/envs.py:726-730; topk_topp_sampler.py:132-162,409-459);
  prepare_inputs MRV1 (T:vllm/v1/worker/gpu_model_runner.py:1641-1771,1815-2045);
  MiniMax-M2.5: fp32 router (T:minimax_m2.py:116-140), qk-norm unfused unless pass_config.fuse_minimax_qk_norm
    (T:vllm/compilation/passes/fusion/minimax_qk_norm_fusion.py:49,236-322), fp8 linear CUTLASS when VLLM_USE_DEEP_GEMM=0
    and VLLM_BLOCKSCALE_FP8_GEMM_FLASHINFER=0 (T:vllm/model_executor/kernels/linear/__init__.py:189-198;
    scaled_mm/cutlass.py:215-299), moe_backend honoured (T:.../oracle/fp8.py:61-100), attention_backend FLASHINFER
    (priced with FA3, guessed), fp32 router TF32 with VLLM_FLOAT32_MATMUL_PRECISION=high (T:vllm/envs.py:520);
  Kimi-K2.5: Marlin WNA16 MoE.
"""
from __future__ import annotations

import importlib.util as _iu
import os as _os
import sys as _sys

_here = _os.path.dirname(_os.path.abspath(__file__))
_spec = _iu.spec_from_file_location("recipe_vdiff_0_21_0", _os.path.join(_here, "_vdiff.py"))
_vd = _iu.module_from_spec(_spec)
_sys.modules[_spec.name] = _vd
_spec.loader.exec_module(_vd)

BASE = None
_vd.build(globals(), "0.21.0")
COMMIT = "ad7125a431e176d4161099480a66f0169609a690"
SELFTEST_MODELS = {
    "gpt-oss-120b": {"tp": 8, "max_num_seqs": 8, "max_num_batched_tokens": 8192, "max_cudagraph_capture_size": 2048,
                     "enable_prefix_caching": False, "max_model_len": 2068, "env": {"VLLM_MXFP4_USE_MARLIN": "1"}},
    "minimax-m2.5": {"tp": 4, "attention_backend": "FLASHINFER", "moe_backend": "triton", "cudagraph_mode": "PIECEWISE",
                     "kv_cache_dtype": "fp8", "max_num_seqs": 512, "max_num_batched_tokens": 32768, "max_model_len": 9472,
                     "enable_prefix_caching": False, "pass_config": {"fuse_minimax_qk_norm": True},
                     "env": {"VLLM_USE_DEEP_GEMM": "0", "VLLM_BLOCKSCALE_FP8_GEMM_FLASHINFER": "0",
                             "VLLM_FLOAT32_MATMUL_PRECISION": "high"}},
    "kimi-k2.5": {"tp": 8, "max_num_seqs": 32, "enable_prefix_caching": False, "max_model_len": 9472},
    "deepseek-v4-pro": {"tp": 8, "max_num_seqs": 512, "max_num_batched_tokens": 512, "kv_cache_dtype": "fp8",
                        "block_size": 256, "cudagraph_mode": "FULL_DECODE_ONLY", "max_model_len": 9472,
                        "enable_prefix_caching": False, "quantization": "deepseek_v4_fp8"},
}

__all__ = ["ENGINE", "VERSION", "COMMIT", "resolve", "geometry", "ops", "host_terms", "compose", "SELFTEST_MODELS"]
