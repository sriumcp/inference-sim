#!/usr/bin/env bash
# score_r5_cov.sh: score every cells file of cells_r5_dev.list (round 5, B2) at the layered default theta, both cores.
#   usage: e2e/score_r5_cov.sh BLIS OUTDIR [--only ids]
# Measured inputs, built from committed sources and the local data caches (nothing is read from held-out SEAL_R5 data):
#   InferenceX rows  <- ix_rows.py on sim/score/testdata/r3-{dev,heldout}-input.json.gz
#   SGLang rows      <- ../w5/sgl_rows.py on the cells file and ~/.cache/blis-invariance/r4data
#   vLLM CI rows     <- $PERF (default /tmp/r5cov/perf: the dev perf-eval cache plus perf_zai-org__GLM-5.3-Flash.json)
set -euo pipefail
B=$1; OUT=$2; shift 2; mkdir -p "$OUT"
HERE=$(cd "$(dirname "$0")" && pwd); REPO=$(git -C "$HERE" rev-parse --show-toplevel)
E=substrate/registry/experiments/invariance/e2e; PY=${PY:-$HOME/.cache/blis-invariance/venv/bin/python}
C=$HOME/.cache/blis-invariance; PERF=${PERF:-/tmp/r5cov/perf}
cd "$REPO"
grep -v '^#' "$HERE/cells_r5_dev.list" | sed 's/#.*//' | awk 'NF{print $1}' | while read -r f; do
  tag=${f%.yaml}; M=(); SL=()
  case $f in
    cells_dev.yaml) python3 -I $E/ix_rows.py sim/score/testdata/r3-dev-input.json.gz "$OUT/ix-$tag.json" >/dev/null
      M+=(--measured "$OUT/ix-$tag.json"); SL=(--server-logs "$C/e2e/inferencex/serverlogs_dev");;
    cells_r5_r4ho_ix_dev.yaml) python3 -I $E/ix_rows.py sim/score/testdata/r3-heldout-input.json.gz "$OUT/ix-$tag.json" >/dev/null
      M+=(--measured "$OUT/ix-$tag.json"); SL=(--server-logs "$C/e2e/inferencex/serverlogs_heldout");;
    cells_r4_dev.yaml|cells_r5_r4ho_dev.yaml) $PY -I $E/../w5/sgl_rows.py $E/$f "$C/r4data" "$OUT/sgl-$tag.json" >/dev/null
      M+=(--measured "$OUT/sgl-$tag.json");;
  esac
  "$B" score --cells $E/$f --derived $E/derived_settings.yaml --measured "$PERF" ${M[@]+"${M[@]}"} ${SL[@]+"${SL[@]}"} --cores standard,layered \
    --write-input "$OUT/score-input-$tag.json" ${@+"$@"} > "$OUT/score-$tag.json" 2> "$OUT/score-$tag.err"
  tail -1 "$OUT/score-$tag.err"
done
