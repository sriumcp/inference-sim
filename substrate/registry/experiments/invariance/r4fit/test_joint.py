"""Behavioural tests of the joint-fit harness (no Go, no data): the fit recovers a known θ from synthetic
cells, cross-validation folds never read a held-out cell, and the held-out guard refuses held-out models.

    ~/.cache/blis-invariance/venv/bin/python -m unittest substrate/registry/experiments/invariance/r4fit/test_joint.py
"""
import math
import os
import sys
import unittest

import numpy as np

sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
import joint  # noqa: E402

TRUE = {"t_pyop": 1.7, "link_alpha": 0.55}
START = {"t_pyop": 2.9565, "link_alpha": 0.3285}


def theta():
    return {n: joint.Term(n, v, "us_per_host_op", "s", {}, None) for n, v in START.items()}


def synthetic(n_cells=24, seed=0, families=("fam-a", "fam-b"), versions=("v1", "v2", "v3")):
    """Cells whose 'measured' values are a known power law in θ at TRUE (with no noise)."""
    rng = np.random.default_rng(seed)
    cells, expo = [], {}
    for i in range(n_cells):
        fam, ver = families[i % len(families)], versions[(i // len(families)) % len(versions)]
        cid = f"ix-{fam}-{ver}-c{i}"
        base = {m: float(rng.uniform(1, 100)) for m in joint.METRICS}
        expo[cid] = {m: {n: float(rng.uniform(0.1, 0.9)) for n in TRUE} for m in joint.METRICS}
        meas = {m: base[m] * math.prod(TRUE[n] ** expo[cid][m][n] for n in TRUE) for m in joint.METRICS}
        cells.append(joint.Cell(cid, "inferencex", fam, ver, meas, "cells_dev"))
        cells[-1]._base = base

    def sims(values):
        v = {**START, **values}
        return {c.id: {m: c._base[m] * math.prod(v[n] ** expo[c.id][m][n] for n in TRUE) for m in joint.METRICS}
                for c in cells}
    return cells, sims


class FitRecoversKnownTheta(unittest.TestCase):
    def test_two_terms(self):
        cells, sims = synthetic()
        p = joint.Problem(free=list(TRUE), theta=theta(), e2e_sims=sims, cells=cells)
        x, _ = joint.fit(p, maxfev=200)
        got = p.values(x)
        for n in TRUE:
            self.assertAlmostEqual(math.log(got[n] / TRUE[n]), 0.0, delta=0.01, msg=n)

    def test_one_term_with_kernel_part(self):
        # a kernel part that pins link_alpha at TRUE; e2e informs t_pyop only
        cells, sims = synthetic()
        p = joint.Problem(free=["t_pyop"], theta=theta(), e2e_sims=lambda v: sims({**v, "link_alpha": TRUE["link_alpha"]}),
                          cells=cells)
        x, _ = joint.fit(p)
        self.assertAlmostEqual(math.log(p.values(x)["t_pyop"] / TRUE["t_pyop"]), 0.0, delta=0.01)

    def test_unidentified_terms_stay_at_their_start(self):
        _, sims = synthetic()
        p = joint.Problem(free=list(TRUE), theta=theta(), e2e_sims=sims, cells=[])
        x, _ = joint.fit(p)
        self.assertTrue(np.all(x == 0))


class FoldsNeverLeak(unittest.TestCase):
    def _cv(self, cells, sims, kind):
        return joint.cross_validate(lambda train: joint.Problem(free=list(TRUE), theta=theta(), e2e_sims=sims,
                                                                 cells=train), cells, kind)

    def test_held_out_measurements_do_not_move_the_fit(self):
        for kind in ("LOFO", "LOVO"):
            cells, sims = synthetic()
            _, fitted_a, trained = self._cv(cells, sims, kind)
            fold, ids = next(iter(trained.items()))
            held = [c for c in cells if c.id not in ids]
            self.assertTrue(held, kind)
            for c in held:   # corrupt every measured value of the fold's held-out cells
                c.measured = {m: v * 7.0 for m, v in c.measured.items()}
            _, fitted_b, _ = self._cv(cells, sims, kind)
            for n in TRUE:
                self.assertEqual(fitted_a[fold][n], fitted_b[fold][n], f"{kind} {fold}: {n} moved with held-out data")

    def test_folds_partition_the_cells(self):
        cells, _ = synthetic()
        for kind in ("LOFO", "LOVO"):
            f = joint.folds(cells, kind)
            ids = [c.id for cs in f.values() for c in cs]
            self.assertEqual(sorted(ids), sorted(c.id for c in cells), kind)
        lovo = joint.folds(cells, "LOVO")
        self.assertEqual(len(lovo), 6)   # 2 families x 3 versions

    def test_a_family_with_one_version_has_no_lovo_fold(self):
        cells, _ = synthetic(families=("fam-a",), versions=("v1",))
        self.assertEqual(joint.folds(cells, "LOVO"), {})


class Surrogate(unittest.TestCase):
    def test_grid_is_exact_for_a_power_law_and_reads_fixed_nodes(self):
        cells, sims = synthetic()
        calls = []

        class E:
            def sims(self, v):
                calls.append(dict(v)); return sims({**v, "link_alpha": TRUE["link_alpha"]})
        p = joint.Problem(free=["t_pyop"], theta=theta(), e2e_sims=None, cells=cells)
        g = joint.GridSims(E(), p.values, "t_pyop", START["t_pyop"])
        self.assertEqual(len(calls), 13)
        v = {"t_pyop": 2.2}
        exact, approx = sims({**v, "link_alpha": TRUE["link_alpha"]}), g(v)
        for c in cells:
            for m in joint.METRICS:
                self.assertAlmostEqual(math.log(approx[c.id][m] / exact[c.id][m]), 0.0, places=9)
        p.e2e_sims = g
        x, _ = joint.fit(p)
        self.assertAlmostEqual(math.log(p.values(x)["t_pyop"] / TRUE["t_pyop"]), 0.0, delta=0.05)
        self.assertEqual(len(calls), 13)   # the fit read only the grid


class HeldOutGuard(unittest.TestCase):
    def test_refuses_held_out_models_on_their_engine(self):
        for cid, model, src in [("ci-gemma-4-31b-it-fp8-x", "gemma-4-31b-it-fp8-dynamic", "vllm-ci-perf"),
                                ("ix-kimi-k2.5-v0.21.0-x", "kimi-k2.5", "inferencex"),
                                ("r4-sgl-nightly-minimax-m2.5-x", "minimax-m2.5", "sglang-nightly")]:
            with self.assertRaises(SystemExit):
                joint.dev_only(cid, model, src)

    def test_allows_dev_models(self):
        self.assertTrue(joint.dev_only("ix-minimax-m2.5-v0.22.0-tp4-x", "minimax-m2.5", "inferencex"))
        self.assertTrue(joint.dev_only("ix-gpt-oss-120b-v0.21.0-x", "gpt-oss-120b", "inferencex"))


class KernelVector(unittest.TestCase):
    def test_full_puts_each_value_in_its_own_si_slot(self):
        th = {"t_pyop": joint.Term("t_pyop", 3.0, "us_per_host_op", "s", {}, None),
              "link_bw": joint.Term("link_bw", 2.0e5, "bytes_per_us", "s", {}, None),
              "t_frame": joint.Term("t_frame", 3.0, "us_per_host_op", "s", {}, None)}
        p = joint.Problem(free=["t_pyop", "t_frame"], theta=th, e2e_sims=None, cells=[], kernel_names=["link_bw", "t_pyop"])
        v = p.values(np.array([math.log(0.5), 0.0]))
        full = p.full(v)
        self.assertAlmostEqual(full[1], math.log(1.5e-6))          # t_pyop halved, in seconds
        self.assertAlmostEqual(full[0], math.log(2.0e5 * 1e6))     # link_bw untouched, in B/s
        self.assertEqual(len(full), 2)                              # t_frame reaches no kernel row

    def test_a_tied_term_follows_its_source(self):
        th = {n: joint.Term(n, 3.0, "us_per_host_op", "s", {}, None) for n in ("t_pyop", "t_frame")}
        p = joint.Problem(free=["t_pyop"], theta=th, e2e_sims=None, cells=[], tied={"t_frame": "t_pyop"})
        self.assertAlmostEqual(p.values(np.array([math.log(0.5)]))["t_frame"], 1.5)


class Loss(unittest.TestCase):
    def test_huber_is_quadratic_then_linear_at_half(self):
        self.assertAlmostEqual(float(joint.huber(np.array(0.4))), 0.08)
        self.assertAlmostEqual(float(joint.huber(np.array(1.0))), 0.5 * (1.0 - 0.25))

    def test_each_source_family_weighs_one(self):
        cells, sims = synthetic()
        s = {c.id: {m: c.measured[m] * math.e for m in joint.METRICS} for c in cells}   # log ratio 1 everywhere
        self.assertAlmostEqual(joint.e2e_loss(s, cells), 2 * float(joint.huber(np.array(1.0))))


if __name__ == "__main__":
    unittest.main()
