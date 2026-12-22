#!/bin/bash
# cpurss.sh <binA> <binB> [reps] [filter] [workdir]: per case, the min-of-reps user+sys CPU and
# the peak RSS of each binary, runs interleaved A/B, plus whether the two Results are
# byte-identical outside runtime and revisions (strip.py). CPU, not wall time, is the measure:
# it holds on a loaded machine. Run prep.sh first for the replay_* cases.
#
# cpurss.sh --twin <bin> [reps] [filter] [workdir]: one binary; per <case>_layered case in
# cases.txt (the layered-core twin of <case>: its scenario states pricing: {core: layered}, on
# H200), the standard-core case runs as A and its twin as B, interleaved. The ratio printed (x) is
# layered/standard CPU; the two Results are different cores', so SAME/DIFF is not a gate here.
# Cases with no twin (the model or deployment is outside the layered core) are listed in
# layered_refusals.txt with the refusal.
TWIN=0; [ "$1" = "--twin" ] && { TWIN=1; shift; }
A=$1; Bn=$A; if [ $TWIN = 0 ]; then Bn=$2; shift; fi; shift
N=${1:-3}; F=${2:-.}; W=${3:-/tmp/blis-bench}
B=$(cd "$(dirname "$0")" && pwd); R=$(cd "$B/../.." && pwd); O=$W/ab; mkdir -p "$O"; cd "$R"
subst() { sed "s#@B@#$B#g; s#@W@#$W#g"; }
while IFS='|' read -r name args; do
  [[ "$name" =~ $F ]] || continue
  argsA=$(echo "$args" | subst); argsB=$argsA
  if [ $TWIN = 1 ]; then
    [[ "$name" == *_layered ]] || continue
    argsA=$(grep "^${name%_layered}|" "$B/cases.txt" | cut -d'|' -f2 | subst)
  fi
  ca=999; cb=999; ra=0; rb=0
  for _ in $(seq "$N"); do for X in A B; do BIN=$A; ARGS=$argsA; [ $X = B ] && { BIN=$Bn; ARGS=$argsB; }
    # shellcheck disable=SC2086
    /usr/bin/time -l $BIN $ARGS > "$O/$name.$X.json" 2> "$O/$name.$X.err"
    c=$(grep -E "real.*user.*sys" "$O/$name.$X.err" | awk '{print $3+$5}')
    r=$(grep "maximum resident set size" "$O/$name.$X.err" | awk '{print $1}')
    if [ $X = A ]; then ca=$(python3 -c "print(min($ca,$c))"); ra=$r
    else cb=$(python3 -c "print(min($cb,$c))"); rb=$r; fi
  done; done
  ha=$(python3 "$B/strip.py" "$O/$name.A.json"); hb=$(python3 "$B/strip.py" "$O/$name.B.json")
  s=SAME; [ "$ha" != "$hb" ] && s=DIFF
  toks=$(python3 -c "import json;d=json.load(open('$O/$name.B.json'));print(round(d['metrics']['output_tok_s']['value']*d['window']['duration_s']))" 2>/dev/null)
  toksA=$(python3 -c "import json;d=json.load(open('$O/$name.A.json'));print(round(d['metrics']['output_tok_s']['value']*d['window']['duration_s']))" 2>/dev/null)
  rat="$ca/$cb"; [ $TWIN = 1 ] && rat="$cb/$ca"  # twin mode: layered/standard
  printf "%-22s cpu %6.2f -> %6.2f s (x%.2f)  us/tok %6.2f -> %6.2f  rss %4d -> %4d MB  %s\n" "$name" "$ca" "$cb" \
    "$(python3 -c "print($rat)")" "$(python3 -c "print(1e6*$ca/max(${toksA:-1},1))")" "$(python3 -c "print(1e6*$cb/max($toks,1))")" \
    $((ra/1048576)) $((rb/1048576)) "$s"
done < "$B/cases.txt"
