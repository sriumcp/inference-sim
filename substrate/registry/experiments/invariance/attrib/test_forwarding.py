"""Tests for the recipe-settings channel (ATTRIBUTION_R4.md, mechanism A1): engine keys and env a measured run
resolved but BLIS cannot state must reach the step recipe, while BLIS's init (what the IR records and the Go side
checks) stays unchanged.

    python3 -I attrib/test_forwarding.py      (from the invariance directory; needs PyYAML)
"""
import json
import os
import sys
import unittest

EXP = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))
sys.path[:0] = [os.path.join(EXP, "step"), os.path.join(EXP, "e2e")]
import stepir  # noqa: E402  (heavy imports are deferred)
import run_e2e  # noqa: E402

INIT = {"model": "gpt-oss-120b", "tp": 1, "version": "0.35.0+3b3ffc977c2a",
        "settings": {"max_num_seqs": 4, "env": {"A": "1"}, "compilation_config": {"cudagraph_mode": "FULL"}}}


class MergeSettings(unittest.TestCase):
    def test_no_settings_is_identity(self):
        self.assertIs(stepir.merge_settings(INIT, None), INIT)
        self.assertIs(stepir.merge_settings(INIT, {}), INIT)

    def test_merges_dicts_key_by_key_and_leaves_init_untouched(self):
        before = json.dumps(INIT, sort_keys=True)
        got = stepir.merge_settings(INIT, {"moe_backend": "marlin", "env": {"VLLM_MXFP4_USE_MARLIN": "1"},
                                           "compilation_config": {"mode": 0}})
        s = got["settings"]
        self.assertEqual(s["env"], {"A": "1", "VLLM_MXFP4_USE_MARLIN": "1"})
        self.assertEqual(s["compilation_config"], {"cudagraph_mode": "FULL", "mode": 0})
        self.assertEqual(s["moe_backend"], "marlin")
        self.assertEqual(s["max_num_seqs"], 4)
        self.assertEqual(json.dumps(INIT, sort_keys=True), before)   # BLIS's init is what the IR records

    def test_cache_key_unchanged_without_settings_and_changed_with(self):
        th = os.path.abspath(__file__)   # any file: the key hashes its bytes
        k0 = stepir.cache_key(INIT, 1, "vllm-0.20.2", th)
        self.assertEqual(k0, stepir.cache_key(INIT, 1, "vllm-0.20.2", th, None))
        self.assertEqual(k0, stepir.cache_key(INIT, 1, "vllm-0.20.2", th, {}))
        self.assertNotEqual(k0, stepir.cache_key(INIT, 1, "vllm-0.20.2", th, {"moe_backend": "marlin"}))


class ForwardedSettings(unittest.TestCase):
    def test_forwards_exactly_what_blis_did_not_state(self):
        c = {"env": {"TORCH_CUDA_ARCH_LIST": "9.0", "VLLM_MXFP4_USE_MARLIN": 1, "KEPT": "x"},
             "recipe_settings": {"sampling": "greedy"}}
        flat = {"max_num_seqs": 4, "moe_backend": "triton", "compilation_config.mode": 0}
        got = run_e2e.forwarded_settings(c, flat, {"max_num_seqs": 4}, {"KEPT": "x"})
        self.assertEqual(got, {"moe_backend": "triton", "compilation_config": {"mode": 0}, "sampling": "greedy",
                               "env": {"TORCH_CUDA_ARCH_LIST": "9.0", "VLLM_MXFP4_USE_MARLIN": "1"}})

    def test_nothing_dropped_forwards_nothing(self):
        got = run_e2e.forwarded_settings({"env": {}}, {"max_num_seqs": 4}, {"max_num_seqs": 4}, {})
        self.assertEqual(got, {})


if __name__ == "__main__":
    unittest.main()
