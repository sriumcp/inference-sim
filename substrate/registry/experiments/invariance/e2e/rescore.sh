#!/usr/bin/env bash
# rescore.sh: the development e2e rescore in one command (experiment-only; development cells only).
#
#   e2e/rescore.sh TAG [--cores standard[,expstep|layered]] [--step-ir MAP.json] [--cells FILE]
#                      [--measured PATH]... [--jobs N] [--only ids] [--ref REV] [--snap-root DIR]
#
# Everything runs in Go: `blis score` builds each cell's documents, runs every cell in-process under each
# pricing core (worker processes in parallel, GOMAXPROCS by default), computes the benchmark clients'
# metrics, and scores them with PREREG3's definitions (sim/score). No Python runs.
#
# The run is pinned to one commit: REV (default HEAD) is checked out as a detached snapshot worktree under
# <snap-root, default /tmp/e2e>/snap-<sha>, so an edit made while the run is in flight (another agent's work) reaches no cell.
# The cells' derived settings (e2e/derived_settings.yaml) are applied.
# Outputs: e2e/results/score-dev-<TAG>.json (the score) and score-input-dev-<TAG>.json (the scoring input,
# which `blis score --input` rescores without running). Default measured data: the vLLM CI perf-eval cache;
# the SGLang static-batch rows join with --measured <rows.json> (W5). Held-out cells are never run or scored
# here (blis score refuses them without --split heldout --freeze).
set -euo pipefail
TAG=${1:?tag}; shift
CORES=standard; STEPIR=; CELLS=e2e/cells_r4_dev.yaml; JOBS=0; REF=HEAD; ONLY=; MEAS=(); SNAPROOT=/tmp/e2e
while [ $# -gt 0 ]; do
  case $1 in
    --cores) CORES=$2; shift;; --step-ir) STEPIR=$2; shift;; --cells) CELLS=$2; shift;;
    --measured) MEAS+=(--measured "$2"); shift;; --jobs) JOBS=$2; shift;; --only) ONLY=$2; shift;;
    --ref) REF=$2; shift;; --snap-root) SNAPROOT=$2; shift;;
    *) echo "unknown arg $1" >&2; exit 2;;
  esac; shift
done
[ ${#MEAS[@]} -gt 0 ] || MEAS=(--measured "$HOME/.cache/blis-invariance/e2e/vllm-perf-eval/raw")
HERE=$(cd "$(dirname "$0")" && pwd)                      # the live worktree's e2e/ (results land here)
REPO=$(git -C "$HERE" rev-parse --show-toplevel)
SHA=$(git -C "$REPO" rev-parse --short=9 "$REF")
SNAP=$SNAPROOT/snap-$SHA
REL=substrate/registry/experiments/invariance
if [ ! -d "$SNAP" ]; then
  mkdir -p "$SNAPROOT"
  git -C "$REPO" worktree add --detach "$SNAP" "$SHA" >/dev/null
fi
[ -x "$SNAP/blis" ] || (cd "$SNAP" && go build -buildvcs=false -o blis .)
RES=$HERE/results; mkdir -p "$RES"
ARGS=(score --cells "$REL/$CELLS" --derived "$REL/e2e/derived_settings.yaml" "${MEAS[@]}" --cores "$CORES" --jobs "$JOBS" --write-input "$RES/score-input-dev-$TAG.json")
[ -n "$STEPIR" ] && ARGS+=(--step-ir "$STEPIR")
[ -n "$ONLY" ] && ARGS+=(--only "$ONLY")
cd "$SNAP"
start=$(date +%s)
./blis "${ARGS[@]}" > "$RES/score-dev-$TAG.json"
echo "snapshot $SHA -> $RES/score-dev-$TAG.json in $(( $(date +%s) - start ))s"
