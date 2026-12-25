"""The acceptance set measured on a CPU is its inputs, and nothing else.

`emit_cpu_acceptance_profiles.py --check` is the drift gate. The other tests give the emitter one
small measurement and check what a run would read: the lengths, who may use them, and that a
published measurement keeps its place.
"""

from __future__ import annotations

import json
import subprocess
import sys
from pathlib import Path

import pytest
import yaml

REPO = Path(__file__).resolve().parent.parent
SCRIPT = REPO / "scripts" / "emit_cpu_acceptance_profiles.py"

sys.path.insert(0, str(REPO / "scripts"))
import emit_cpu_acceptance_profiles as emit  # noqa: E402

RATES = [0.8, 0.5, 0.25]


def curve(scale=1.0):
    return [{"draft_tokens": k, "tokens_per_step": 1 + scale * sum(RATES[:k]), "interval_95": [1.1, 3.0],
             "accepted_up_to": [scale * r for r in RATES[:k]]} for k in (1, 2, 3)]


def measurement(**text):
    return {"models": ["glm-5-nvfp4", "glm-5"], "weights": "org/name@" + "0" * 40, "date": "2026-12-25",
            "text": {"source": "org/answers", "sha256": "1" * 64, "thinking": "on", "category": "coding", **text},
            "accept_rate": {"built-in": {"speculative_method": "mtp", "texts": 40, "tokens": 25600,
                                         "greedy_drafts": curve(), "sampled_drafts": curve(0.9)}}}


def emitted(tmp_path, measured, published=()):
    inputs, sets = tmp_path / "inputs", tmp_path / "sets"
    inputs.mkdir()
    sets.mkdir()
    (inputs / "m.json").write_text(json.dumps(measured))
    (sets / "other.yaml").write_text(yaml.safe_dump({"profiles": [{"model": m} for m in published]}))
    return yaml.safe_load(emit.generate(inputs, sets=sets))


def test_the_committed_set_is_what_the_emitter_generates():
    if not any(emit.INPUTS.glob("*.json")):
        pytest.skip("no model has been measured")
    done = subprocess.run([sys.executable, "-I", str(SCRIPT), "--check"], capture_output=True, text=True)
    assert done.returncode == 0, done.stderr


def test_every_draft_length_has_its_own_accept_length(tmp_path):
    got = {p["num_spec_tokens"]: p["acceptance_length"] for p in emitted(tmp_path, measurement())["profiles"]
           if p["model"] == "glm-5-nvfp4"}
    assert got == pytest.approx({1: 1.8, 2: 2.3, 3: 2.55})


def test_another_precision_gets_the_values_as_a_transfer(tmp_path):
    profiles = emitted(tmp_path, measurement())["profiles"]
    of = {m: [p for p in profiles if p["model"] == m] for m in ("glm-5-nvfp4", "glm-5")}
    assert [p["acceptance_length"] for p in of["glm-5"]] == [p["acceptance_length"] for p in of["glm-5-nvfp4"]]
    assert {p["method"] for p in of["glm-5-nvfp4"]} == {"measured"}
    assert {p["method"] for p in of["glm-5"]} == {"transferred"}
    assert all(p["transferred_from"].startswith("glm-5-nvfp4/mtp/") for p in of["glm-5"])


def test_a_published_measurement_keeps_its_place(tmp_path):
    doc = emitted(tmp_path, measurement(), published=["glm-5-nvfp4"])
    assert {p["model"] for p in doc["profiles"]} == {"glm-5"}
    assert any("published" in c and "glm-5-nvfp4" in c for c in doc["caveats"])


@pytest.mark.parametrize("text, samplers", [({}, {"greedy"}), ({"temperature": 0}, {"greedy"}),
                                            ({"temperature": 0.6}, {"greedy", "probabilistic"})])
def test_sampled_drafts_need_text_sampled_at_a_known_temperature(tmp_path, text, samplers):
    assert {p["draft_sampler"] for p in emitted(tmp_path, measurement(**text))["profiles"]} == samplers


def test_a_model_outside_the_catalog_is_refused(tmp_path):
    with pytest.raises(SystemExit, match="no-such-model"):
        emitted(tmp_path, measurement() | {"models": ["no-such-model"]})
