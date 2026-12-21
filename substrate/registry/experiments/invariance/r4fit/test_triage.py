"""Synthetic-recovery tests of the residual triage (no Go, no data). A known θ error and a known lowering error
are planted in synthetic cells; the decomposition must tell them apart.

    ~/.cache/blis-invariance/venv/bin/python -I -m unittest substrate/registry/experiments/invariance/r4fit/test_triage.py

Mutation checks (each makes a test fail; run by hand, recorded in the commit): consensus by mean instead of
median; consensus over every family instead of the sensitive ones; no group effects (suspects from the raw
residual); host share without the throughput sign flip.
"""
import math
import os
import sys
import unittest

import numpy as np

sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
import triage as T  # noqa: E402

D = T.DIR_NAMES
IDX = {d: i for i, d in enumerate(D)}


def synth(seed=0, families=("fam-a", "fam-b", "fam-c", "fam-d"), theta_err=None, lowering=None, host_count_err=None,
          noise=0.003, cells_per_family=12):
    """Rows whose residual is J·δ_true + (a family/metric offset) + (a family-specific host slope) + noise.
    Every family has host-critical low-concurrency ITL rows and GPU-critical high-concurrency rows, so the
    host directions vary within each family as in the real cells."""
    rng = np.random.default_rng(seed)
    theta_err = theta_err or {}
    rows = []
    for f in families:
        for i in range(cells_per_family):
            h = rng.uniform(0.05, 0.9)                  # host share of the step
            for m in T.METRICS:
                hs = h if m in ("median_itl_ms", "median_tpot_ms") else 0.5 * h
                d = np.zeros(len(D))
                d[IDX["t_host"]] = hs * rng.uniform(0.2, 0.4)
                d[IDX["t_frame"]] = hs * rng.uniform(0.1, 0.3)
                d[IDX["t_pyop"]] = hs - d[IDX["t_host"]] - d[IDX["t_frame"]]
                g = 1 - hs
                d[IDX["compute"]] = g * rng.uniform(0.2, 0.6)
                d[IDX["memory"]] = g * rng.uniform(0.2, 0.5)
                d[IDX["latency"]] = g - d[IDX["compute"]] - d[IDX["memory"]]
                r = sum(d[IDX[k]] * v for k, v in theta_err.items())
                if lowering and lowering[0] == f and lowering[1] == m:
                    r += lowering[2]
                if host_count_err and host_count_err[0] == f:
                    r += host_count_err[1] * float(np.sum(d[:3]))
                rows.append({"cell": f"{f}-c{i}", "family": f, "source": "inferencex", "version": "v1", "metric": m,
                             "r": r + rng.normal(0, noise), "D": d, "sigma": 0.003})
    return rows


class SeparatesThetaFromLowering(unittest.TestCase):
    def test_theta_error_alone_is_theta(self):
        out = T.decompose(synth(theta_err={"t_pyop": 0.3}))
        self.assertAlmostEqual(out["consensus"]["t_pyop"], 0.3, delta=0.05)
        self.assertFalse([s for s in out["suspects"] if s["significant"]],
                         "a θ error common to every family was reported as lowering")

    def test_lowering_error_alone_is_lowering(self):
        out = T.decompose(synth(lowering=("fam-b", "median_itl_ms", 0.25)))
        for d in ("t_host", "t_pyop", "t_frame"):
            self.assertLess(abs(out["consensus"][d]), 0.05, d)
        top = out["suspects"][0]
        self.assertEqual((top["family"], top["metric"]), ("fam-b", "median_itl_ms"))
        self.assertAlmostEqual(top["size"], 0.25, delta=0.05)

    def test_both_planted_are_told_apart(self):
        out = T.decompose(synth(theta_err={"t_pyop": 0.3}, lowering=("fam-b", "median_itl_ms", 0.25)))
        self.assertAlmostEqual(out["consensus"]["t_pyop"], 0.3, delta=0.06)
        sig = [s for s in out["suspects"] if s["significant"]]
        self.assertEqual([(s["family"], s["metric"]) for s in sig], [("fam-b", "median_itl_ms")])
        self.assertAlmostEqual(sig[0]["size"], 0.25, delta=0.06)

    def test_family_specific_host_count_error_is_lowering_not_theta(self):
        # a host count error in one family (×e^0.4 on its host stream) looks like a host θ error inside that
        # family; the consensus over families must not take it, and that family's rows must carry it
        out = T.decompose(synth(host_count_err=("fam-c", 0.4)))
        for d in ("t_host", "t_pyop", "t_frame"):
            self.assertLess(abs(out["consensus"][d]), 0.05, d)
        host_dev = sum(out["per_family"]["fam-c"][d] for d in ("t_host", "t_pyop", "t_frame"))
        self.assertGreater(host_dev, 0.2)
        sig = [s for s in out["suspects"] if s["significant"]]
        self.assertTrue(sig and all(s["family"] == "fam-c" for s in sig))
        self.assertIn(sig[0]["hint_direction"], ("t_host", "t_pyop", "t_frame"))

    def test_single_sensitive_family_is_not_attributed_to_theta(self):
        rows = synth(theta_err={"t_pyop": 0.3})
        for x in rows:                       # only fam-a reaches the host stream
            if x["family"] != "fam-a":
                x["D"][:3] = 0.0
                x["r"] = 0.0
        out = T.decompose(rows)
        self.assertEqual(out["consensus"]["t_pyop"], 0.0)
        self.assertEqual(out["attributable"]["t_pyop"], 1)


def hrow(f, e, cluster="k1", metric="median_ttft_ms", version="v1"):
    return {"cell": f"{f}-{cluster}-{e}", "family": f, "source": "inferencex", "version": version, "metric": metric,
            "e": e, "h": 0.9, "theta_total": 1.0, "sigma": 0.005, "clusters": [cluster]}


class Precondition(unittest.TestCase):
    def test_one_family_never_holds(self):
        p = T.precondition([hrow("a", 0.01), hrow("a", 0.0), hrow("b", 0.0, metric="median_itl_ms")][:2])
        self.assertFalse(p["a_two_families"])
        self.assertFalse(p["holds"])

    def test_two_clean_families_hold_and_an_open_set_blocks(self):
        rows = [hrow("a", 0.01), hrow("a", 0.02), hrow("b", -0.01), hrow("b", 0.0)]
        self.assertTrue(T.precondition(rows)["holds"])
        rows += [hrow("b", 0.12, version="v2"), hrow("b", 0.10, version="v2")]
        p = T.precondition(rows)
        self.assertFalse(p["holds"])
        self.assertEqual([(t["family"], t["version"]) for t in p["sets"] if t["open"]], [("b", "v2")])

    def test_minority_cluster_that_departs_is_excluded(self):
        rows = [hrow("a", 0.01), hrow("a", 0.02), hrow("a", 0.0), hrow("a", 0.45, cluster="k2"),
                hrow("b", 0.0), hrow("b", 0.01)]
        p = T.precondition(rows)
        self.assertEqual([(e["family"], e["cluster"]) for e in p["cluster_excluded"]], [("a", "k2")])
        self.assertTrue(p["holds"])

    def test_gpu_critical_rows_do_not_enter(self):
        rows = [hrow("a", 0.0), hrow("b", 0.0), dict(hrow("b", 0.5, version="v9"), h=0.05)]
        self.assertTrue(T.precondition(rows)["holds"])


class Diagnose(unittest.TestCase):
    def test_classes_and_needed_scales(self):
        dec = T.decompose(synth())
        host = np.zeros(len(D)); host[IDX["t_pyop"]] = 0.6; host[IDX["t_frame"]] = 0.3; host[IDX["memory"]] = 0.1
        gpu = np.zeros(len(D)); gpu[IDX["compute"]] = 1.0
        rows = [{"r": 0.5, "D": host, "h": 0.9}, {"r": 0.5, "D": gpu, "h": 0.0}]
        a, b = T.diagnose(rows, dec)
        self.assertEqual(a["class"], "host stream (count or θ)")
        self.assertEqual(b["class"], "GPU lowering (host not critical)")
        # a +e residual over host share h needs every host term scaled by exp(-e/h), i.e. cheaper
        self.assertAlmostEqual(a["need_host_scale"], np.exp(-a["e"] / 0.9), places=9)
        self.assertLess(a["need_host_scale"], 1.0)
        self.assertIsNone(b["need_host_scale"])


class Regime(unittest.TestCase):
    def test_host_share_is_euler_share(self):
        signs = {"t_host": 1.0, "t_pyop": 1.0, "eta_hbm": -1.0}
        # step = max(host, gpu): host critical 70% of the time
        J = {"t_host": 0.3, "t_pyop": 0.4, "eta_hbm": -0.3}
        d = T.directions_of(T.time_shares(J, signs, "median_itl_ms"))
        self.assertAlmostEqual(T.host_share(d), 0.7)
        self.assertEqual(T.regime(T.host_share(d)), "host-critical")
        # throughput is 1/time: the same shares with the sign flipped
        Jt = {k: -v for k, v in J.items()}
        dt = T.directions_of(T.time_shares(Jt, signs, T.TPUT))
        self.assertAlmostEqual(T.host_share(dt), 0.7)
        # SGLang's rates flip the same way; its latencies do not
        for m in ("output_throughput", "input_throughput"):
            self.assertAlmostEqual(T.host_share(T.directions_of(T.time_shares(Jt, signs, m))), 0.7)
        self.assertAlmostEqual(T.host_share(T.directions_of(T.time_shares(J, signs, "last_ttft_s"))), 0.7)


class Identifiability(unittest.TestCase):
    def test_collinear_classes_have_a_large_condition_number(self):
        rng = np.random.default_rng(1)
        a = rng.uniform(0.1, 1, 50)
        tied = np.column_stack([a, 2 * a, 0.5 * a + 1e-4 * rng.normal(size=50)])
        free = rng.uniform(0.1, 1, (50, 3))
        self.assertGreater(T.identifiability(tied)["condition_number"], 1e2)
        self.assertLess(T.identifiability(free)["condition_number"], 10)

    def test_implied_host_shift(self):
        got = T.implied_host_shift([(0.3, 0.8, 0.0, 0.2), (0.1, 0.5, 0.0, 0.45)])
        self.assertEqual(len(got), 1)
        self.assertAlmostEqual(got[0], 0.5)


class HostRows(unittest.TestCase):
    """A planted frames price error and a planted launch-term error are told apart by the frames-free pair."""

    def doc(self, t_host, t_pyop, t_frame):
        rows = []
        for i, (L, ops) in enumerate(((1000, 2000), (1100, 2800))):
            c = {"launches": L, "ops": ops, "views": 5000, "frames": 9000}
            rows.append({"id": f"r{i}", "model": "m", "host_cpu": "x", "usable": True, "counts": c,
                         "measured": {"step_ms": T.host_row_price(c, t_host, t_pyop, t_frame)}})
        return {"rows": rows}

    def test_frames_price_error(self):
        out = T.host_rows_check(self.doc(7.0, 3.0, 1.0), 7.0, 3.0)          # θ prices frames at 3.0, truth 1.0
        for r in out["rows"]:
            self.assertGreater(r["err"], 0.1)
            self.assertAlmostEqual(r["need_t_frame"], 1.0, places=6)
        self.assertAlmostEqual(out["frames_free"][0]["ratio"], 1.0, places=6)  # the contrast clears t_host/t_pyop

    def test_launch_price_error(self):
        out = T.host_rows_check(self.doc(14.0, 3.0, 3.0), 7.0, 3.0)         # truth has t_host doubled
        self.assertGreater(out["frames_free"][0]["ratio"], 1.2)               # the contrast flags the non-frame terms


class ClockScope(unittest.TestCase):
    """Amendment 8: a host-CPU key with a faster base clock runs host-bound rows faster by f_ref/f_key; priced in
    cycles, its rows rejoin the majority; priced in µs (amendment 6 as written), rule 6 excludes them."""

    def rows(self, scale):
        out = []
        for i in range(8):
            for cl, s in (("dgx", 1.0), ("cw", scale)):
                h = 0.9
                e = -h * math.log(s)        # sim at the reference price; measured host faster by s
                out.append({"cell": f"c{i}-{cl}", "family": "f", "source": "ix", "version": "v", "metric": "median_ttft_ms",
                            "h": h, "theta_total": 1.0, "e": e, "r": e, "sigma": 0.003, "clusters": [cl]})
        return out

    def test_cycles_scope_reinstates_a_clock_scaled_key(self):
        cpu = {"dgx": "Intel Xeon Platinum 8468", "cw": "Intel Xeon Platinum 8562Y+"}
        rows = self.rows(2.1 / 2.8)
        self.assertEqual(len(T.precondition(rows)["cluster_excluded"]), 1)
        law = T.clock_law(rows, cpu)
        self.assertTrue(law[0]["holds"])
        self.assertAlmostEqual(law[0]["ratio"], 0.75, places=6)
        adj = T.precondition(T.clock_adjust(rows, cpu), scoped={("f", "cw")})
        self.assertEqual(adj["cluster_excluded"], [])
        self.assertEqual(adj["kept_rows"], 16)
        self.assertTrue(all(abs(t["size"]) < 1e-9 for t in adj["sets"]))   # adjusted rows sit on the reference
        # within the clock band but off the reference by more than 2σ (as cw: 0.73 vs 0.75): the scope keeps it
        near = self.rows(0.73)
        sc = {(x["family"], x["cluster"]) for x in T.clock_law(near, cpu) if x["holds"]}
        self.assertEqual(sc, {("f", "cw")})
        self.assertEqual(T.precondition(T.clock_adjust(near, cpu), scoped=sc)["cluster_excluded"], [])
        self.assertEqual(len(T.precondition(T.clock_adjust(near, cpu))["cluster_excluded"]), 1)

    def test_cycles_scope_still_excludes_a_key_off_the_law(self):
        cpu = {"dgx": "Intel Xeon Platinum 8468", "cw": "Intel Xeon Platinum 8562Y+"}
        rows = self.rows(1.0)          # same speed on a 2.8 vs 2.1 GHz key: off the law by log(1/0.75)
        law = T.clock_law(rows, cpu)
        self.assertFalse(law[0]["holds"])
        self.assertTrue(T.clock_law(self.rows(1.4), cpu)[0]["holds"] is False)    # a slower key fails the law too
        scoped = {(x["family"], x["cluster"]) for x in law if x["holds"]}
        self.assertEqual(len(T.precondition(T.clock_adjust(rows, cpu), scoped=scoped)["cluster_excluded"]), 1)


class ClockScopeRates(unittest.TestCase):
    """A faster key raises throughput: a rate row's residual moves the opposite way to a time row's."""

    def test_rates_move_opposite_to_times(self):
        cpu = {"dgx": "Intel Xeon Platinum 8468", "cw": "Intel Xeon Platinum 8562Y+"}
        rows = []
        for i in range(6):
            for cl, s in (("dgx", 1.0), ("cw", 0.75)):
                for m, sg in (("median_ttft_ms", 1.0), ("output_tput_per_gpu", -1.0)):
                    e = sg * (0.03 - 0.9 * math.log(s))   # a common +3% time offset on both keys
                    rows.append({"cell": f"c{i}", "family": "f", "source": "ix", "version": "v", "metric": m, "h": 0.9,
                                 "theta_total": 1.0, "e": e, "r": e, "sigma": 0.003, "clusters": [cl]})
        law = T.clock_law(rows, cpu)
        self.assertAlmostEqual(law[0]["ratio"], 0.75, places=6)
        adj = T.clock_adjust(rows, cpu)
        self.assertTrue(all(abs(T.rate_sign(x["metric"]) * x["e"] - 0.03) < 1e-9 for x in adj))


if __name__ == "__main__":
    unittest.main()
