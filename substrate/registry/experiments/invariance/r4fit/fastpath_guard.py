"""Fast-path guard for the r4fit harnesses (RFC docs/rfc-delta-engine-contract.md; internal/fastpath).

Every scoring run must take the fastest path the simulator has. `blis score` warns of a
cell that leaves the fast path for a reason testdata/fastpath/exemptions.yaml does not list, and
(with --expect-commit) refuses a binary not built cleanly from the expected commit. A harness holds the
same rules on its side, so a binary built without the guard, or output read from a file, cannot
slip through:

    blis = joint.blis_binary()
    fastpath_guard.check_binary(blis, REPO)                 # refuses a dirty or foreign build
    cmd = [blis, "score", ...] + fastpath_guard.score_args(REPO)
    sims = fastpath_guard.check_sims(stdout, REPO)          # --sims-only JSON lines, each checked

Each check raises FastPathError, naming the cell and the reason, on the first run it refuses.
"""
from __future__ import annotations

import json
import os
import re
import subprocess

EXEMPTIONS = os.path.join("testdata", "fastpath", "exemptions.yaml")


class FastPathError(RuntimeError):
    pass


def head_commit(repo):
    """The repository's HEAD commit, refusing a modified tree: a dirty build is no commit's."""
    sha = subprocess.run(["git", "rev-parse", "HEAD"], cwd=repo, capture_output=True, text=True, check=True).stdout.strip()
    dirty = subprocess.run(["git", "status", "--porcelain", "--untracked-files=no"], cwd=repo, capture_output=True,
                           text=True, check=True).stdout.strip()
    if dirty:
        raise FastPathError(f"{repo} has uncommitted changes; a binary built from it is no commit's build:\n{dirty}")
    return sha


def build_matches(revision, sha):
    """Whether a build revision (Result revisions.simulator, `blis version`'s first line) is a clean
    build of commit sha: a pseudo-version carries the commit's first 12 characters."""
    return len(sha) >= 12 and sha[:12] in revision and "+dirty" not in revision


def check_binary(blis, repo, sha=None):
    """Refuse blis unless `blis version` names a clean build of the repository's HEAD (or sha)."""
    sha = sha or head_commit(repo)
    out = subprocess.run([blis, "version"], capture_output=True, text=True, check=True).stdout.splitlines()
    rev = out[0].split()[-1] if out else ""
    if not build_matches(rev, sha):
        raise FastPathError(f"{blis} is build {rev!r}, not a clean build of {sha}: rebuild it from that commit")
    return sha


def score_args(repo, sha=None):
    """The arguments that make `blis score` refuse any binary but a clean build of the commit."""
    return ["--expect-commit", sha or head_commit(repo)]


def exempt_reasons(repo):
    """The reasons the exemption list names (each `- reason: "<JSON string>"` line)."""
    with open(os.path.join(repo, EXEMPTIONS)) as f:
        return {json.loads(m.group(1)) for m in re.finditer(r'^\s*- reason: (".*")\s*$', f.read(), re.M)}


def check_cell(cell, reasons, sha=None):
    """Raise unless cell (one `blis score --sims-only` line) took the fast path or fell back for a
    listed reason, and, given sha, ran on a clean build of it. A cell that did not run is passed."""
    sim = cell.get("sim", {})
    name = f"{cell.get('id')} ({cell.get('core')})"
    if sim.get("error") or sim.get("skipped"):
        return
    fp = cell.get("fast_path")
    if fp is None:
        raise FastPathError(f"{name}: the run states no fast-path report (runtime.fast_path): an old binary?")
    if "delta_steps" not in fp or "full_steps" not in fp:
        raise FastPathError(f"{name}: the fast-path report is not in the Result's form (delta_steps, full_steps): {sorted(fp)}")
    refusals = fp.get("refusals") or {}
    if fp.get("full_steps", 0) > 0 and not refusals:
        raise FastPathError(f"{name}: {fp['full_steps']} full steps and no stated reason (a silent fallback)")
    unlisted = sorted(set(refusals) - reasons)
    if unlisted:
        raise FastPathError(f"{name}: falls back for reasons {EXEMPTIONS} does not list: {unlisted}")
    if sha is not None and not build_matches(cell.get("simulator", ""), sha):
        raise FastPathError(f"{name}: ran on build {cell.get('simulator')!r}, not a clean build of {sha}")


def check_sims(stdout, repo, sha=None):
    """Parse `blis score --sims-only` output and check every cell; returns the parsed cells."""
    reasons = exempt_reasons(repo)
    cells = [json.loads(line) for line in stdout.splitlines() if line.strip()]
    for c in cells:
        check_cell(c, reasons, sha)
    return cells
