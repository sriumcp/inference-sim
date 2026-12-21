#!/bin/bash
# A10 diagnosis only (never a coefficient change): replays one CI gpt-oss cell (work dir from
# `blis score --work-dir`) with host_admission_per_token overlaid at $2 us/token and $3 render workers.
# usage: sweep.sh core perTok workers
HERE=$(cd "$(dirname "$0")" && pwd)
core=$1; pt=$2; w=$3
D=${WORK:-/tmp/ttft/work1}/$core/ci-gpt-oss-120b-2ef14f90f01f-tp4-8192x1024-c128
O=${OUT:-/tmp/ttft/sweep}/ovl-$pt/coefficients; mkdir -p $O
cat > $O/cost-model-host-overheads.yaml <<YML
kind: CoefficientSet
name: cost-model-host-overheads
coefficients:
  - host_admission_per_token:
      value: $pt
      units: us_per_token
      method: assumed
      fitted: false
      scope: {hardware: [a100-80, a100-sxm, b200, b300, gb200-nvl72, gb300, h100, h200, l40s, rtx6000pro-server], tokenizer: [0614fe83cadab421296e664e1f48f4261fa8fef6e03e63bb75c20f38e37d07d3], host_cpu: [x86, grace]}
      code_ids: [633f073b5ee057417583d09b720db20df2545a8ff841c478d713743fc6bbe40a, c8c35a81ddb3f773886ae571ba101e2e66235ae8ef70994edc07aa7a01bd94d7]
      sources:
        - {kind: discussion, cite: "diagnostic sweep", role: primary}
      rationale: diagnostic sweep only
YML
cd $D
out=${OUT:-/tmp/ttft/sweep}/$core-$pt-$w.json
${BLIS:-blis} replay --trace-header trace.yaml --trace-data trace.csv --scenario $(ls ci-*.yaml) --scenarios . --frame frame.yaml --session-mode fixed --registry-overlay ${OUT:-/tmp/ttft/sweep}/ovl-$pt --renderer-num-workers $w > $out 2>$out.err || tail -3 $out.err
python3 "$HERE"/a10_ttft_dist.py $out | grep main2 | sed "s/^/$core pt=$pt w=$w /"
