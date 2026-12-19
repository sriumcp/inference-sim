#!/bin/bash
# prep.sh <bin> [workdir]: export the run traces the replay_* cases read (run --trace-output).
# The workdir defaults to /tmp/blis-bench; cpurss.sh reads the same default.
set -e
BIN=$1; W=${2:-/tmp/blis-bench}; B=$(cd "$(dirname "$0")" && pwd); R=$(cd "$B/../.." && pwd)
mkdir -p "$W/tr"; cd "$R"
for c in single_1k1k conc256 smallkv; do
  args=$(grep "^$c|" "$B/cases.txt" | cut -d'|' -f2 | sed "s#@B@#$B#g; s#@W@#$W#g")
  $BIN $args --trace-output "$W/tr/$c" > /dev/null 2> "$W/tr/$c.err"
done
