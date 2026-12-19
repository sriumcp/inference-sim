#!/usr/bin/env bash
# rescore.sh: the development e2e rescore in one command (experiment-only; development cells only).
#
#   e2e/rescore.sh THETA TAG [--baseline] [--jobs N] [--ref REV] [--only ids]
#
# THETA  a breadth theta JSON (e.g. breadth/results/breadth-h200_sxm-r8a-physical-safe.json), resolved in REV.
# TAG    the output name: e2e/results/hook-dev-<TAG>/, e2e/results/score-dev-<TAG>.{md,json}.
#
# The run is pinned to one commit: REV (default HEAD) is checked out as a detached snapshot worktree under
# /tmp/e2e/snap-<sha>, so an edit made to the tree while the run is in flight (another agent's lowering work)
# reaches no cell. BLIS is built from that snapshot; every dev cell's step IR (IR version 2) is lowered there
# with THETA (cached under ~/.cache/blis-invariance/e2e-stepir, keyed by cell, sources, theta and binary, so a
# rerun with an unchanged tree and theta lowers nothing); the cells run on the pure-Go step path
# (--exp-step-ir) with the config-fidelity settings (derived_settings.yaml, applied by run_e2e.load_cells).
# --baseline also reruns BLIS as built on the same cells into e2e/results/baseline-dev-<TAG>/ (otherwise the
# newest e2e/results/baseline-dev-ir2 is scored). Cells sharing a deployment lower its IR once (a lock per
# deployment in run_e2e.cell_ir). Held-out cells are never run or scored.
set -euo pipefail
THETA=${1:?theta}; TAG=${2:?tag}; shift 2
BASE=0; JOBS=5; REF=HEAD; ONLY=()
while [ $# -gt 0 ]; do
  case $1 in
    --baseline) BASE=1;; --jobs) JOBS=$2; shift;; --ref) REF=$2; shift;; --only) ONLY=(--only "$2"); shift;;
    *) echo "unknown arg $1" >&2; exit 2;;
  esac; shift
done
PY=${BLIS_INV_PY:-$HOME/.cache/blis-invariance/venv/bin/python3}
HERE=$(cd "$(dirname "$0")" && pwd)                      # the live worktree's e2e/ (results land here)
REPO=$(git -C "$HERE" rev-parse --show-toplevel)
SHA=$(git -C "$REPO" rev-parse --short=9 "$REF")
SNAP=/tmp/e2e/snap-$SHA
REL=substrate/registry/experiments/invariance
if [ ! -d "$SNAP" ]; then
  mkdir -p /tmp/e2e
  git -C "$REPO" worktree add --detach "$SNAP" "$SHA" >/dev/null
  cp "$HERE/hardware_map.json" "$SNAP/$REL/e2e/" 2>/dev/null || true   # ignored file (host map)
fi
# The runner is tooling, not model: the live e2e/run_e2e.py drives the pinned snapshot's step model and BLIS.
cp "$HERE/run_e2e.py" "$SNAP/$REL/e2e/run_e2e.py"
[ -x "$SNAP/blis" ] || (cd "$SNAP" && go build -buildvcs=false -o blis .)
TH=$SNAP/$REL/$THETA; [ -f "$TH" ] || TH=$(cd "$REPO/$REL" && realpath "$THETA")
RES=$HERE/results; IRD=$HOME/.cache/blis-invariance/e2e-stepir
cd "$SNAP/$REL"
export OMP_NUM_THREADS=1
if [ $BASE = 1 ]; then
  "$PY" -I e2e/run_e2e.py --cells e2e/cells_dev.yaml --mode baseline --blis "$SNAP/blis" --jobs "$JOBS" \
    --out "$RES/baseline-dev-$TAG" ${ONLY[@]+"${ONLY[@]}"} | tee "$RES/baseline-dev-$TAG.log" || true
  BDIR=$RES/baseline-dev-$TAG
else
  BDIR=$RES/baseline-dev-ir2
fi
"$PY" -I e2e/run_e2e.py --cells e2e/cells_dev.yaml --mode hook --theta "$TH" --ir-dir "$IRD" --blis "$SNAP/blis" \
  --jobs "$JOBS" --out "$RES/hook-dev-$TAG" ${ONLY[@]+"${ONLY[@]}"} \
  --wall-hints "$RES/hook-dev-$TAG/summary.json" "$RES/hook-dev-r2/summary.json" | tee -a "$RES/hook-dev-$TAG.log" || true
"$PY" -I "$HERE/score_dev.py" --baseline "$BDIR" --hook "$RES/hook-dev-$TAG" --out "$RES/score-dev-$TAG.md"
echo "snapshot $SHA theta $THETA -> $RES/score-dev-$TAG.md"
