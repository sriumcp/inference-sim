"""Laws of the amendment-9 bands (r4fit/theta_a9.py): banding never widens a bound, every banded bound lies inside
its band, and in_band accepts exactly the values inside the band."""
import math
import os
import sys
import types

import unittest

import numpy as np

sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
import theta_a9 as A  # noqa: E402


def fake_model(rng):
    names = ["eps_bf16"] + list(A.BANDS) + ["p"]
    lo = rng.normal(-20, 5, len(names)); hi = lo + rng.uniform(0.1, 12, len(names))
    return types.SimpleNamespace(names=names, lo=lo.copy(), hi=hi.copy()), lo, hi


class Laws(unittest.TestCase):
    def test_banding_only_tightens_and_lands_inside_the_band(self):
        rng = np.random.default_rng(0)
        for _ in range(2000):
            m, lo, hi = fake_model(rng)
            A.banded(m)
            assert (m.lo >= lo - 1e-12).all() and (m.hi <= hi + 1e-12).all()
            for n, (blo, bhi) in A.BANDS.items():
                q = m.names.index(n)
                assert m.lo[q] >= math.log(blo * A.SI[n]) - 1e-12 and m.hi[q] <= math.log(bhi * A.SI[n]) + 1e-12
            for n in ("eps_bf16", "p"):          # unbanded terms keep their bounds exactly
                q = m.names.index(n)
                assert m.lo[q] == lo[q] and m.hi[q] == hi[q]


    def test_in_band_is_the_band(self):
        names = list(A.BANDS)
        rng = np.random.default_rng(1)
        for _ in range(2000):
            v = {n: math.exp(rng.uniform(math.log(b[0] / 10), math.log(b[1] * 10))) for n, b in A.BANDS.items()}
            th = np.array([math.log(v[n] * A.SI[n]) for n in names])
            got = A.in_band(th, names)
            for n, (blo, bhi) in A.BANDS.items():
                assert math.isclose(got[n][0], v[n], rel_tol=1e-9)
                assert got[n][1] == (blo <= v[n] <= bhi) or abs(math.log(v[n] / blo)) < 1e-8 or abs(math.log(v[n] / bhi)) < 1e-8


    def test_r11a_bw_sm_is_out_of_band(self):
        """The amendment's premise: the record's 0.79 TB/s per SM lies above the L1-port bound."""
        assert not A.in_band(np.array([math.log(789132.438615972 * 1e6)]), ["bw_sm"], {"bw_sm": A.BANDS["bw_sm"]})["bw_sm"][1]


if __name__ == "__main__":
    unittest.main()
