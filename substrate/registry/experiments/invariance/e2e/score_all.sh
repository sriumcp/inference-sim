#!/usr/bin/env bash
# score_all.sh: the ONE scoring command for round 5 (experiment-only; dev cells only unless --freeze).
#
#   e2e/score_all.sh [--split dev] [--cells FILE...] [--extra-measured PATH...] [--out DIR] [--rev REV]
#                    [--freeze FILE] [--jobs N]
#
# (a) REV (default HEAD; a clean tree that is pushed, or a commit sha of 12+ hex digits) is checked out as a
#     detached snapshot /tmp/e2e/snap-<sha12> and blis is built there (a clean, stamped build);
# (b) the measured rows are refreshed: the vLLM CI cache, the InferenceX dev rows (e2e/ix_rows.py: the
#     committed r3 dev input with the held-out families dropped) and the SGLang rows (w5/sgl_rows.py);
# (c) `blis score --cores standard,layered --expect-commit <sha>` runs on every cells file (default: the
#     files listed in e2e/cells_r5_dev.list, one per line); blis score itself refuses a cell that takes full steps
#     without a listed fast-path reason, so a zero exit is the fast-path check;
# (d) the layered default theta file and its sha256 (from the snapshot's embedded registry) and the
#     upstream base `git merge-base origin/main <sha>` are printed;
# (e) the scoreboard (e2e/score_board.py), (f) the fast-path report, (g) --split heldout is refused
#     without --freeze FILE.
# Outputs under --out (default /tmp/e2e/score-<sha12>): score-<cells>.json and fastpath.jsonl.
set -euo pipefail
SPLIT=dev; CELLS=(); EXTRA=(); OUT=; REV=HEAD; FREEZE=; JOBS=0
while [ $# -gt 0 ]; do
  case $1 in
    --split) SPLIT=$2; shift;; --cells) CELLS+=("$2"); shift;; --extra-measured) EXTRA+=("$2"); shift;;
    --out) OUT=$2; shift;; --rev) REV=$2; shift;; --freeze) FREEZE=$2; shift;; --jobs) JOBS=$2; shift;;
    *) echo "score_all: unknown arg $1" >&2; exit 2;;
  esac; shift
done
case $SPLIT in dev|heldout) ;; *) echo "score_all: --split is dev or heldout" >&2; exit 2;; esac
if [ "$SPLIT" = heldout ] && [ -z "$FREEZE" ]; then
  echo "score_all: refusing --split heldout without --freeze FILE (the held-out set is sealed)" >&2; exit 2
fi
[ -z "$FREEZE" ] || [ "$SPLIT" = heldout ] || { echo "score_all: --freeze is for --split heldout" >&2; exit 2; }
HERE=$(cd "$(dirname "$0")" && pwd)
REPO=$(git -C "$HERE" rev-parse --show-toplevel)
REL=substrate/registry/experiments/invariance
CACHE=$HOME/.cache/blis-invariance
PY=$CACHE/venv/bin/python
SHA=$(git -C "$REPO" rev-parse --verify "$REV^{commit}")
S12=${SHA:0:12}
if ! printf '%s' "$REV" | grep -Eq '^[0-9a-f]{12,40}$'; then   # a name: the tree must be clean and the commit pushed
  [ -z "$(git -C "$REPO" status --porcelain)" ] || { echo "score_all: the tree is not clean; commit it or name a sha with --rev" >&2; exit 2; }
  [ -n "$(git -C "$REPO" branch -r --contains "$SHA" 2>/dev/null)" ] || { echo "score_all: $S12 is on no remote branch; push it or name a sha with --rev" >&2; exit 2; }
fi
SNAP=/tmp/e2e/snap-$S12
if [ ! -d "$SNAP" ]; then
  mkdir -p /tmp/e2e
  git -C "$REPO" worktree add --detach "$SNAP" "$SHA" >/dev/null
fi
[ -x "$SNAP/blis" ] || (cd "$SNAP" && go build -o blis .)
if [ ${#CELLS[@]} -eq 0 ]; then
  # the default set is the list file e2e/cells_r5_dev.list of the scored revision (one cells file per line,
  # '#' comments): a new cells file is added by editing the list, not this script
  if [ "$SPLIT" = dev ]; then
    LIST=$SNAP/$REL/e2e/cells_r5_dev.list; [ -f "$LIST" ] || LIST=$HERE/cells_r5_dev.list
    while IFS= read -r l; do l=${l%%#*}; l=$(echo $l); [ -z "$l" ] || CELLS+=("$REL/e2e/$l"); done < "$LIST"
  else CELLS=("$REL/e2e/cells_heldout.yaml" "$REL/e2e/cells_r4_heldout.yaml"); fi
fi
for i in "${!CELLS[@]}"; do c=${CELLS[$i]}; case $c in /*) c=${c#"$REPO"/};; esac; CELLS[$i]=$c; done
OUT=${OUT:-/tmp/e2e/score-$S12}; mkdir -p "$OUT"
LOGS=$CACHE/e2e/inferencex/serverlogs_dev; [ "$SPLIT" = dev ] || LOGS=$CACHE/e2e/inferencex/serverlogs_heldout

# (b) measured rows (the tooling is the live checkout's; the cells and data are the snapshot's)
TOOLS=$HERE/..
IX=$OUT/ix_rows.json
# InferenceX rows from both round-3 extractions: round 4's held-out cells are round-5 dev (PREREG4 §2)
"$PY" -I "$TOOLS/e2e/ix_rows.py" "$SNAP/sim/score/testdata/r3-dev-input.json.gz" "$OUT/ix_dev.json" >/dev/null
"$PY" -I "$TOOLS/e2e/ix_rows.py" "$SNAP/sim/score/testdata/r3-heldout-input.json.gz" "$OUT/ix_r4ho.json" >/dev/null
"$PY" -I -c 'import json,sys; a=json.load(open(sys.argv[1]))["cells"]; a.update(json.load(open(sys.argv[2]))["cells"]); json.dump({"cells":a},open(sys.argv[3],"w"),sort_keys=True)' "$OUT/ix_dev.json" "$OUT/ix_r4ho.json" "$IX"
MEAS=(--measured "$CACHE/e2e/vllm-perf-eval/raw" --measured "$IX")
for c in "${CELLS[@]}"; do
  if grep -q 'engine: sglang' "$SNAP/$c"; then
    SG=$OUT/sgl_rows-$(basename "$c" .yaml).json
    "$PY" -I "$TOOLS/w5/sgl_rows.py" "$SNAP/$c" "$CACHE/r4data" "$SG"
    MEAS+=(--measured "$SG")
  fi
done
for e in ${EXTRA[@]+"${EXTRA[@]}"}; do MEAS+=(--measured "$e"); done

# (c) score
SCORES=(); t0=$(date +%s)
SPLITARGS=(--split "$SPLIT"); [ -z "$FREEZE" ] || SPLITARGS+=(--freeze "$FREEZE")
: > "$OUT/fastpath.jsonl"
for c in "${CELLS[@]}"; do
  b=$(basename "$c" .yaml); f=$OUT/score-$b.json
  # round-4 held-out cells (now dev) read the server logs fetched for them at the round-4 freeze
  CL=$LOGS; case $b in cells_r5_r4ho_*) CL=$CACHE/e2e/inferencex/serverlogs_heldout;; esac
  (cd "$SNAP" && ./blis score --cells "$c" --derived "$REL/e2e/derived_settings.yaml" --server-logs "$CL" \
      "${MEAS[@]}" --cores standard,layered --expect-commit "$S12" --jobs "$JOBS" "${SPLITARGS[@]}" \
      --write-input "$OUT/input-$b.json") > "$f"
  SCORES+=("$f")
  # the fast-path report: the layered core's run of every cell (the scoring run above already refused any unlisted reason)
  (cd "$SNAP" && ./blis score --cells "$c" --derived "$REL/e2e/derived_settings.yaml" --server-logs "$CL" \
      "${MEAS[@]}" --cores layered --baseline layered --expect-commit "$S12" --jobs "$JOBS" "${SPLITARGS[@]}" --sims-only) >> "$OUT/fastpath.jsonl"
done
echo "scored ${#CELLS[@]} cells file(s) x 2 cores in $(( $(date +%s) - t0 ))s -> $OUT"

# (d) theta of record and upstream base
echo; echo "layered default theta (embedded registry of $S12):"
for t in "$SNAP"/substrate/registry/coefficients/layered/*.yaml; do
  echo "  ${t#$SNAP/}  sha256 $(shasum -a 256 "$t" | cut -d' ' -f1)"
done
echo "upstream base (git merge-base origin/main $S12): $(git -C "$REPO" merge-base origin/main "$SHA")"
echo "revision scored: $SHA"; echo

# (e), (f)
"$PY" -I "$TOOLS/e2e/score_board.py" "${SCORES[@]}" --fastpath "$OUT/fastpath.jsonl"
