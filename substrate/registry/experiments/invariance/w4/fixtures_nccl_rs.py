"""W4 parity fixture for Layer 4's NCCL rule (substrate/kernel/layered/dispatch/ncclsel; development time only,
DESIGN_R4 R2: Python never runs when blis is built or run).

Extends ncclsel/testdata/round3_nccl.json (all-reduce op 0, all-gather op 1) with reduce-scatter, op 2, over the same
n / S / capture grid: breadth/nccl_tune.py choose("2.28.9", "reduce_scatter", n, S, graph), the decision round 3
prices vLLM's naive DP+EP MoE combine with (step/shared.py dp_comm: one ncclReduceScatter of bf16 [dp*T, H], S the
total send buffer dp*T*H*2). The AR/AG rows are recomputed and must equal the frozen ones (the generator checks
itself); RS rows are written only where S is whole bf16 elements per rank (S % (2n) == 0). Fields per case:
op(0 AR, 1 AG, 2 RS), n, S, capture, algo, proto, channels=max(1,nChannels), loops=max(1,nLoops).

    ~/.cache/blis-invariance/venv/bin/python -I w4/fixtures_nccl_rs.py PATH/round3_nccl.json
"""
import json, os, sys

HERE = os.path.dirname(os.path.abspath(__file__))
sys.path.insert(0, os.path.join(os.path.dirname(HERE), "breadth"))
import nccl_tune as NT  # noqa: E402

OPS = ("all_reduce", "all_gather", "reduce_scatter")
ALGO = {"TREE": 0, "RING": 1, "NVLS": 4}
PROTO = {"LL": 0, "LL128": 1, "SIMPLE": 2}


def case(op, n, S, cap):
    r = NT.choose("2.28.9", OPS[op], n, max(S, 2), bool(cap))
    return [op, n, S, cap, ALGO[r["algo"]], PROTO[r["proto"]], max(1, r["nChannels"]), max(1, r["nLoops"])]


def main(path):
    with open(path) as fh:
        f = json.load(fh)
    old = [c for c in f["cases"] if c[0] in (0, 1)]
    for c in old:
        got = case(*c[:4])
        if got != c:
            sys.exit("frozen case %s differs from nccl_tune.py %s" % (c, got))
    grid = sorted({(c[1], c[2], c[3]) for c in old})
    rs = [case(2, n, S, cap) for (n, S, cap) in grid if S % (2 * n) == 0]
    f["source"] = ("substrate/registry/experiments/invariance/breadth/nccl_tune.py choose(\"2.28.9\", op, n, S, graph) "
                   "at 3b3ffc97 (round 3 NCCL_VER 2.28.9-1); op 2 (RS) rows and the AR/AG check by "
                   "substrate/registry/experiments/invariance/w4/fixtures_nccl_rs.py; fields op(0 AR,1 AG,2 RS), n, S "
                   "(AR buffer, AG total recv, RS total send), capture, algo, proto, channels=max(1,nChannels), "
                   "loops=max(1,nLoops)")
    f["cases"] = old + rs
    with open(path, "w") as fh:
        json.dump(f, fh, separators=(",", ":"))
    print("%d AR/AG cases checked, %d RS cases written" % (len(old), len(rs)))


if __name__ == "__main__":
    main(sys.argv[1])
