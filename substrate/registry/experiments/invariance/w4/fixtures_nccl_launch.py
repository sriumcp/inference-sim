"""W4 parity fixture for Layer 3's NCCL motif (substrate/kernel/layered/motif/coll NCCLKernel; development time only,
DESIGN_R4 R2: Python never runs when blis is built or run).

Round 3 prices one NCCL kernel with breadth/lower_comm_misc.py nccl_launch(b, row, op, n, S, graph): the launch's
bytes, DRAM traffic and dependent traversals given the (algo, proto, ctas) and chunk loops Layer 4 chose. To test the
pricing apart from the choice (on one HGX node NCCL never picks NVLS for all-gather or reduce-scatter, so the
choice alone would leave those branches untested), this script fixes nccl_choose/nccl_loops to each (algo, proto,
ctas, loops) of a grid and records the launch round 3 adds. Fields per case: op(0 AR, 1 AG, 2 RS), n, S, graph,
algo(1 ring, 4 nvls), proto(0 LL, 1 LL128, 2 Simple), channels, loops, grid, hbm, link_bytes, nvls_bytes,
link_steps, u_gdep, u_chain, comm_sms.

    ~/.cache/blis-invariance/venv/bin/python -I w4/fixtures_nccl_launch.py OUT.json.gz
"""
import gzip, itertools, json, os, sys

HERE = os.path.dirname(os.path.abspath(__file__))
sys.path.insert(0, os.path.join(os.path.dirname(HERE), "breadth"))
import lower_comm_misc as LC  # noqa: E402

OPS = ("all_reduce", "all_gather", "reduce_scatter")
ALGO = {1: "ring", 4: "nvls"}
PROTO = {0: "LL", 1: "LL128", 2: "Simple"}
CHOICES = [(1, 0), (1, 1), (1, 2), (4, 2)]


def main(out):
    cases = []
    for op, n, S, g, (a, p), ch, loops in itertools.product(range(3), (2, 4, 8), (4096, 1 << 20, 5760000, 100663296),
                                                          (0, 1), CHOICES, (1, 16, 24), (1, 3, 70)):
        LC.nccl_choose = lambda *_a, **_k: (ALGO[a], PROTO[p], ch)
        LC.nccl_loops = lambda *_a, **_k: loops
        b = LC._B()
        LC.nccl_launch(b, 0, OPS[op], n, S, g, ver="2.28.9-1")
        r = b.rows[-1]
        cases.append([op, n, S, g, a, p, ch, loops, r["grid"], r["hbm_bytes"], r["link_bytes"], r["nvls_bytes"],
                      r["link_steps"], r["u_gdep"], r["u_chain"], r["comm_sms"]])
    doc = ({"source": "substrate/registry/experiments/invariance/breadth/lower_comm_misc.py nccl_launch(b, 0, op, n, "
                         "S, graph, ver=\"2.28.9-1\") with nccl_choose/nccl_loops fixed to each (algo, proto, ctas, "
                         "loops), by substrate/registry/experiments/invariance/w4/fixtures_nccl_launch.py; fields op(0 "
                         "AR,1 AG,2 RS), n, S, graph, algo, proto, channels, loops, grid, hbm, link_bytes, nvls_bytes, "
                         "link_steps, u_gdep, u_chain, comm_sms",
               "cases": cases})
    with gzip.GzipFile(out, "wb", mtime=0) as g:
        g.write(json.dumps(doc, separators=(",", ":")).encode())
    print("%d launches" % len(cases))


if __name__ == "__main__":
    main(sys.argv[1])
