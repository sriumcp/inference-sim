"""stepir_launch_fixture.py: the Python side of the Go waves-evaluator parity test (expstep TestEvaluatorFixture).

Writes engines/vllm/vllmengine/expstep/testdata/launch_fixture.json: launch.py's evaluator digest (stepir.
evaluator_digest, which the Go build pins as expstep.EvaluatorDigest), a theta, the chip, and launches drawn to
cover every branch of launch_time(form="waves") with the time launch.py gives each. Re-run after any change to
breadth/launch.py's evaluator; the Go test then fails until waves.go is ported and EvaluatorDigest bumped.

  python stepir_launch_fixture.py [--theta F] [--n 600]
"""
import argparse
import json
import os
import random
import sys

HERE = os.path.dirname(os.path.abspath(__file__))
sys.path.insert(0, HERE)
import stepir  # noqa: E402

stepir._heavy()
import launch  # noqa: E402
import stepmodel as SM  # noqa: E402
import pandas as pd  # noqa: E402
import numpy as np  # noqa: E402

FIELDS = ["grid", "occ", "units", "u_tc_bf16", "u_tc_fp8", "u_tc_tf32", "u_cc", "u_sfu", "skew", "hbm_bytes", "l2_bytes",
          "dep", "graph", "link_bytes", "link_steps", "nvls_bytes", "net_bytes", "net_steps", "pcie_bytes", "pcie_steps",
          "comm_sms", "mma_v2", "ilp", "host_ops", "u_chain", "u_gdep", "u_mchain", "smem_bytes"]


def draw(rng):
    z = lambda p, lo, hi: 0.0 if rng.random() < p else 10 ** rng.uniform(lo, hi)
    r = dict(grid=float(rng.choice([1, 7, 132, 133, 264, 1000, 20000])), occ=float(rng.choice([0.5, 1, 2, 3, 8])),
             skew=rng.choice([1.0, 1.0, 1.3]), graph=float(rng.choice([0, 1])), ilp=float(rng.choice([0.5, 1, 2, 4])),
             mma_v2=rng.choice([0.0, 0.0, 0.5, 1.0]), comm_sms=rng.choice([0.0, 0.0, 4.0, 32.0]),
             u_tc_bf16=z(0.5, 3, 9), u_tc_fp8=z(0.7, 3, 9), u_tc_tf32=z(0.9, 3, 8), u_cc=z(0.3, 2, 8), u_sfu=z(0.6, 1, 6),
             hbm_bytes=z(0.2, 2, 10), l2_bytes=z(0.3, 2, 10), dep=float(rng.choice([0, 0, 1, 3])),
             link_bytes=z(0.7, 3, 9), link_steps=z(0.7, 0, 1.5), nvls_bytes=z(0.85, 3, 9), net_bytes=z(0.9, 3, 9),
             net_steps=z(0.9, 0, 1), pcie_bytes=z(0.9, 3, 9), pcie_steps=z(0.9, 0, 1), host_ops=z(0.6, -1, 1.5),
             u_chain=z(0.6, 0, 3), u_gdep=z(0.7, 0, 2), u_mchain=z(0.6, 0, 3.5), smem_bytes=z(0.5, 3, 7))
    r["units"] = float(rng.choice([r["grid"], 0.5, 132, 131, 1e5]))
    return r


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--theta")
    ap.add_argument("--n", type=int, default=600)
    a = ap.parse_args()
    theta, tpath = SM.load_theta(a.theta)
    rng = random.Random(11)
    rows = [draw(rng) for _ in range(a.n)]
    L = pd.DataFrame([dict(launch.COLS, **r, row=0) for r in rows])
    T = launch.tensors(L)
    chip = launch.Chip()
    t = launch.launch_time(theta, T, chip, "waves").numpy()
    assert np.isfinite(t).all()
    out = dict(evaluator=stepir.evaluator_digest(), theta=os.path.relpath(tpath, stepir.EXP),
               coef={n: float(np.exp(float(theta[i]))) for i, n in enumerate(launch.NAMES)},
               chip=dict(sms=chip.sms, bf16=chip.bf16, fp8=chip.fp8, tf32=chip.tf32, fp32=chip.fp32, hbm=chip.hbm),
               fields=FIELDS, launches=[[float(r[f]) for f in FIELDS] for r in rows], t=[float(x) for x in t])
    dst = os.path.join(stepir.EXP, "..", "..", "..", "..", "engines", "vllm", "vllmengine", "expstep", "testdata",
                       "launch_fixture.json")
    with open(dst, "w") as f:
        json.dump(out, f, separators=(",", ":"))
    print(f"stepir_launch_fixture: {len(rows)} launches, evaluator {out['evaluator'][:16]} -> {os.path.realpath(dst)}")


if __name__ == "__main__":
    main()
