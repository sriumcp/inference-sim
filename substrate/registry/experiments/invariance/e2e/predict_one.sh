R=/tmp/w/simn/substrate/registry/experiments/invariance
case $1 in *h200*) c=${3:-/tmp/w/spc/catalog_ix_0.2}; r=$R/theta/r13;; *) c=${3:-/tmp/w/spc/catalog_bw_0.2}; r=$R/theta/family_bw;; esac
[ -n "$FREEZE" ] && X="--split heldout --freeze $FREEZE"
GOMEMLIMIT=2500MiB ${BB:-/tmp/w/blisg} score --cells ${2:-g.yaml} --only $1 --derived $R/e2e/derived_settings.yaml --cores ${4:-layered} --baseline ${4:-layered} --jobs 1 $X --sims-only --catalog-overlay $c --registry-overlay $r
