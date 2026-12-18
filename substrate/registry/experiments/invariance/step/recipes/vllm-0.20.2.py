"""Recipe: vLLM v0.20.2 (vllm-project/vllm@bc150f50299199599673614f80d12a196f377655), H200 (sm90), `vllm serve`, mp executor, DP 1.

The pin recipe (vllm-0.35.0.py, vllm@3b3ffc977c2a) loaded as BASE plus the cited diff of what differs at this tag
(shared overrides in _vdiff.py; derived with `git diff v0.20.2 3b3ffc977c2a -- <paths each op dispatches through>`).

Overrides vs the pin (each cited in _vdiff.py at the line numbers in _vdiff.FACTS["0.20.2"]):
  runner MRV1 (VLLM_USE_V2_MODEL_RUNNER default 0, T:vllm/envs.py:1687-1689) vs P MRV2
  capture rule one list [1,2,4,8..248,256..max/16] (+mnbt), max = user or min(2*mns*q,512) capped by mnbt; FULL decode
    keys x in [q, q*mns]; cudagraph_mode honoured (T:vllm/config/vllm.py:1423-1592; vllm/v1/cudagraph_dispatcher.py:165-217)
  gpt-oss capture override only if user set no size (T:vllm/model_executor/models/config.py:159-171) vs P:1130-1166
  default block 16 (T:vllm/config/cache.py:45,231) vs P 64 -> FA3 non-TMA paged path
  gpt-oss VLLM_MXFP4_USE_MARLIN=1 -> Marlin MXFP4 MoE, I x128 / H x256 (T:.../oracle/mxfp4.py:384-392,513-518) vs P OAI Triton
  sampler MRV1 Sampler; FlashInfer top-k/top-p opt-in only (T:vllm/envs.py:717-721): native Triton/sort mask + exponential
    sampling (T:vllm/v1/sample/ops/topk_topp_sampler.py:94-115,245-256,325-346) vs P MRV2 gumbel/FlashInfer
  prepare_inputs MRV1 H2D copies + slot mapping (T:vllm/v1/worker/gpu_model_runner.py:1602-1730,1776-2006)
  MiniMax-M2.5: fp32 ReplicatedLinear router (T:vllm/model_executor/models/minimax_m2.py:115-139) vs P GateLinear;
    qk-norm unfused forward_qk + fp32 AR (T:vllm/model_executor/layers/mamba/linear_attn.py:82-101) vs P Lamport
  Kimi-K2.5: Marlin WNA16 MoE (T:.../compressed_tensors_moe.py:96-125) vs P Humming
Same as P (checked): async scheduling, batch defaults, AR(+norm) thresholds, fp8 MoE/linear dispatch, FA3 split rule.
"""
from __future__ import annotations

import importlib.util as _iu
import os as _os
import sys as _sys

_here = _os.path.dirname(_os.path.abspath(__file__))
_spec = _iu.spec_from_file_location("recipe_vdiff_0_20_2", _os.path.join(_here, "_vdiff.py"))
_vd = _iu.module_from_spec(_spec)
_sys.modules[_spec.name] = _vd
_spec.loader.exec_module(_vd)

BASE = None
_vd.build(globals(), "0.20.2")
COMMIT = "bc150f50299199599673614f80d12a196f377655"
SELFTEST_MODELS = {
    "gpt-oss-120b": {"tp": 1, "max_num_seqs": 16, "max_num_batched_tokens": 8192, "max_cudagraph_capture_size": 2048,
                     "enable_prefix_caching": False, "max_model_len": 9472, "env": {"VLLM_MXFP4_USE_MARLIN": "1"}},
    "minimax-m2.5": {"tp": 8, "enable_expert_parallel": True, "enable_prefix_caching": False, "max_model_len": 9472},
    "kimi-k2.5": {"tp": 8, "max_num_seqs": 64, "enable_prefix_caching": False, "max_model_len": 9472,
                  "pass_config": {"fuse_allreduce_rms": True}},
}

__all__ = ["ENGINE", "VERSION", "COMMIT", "resolve", "geometry", "ops", "host_terms", "compose", "SELFTEST_MODELS"]
