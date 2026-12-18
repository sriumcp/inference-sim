"""Recipe: vLLM v0.25.1 (vllm-project/vllm@752a3a504485790a2e8491cacbb35c137339ad34), H200 (sm90), `vllm serve`, mp executor, DP 1.

The pin recipe (vllm-0.35.0.py, vllm@3b3ffc977c2a) loaded as BASE plus the cited diff of what differs at this tag
(shared overrides in _vdiff.py; derived with `git diff v0.25.1 3b3ffc977c2a -- <paths each op dispatches through>`).

Overrides vs the pin (cited in _vdiff.py, line numbers _vdiff.FACTS["0.25.1"]):
  runner MRV1 for MoE models outside {DeepseekV2,Qwen2Moe,GraniteMoe} (T:vllm/config/vllm.py:68-74); capture rule
  (T:vllm/config/vllm.py:1669-1833; cudagraph_dispatcher.py:166-218); block 16 unless set (DeepSeek-V4 cells: 256);
  VLLM_MXFP4_USE_MARLIN removed (gpt-oss auto -> Triton as P); sampler MRV1 + FlashInfer sampler default
  (T:vllm/envs.py:808-812); prepare_inputs MRV1 (gpu_model_runner.py:1738-1868,1914-2144).
  DeepSeek-V4-Pro: cfg["version"] = "0.25.1" for _arch_deepseek_v4.py (it branches on the tag).
  MiniMax-M2.5 / Kimi builder patches are not applied at this tag (no cells; not diffed).
"""
from __future__ import annotations

import importlib.util as _iu
import os as _os
import sys as _sys

_here = _os.path.dirname(_os.path.abspath(__file__))
_spec = _iu.spec_from_file_location("recipe_vdiff_0_25_1", _os.path.join(_here, "_vdiff.py"))
_vd = _iu.module_from_spec(_spec)
_sys.modules[_spec.name] = _vd
_spec.loader.exec_module(_vd)

BASE = None
_vd.build(globals(), "0.25.1")
COMMIT = "752a3a504485790a2e8491cacbb35c137339ad34"
SELFTEST_MODELS = {
    "deepseek-v4-pro": {"tp": 8, "max_num_seqs": 512, "max_num_batched_tokens": 512, "kv_cache_dtype": "fp8",
                        "block_size": 256, "cudagraph_mode": "FULL_DECODE_ONLY", "max_model_len": 9472,
                        "enable_prefix_caching": False, "quantization": "deepseek_v4_fp8"},
}

__all__ = ["ENGINE", "VERSION", "COMMIT", "resolve", "geometry", "ops", "host_terms", "compose", "SELFTEST_MODELS"]
