"""Recipe: vLLM v0.22.0 (vllm-project/vllm@0b3ba88f165976e77ca5e6a7a3f5bba4562b80af), H200 (sm90), `vllm serve`, mp executor, DP 1.

The pin recipe (vllm-0.35.0.py, vllm@3b3ffc977c2a) loaded as BASE plus the cited diff of what differs at this tag
(shared overrides in _vdiff.py; derived with `git diff v0.22.0 3b3ffc977c2a -- <paths each op dispatches through>`).

Overrides vs the pin (cited in _vdiff.py, line numbers _vdiff.FACTS["0.22.0"]):
  runner MRV1 (V2 default only for Qwen3ForCausalLM / non-MoE: T:vllm/config/vllm.py:69,493-532);
  capture rule (T:vllm/config/vllm.py:1597-1766; cudagraph_dispatcher.py:170-222); gpt-oss override only without user
  size (T:vllm/model_executor/models/config.py:158-170); block 16;
  gpt-oss Marlin MXFP4 MoE via VLLM_MXFP4_USE_MARLIN (deprecated, still read: T:vllm/envs.py:1328-1333;
    T:.../oracle/mxfp4.py:525-533,665-670);
  sampler MRV1 + FlashInfer sampler default (T:vllm/envs.py:818-822); prepare_inputs MRV1 (gpu_model_runner.py:1691-1821,1863-2093);
  MiniMax-M2.5 TP4 cell: FLASHINFER attention (FA3-priced, guessed), moe_backend triton, PIECEWISE only, fp8 KV,
    mnbt 32768, CUTLASS fp8 block linear (DG/FI off: kernels/linear/__init__.py:293-302; scaled_mm/cutlass.py:257-341),
    fuse_minimax_qk_norm Lamport for T <= 2048, fp32 router TF32 (T:vllm/envs.py:588);
  Kimi-K2.5: Marlin WNA16 MoE.
"""
from __future__ import annotations

import importlib.util as _iu
import os as _os
import sys as _sys

_here = _os.path.dirname(_os.path.abspath(__file__))
_spec = _iu.spec_from_file_location("recipe_vdiff_0_22_0", _os.path.join(_here, "_vdiff.py"))
_vd = _iu.module_from_spec(_spec)
_sys.modules[_spec.name] = _vd
_spec.loader.exec_module(_vd)

BASE = None
_vd.build(globals(), "0.22.0")
COMMIT = "0b3ba88f165976e77ca5e6a7a3f5bba4562b80af"
SELFTEST_MODELS = {
    "gpt-oss-120b": {"tp": 4, "max_num_seqs": 16, "max_num_batched_tokens": 8192, "max_cudagraph_capture_size": 2048,
                     "enable_prefix_caching": False, "max_model_len": 9472, "env": {"VLLM_MXFP4_USE_MARLIN": "1"}},
    "minimax-m2.5": {"tp": 4, "attention_backend": "FLASHINFER", "moe_backend": "triton", "cudagraph_mode": "PIECEWISE",
                     "kv_cache_dtype": "fp8", "max_num_seqs": 512, "max_num_batched_tokens": 32768, "max_model_len": 9472,
                     "enable_prefix_caching": False, "pass_config": {"fuse_minimax_qk_norm": True},
                     "env": {"VLLM_USE_DEEP_GEMM": "0", "VLLM_BLOCKSCALE_FP8_GEMM_FLASHINFER": "0",
                             "VLLM_FLOAT32_MATMUL_PRECISION": "high"}},
    "kimi-k2.5": {"tp": 8, "max_num_seqs": 64, "enable_prefix_caching": False, "max_model_len": 9472},
}

__all__ = ["ENGINE", "VERSION", "COMMIT", "resolve", "geometry", "ops", "host_terms", "compose", "SELFTEST_MODELS"]
