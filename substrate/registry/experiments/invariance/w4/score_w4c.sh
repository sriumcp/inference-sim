#!/bin/bash
# W4c dev score: standard vs layered on cells_dev.yaml with server logs, CI perf-eval rows and InferenceX rows
# (IX_ROWS: {"cells": {id: rows}} built from sim/score/testdata/r3-dev-input.json.gz, source inferencex).
# usage: score.sh BLIS OUT [--only ids]
B=$1; O=$2; shift 2
cd "$(git -C "$(dirname "$0")" rev-parse --show-toplevel)"
$B score --cells substrate/registry/experiments/invariance/e2e/cells_dev.yaml --derived substrate/registry/experiments/invariance/e2e/derived_settings.yaml --server-logs ~/.cache/blis-invariance/e2e/inferencex/serverlogs_dev --measured ~/.cache/blis-invariance/e2e/vllm-perf-eval/raw --measured ${IX_ROWS:-/tmp/w4c/ix-rows.json} --cores standard,layered "$@" > $O
python3 substrate/registry/experiments/invariance/w4/summarize_w4.py $O sim/score/testdata/r3-dev-input.json.gz | grep -v 'layered missing'
