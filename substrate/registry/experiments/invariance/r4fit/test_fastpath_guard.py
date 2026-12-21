"""Tests of fastpath_guard (run: python -m pytest r4fit/test_fastpath_guard.py, or python -I it)."""
import os
import sys
import unittest

sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
import fastpath_guard as G  # noqa: E402

REPO = os.path.abspath(os.path.join(os.path.dirname(__file__), *[".."] * 5))
SHA = "f86fa8dc4ed9a0b1c2d3e4f5a6b7c8d9e0f1a2b3"


class Guard(unittest.TestCase):
    def setUp(self):
        self.reasons = G.exempt_reasons(REPO)
        self.listed = sorted(self.reasons)[0]

    def test_list_is_read(self):
        self.assertGreaterEqual(len(self.reasons), 1)
        self.assertTrue(all(r for r in self.reasons))

    def test_passing_cells(self):
        for cell in [
            {"id": "a", "core": "standard", "fast_path": {"delta_steps": 5, "full_steps": 0}, "simulator": "v0-" + SHA[:12]},
            {"id": "b", "core": "standard", "fast_path": {"delta_steps": 0, "full_steps": 5, "refusals": {self.listed: 1}}},
            {"id": "c", "core": "standard", "sim": {"error": "refused"}},
        ]:
            G.check_cell(cell, self.reasons, SHA if "simulator" in cell else None)

    def test_refused_cells(self):
        for cell, sha in [
            ({"id": "u", "core": "layered", "fast_path": {"delta_steps": 0, "full_steps": 1, "refusals": {"new": 1}}}, None),
            ({"id": "s", "core": "standard", "fast_path": {"delta_steps": 0, "full_steps": 1}}, None),
            ({"id": "g", "core": "standard", "fast_path": {"DeltaSteps": 0, "FullSteps": 1}}, None),
            ({"id": "n", "core": "standard", "sim": {"metrics": {}}}, None),
            ({"id": "d", "core": "standard", "fast_path": {"delta_steps": 1, "full_steps": 0}, "simulator": "v0-" + SHA[:12] + "+dirty"}, SHA),
            ({"id": "o", "core": "standard", "fast_path": {"delta_steps": 1, "full_steps": 0}, "simulator": "v0-0123456789ab"}, SHA),
        ]:
            with self.assertRaises(G.FastPathError, msg=cell["id"]):
                G.check_cell(cell, self.reasons, sha)

    def test_build_matches(self):
        self.assertTrue(G.build_matches("v0.26.4-0.2026-" + SHA[:12], SHA))
        self.assertFalse(G.build_matches("v0.26.4-0.2026-" + SHA[:12] + "+dirty", SHA))
        self.assertFalse(G.build_matches("(devel)", SHA))
        self.assertFalse(G.build_matches("v0-" + SHA[:12], SHA[:7]))


if __name__ == "__main__":
    unittest.main()
