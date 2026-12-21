"""r4fit/run.py on a variant of the lowering (A9b), dev data only:

    R4FIT_WORK=/tmp/fit-<v> venv/bin/python r4fit/run_variant.py --ckpt <kernel ckpt> [--ldflags <go -ldflags>] -- <run.py args>

--ckpt replaces the r11a kernel checkpoint's sample (attrib/a9b_stripes_ckpt.py writes one; the fold θs stay r11a's);
--ldflags builds blis with an experiment switch (e.g. moe.marlinStripesBuild=1). Everything else is run.py's, amendment 5
rules and plausibility bands included.
"""
import argparse, os, subprocess, sys

HERE = os.path.dirname(os.path.abspath(__file__))
sys.path.insert(0, HERE)
ap = argparse.ArgumentParser()
ap.add_argument("--ckpt", required=True)
ap.add_argument("--ldflags", default="")
a, rest = ap.parse_known_args()
rest = [x for x in rest if x != "--"]
import joint as J  # noqa: E402
J.CKPT = a.ckpt
J.Kernel.__init__.__defaults__ = (a.ckpt,)


def blis_binary():
    out = os.path.join(J.WORK, "blis")
    subprocess.run(["go", "build", *(["-ldflags", a.ldflags] if a.ldflags else []), "-o", out, "."], cwd=J.REPO, check=True)
    return out


J.blis_binary = blis_binary
import run  # noqa: E402
sys.argv = [os.path.join(HERE, "run.py")] + rest
run.main()
