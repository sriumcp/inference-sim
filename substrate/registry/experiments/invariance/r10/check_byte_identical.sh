#!/bin/sh
# Original to blis. EXPERIMENTAL (DESIGN_R4 R10): today's BLIS is untouched by the layered core.
#
# Builds blis at BASE (default: the commit before the layered core's first change) and at HEAD
# (the working tree), runs three scenarios with each (vLLM MoE on H100, vLLM speculative + EP on
# H200, SGLang DSA TP8 on H200; the byte gate's fixed copies), and compares the Results byte for
# in document order) outside two kinds of member: the top-level runtime (host and wall clock, as the byte gate
# leaves it out) and data.catalog / data.registry hash and combined_hash, which identify the data
# by content and must move when data is added (the layered core's H200 micro-architecture facts,
# its θ namespace). Any other difference fails. It then runs the byte gate itself, whose goldens
# hold ~50 cases to the same rule.
#
#   sh substrate/registry/experiments/invariance/r10/check_byte_identical.sh [BASE]
set -eu
root=$(git rev-parse --show-toplevel)
base=${1:-8a224859e}
work=/tmp/w2/r10
rm -rf "$work"; mkdir -p "$work"
git -C "$root" worktree add --detach "$work/base" "$base" >/dev/null 2>&1
trap 'git -C "$root" worktree remove --force "$work/base" >/dev/null 2>&1 || true' EXIT
(cd "$work/base" && go build -o "$work/blis-base" .)
(cd "$root" && go build -o "$work/blis-head" .)
sc=$root/testdata/bytegate/scenarios
run() { # binary data-root name args...
  bin=$1; data=$2; name=$3; shift 3
  GOMAXPROCS=1 "$bin" run --scenarios "$sc" --catalog "$data/substrate/catalog" --registry "$data/substrate/registry" "$@" \
    > "$work/$name.$(basename "$bin").json" 2>/dev/null
}
cases='moe-single|--scenario gpt-oss-120b-h100-fp4-vllm-tp2.yaml --rate 8 --num-requests 40 --seed 3
spec-ep|--scenario muse-h200-ib-tep8-dspark.yaml --rate 4 --num-requests 30 --seed 2
sglang-dsa-tp8|--scenario sglang-glm5-h200-tp8.yaml --rate 4 --num-requests 10 --seed 2'
echo "$cases" | while IFS='|' read -r name args; do
  # shellcheck disable=SC2086
  run "$work/blis-base" "$work/base" "$name" $args
  # shellcheck disable=SC2086
  run "$work/blis-head" "$root" "$name" $args
  python3 -I - "$work/$name.blis-base.json" "$work/$name.blis-head.json" "$name" <<'PY'
import json, sys
a, b = (json.load(open(p)) for p in sys.argv[1:3])
moved = []
for d in (a, b):
    d.pop("runtime", None)
    d.pop("revisions", None)
for part in ("catalog", "registry"):
    for k in ("hash", "combined_hash"):
        if a["data"][part][k] != b["data"][part][k]:
            moved.append(f"data.{part}.{k}")
        a["data"][part][k] = b["data"][part][k] = "-"
if a != b:
    sys.exit(f"{sys.argv[3]}: the Results differ outside runtime, revisions and the data hashes")
print(f"{sys.argv[3]}: identical outside runtime and revisions" + (f"; data identity moved: {', '.join(moved)}" if moved else ""))
PY
done
(cd "$root" && go test ./internal/bytegate -count=1)
