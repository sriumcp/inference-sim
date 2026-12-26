"""t_unrecorded: what one operation costs the host in a pass that replays no recorded graph, beyond its dispatch.

vLLM logs a progress bar while it records its graphs at start-up: for each size it runs the model twice outside any graph,
one warm-up pass and the pass it records (v1/worker/gpu/cudagraph_utils.py; cudagraph_num_of_warmups is 1). The sizes hold
at most 2,048 tokens, whose GPU work is far shorter, so half the time per size is the host's time for such a pass. No
request is served yet: no benchmark result enters.

  fit.py <directory of InferenceX server logs, <record>.json.gz> <runs.csv: record,hardware,model>

The logs are InferenceX's (inferencex.semianalysis.com/api/v1/server-log?id=<record>) and stay outside the repository."""
import collections, csv, gzip, json, re, statistics as st, sys

# Per layer, from the vLLM lowering: layers, operations, bindings and frames of a pass outside a graph at up to 2,048 tokens.
COUNTS = {
    "minimax-m2.5": (62, 19, 155, 279),  # minimaxEagerTriton
    "minimax-m3": (60, 39, 489, 413),  # m3EagerHost, m3Break and m3BreakPrefillV024
}
DISPATCH, VIEW, FRAME = 2.4527869235535005, 0.36, 0.75  # t_pyop, t_view, t_frame in us
BAR = re.compile(r"PIECEWISE\):[^\[]*?(\d+)/(\d+) \[(\d+):(\d+)<")


def per_size(log):
    """Milliseconds per recorded size, from the last state of the progress bar."""
    done = max(((int(a), 60 * int(m) + int(s)) for a, _, m, s in BAR.findall(log)), default=(0, 0))
    return 1000 * done[1] / done[0] if done[0] > 40 else None


out = collections.defaultdict(list)
for r in csv.DictReader(open(sys.argv[2])):
    if r["model"] not in COUNTS:
        continue
    t = per_size(json.loads(gzip.open(f"{sys.argv[1]}/{r['record']}.json.gz").read())["serverLog"])
    if t:
        layers, ops, views, frames = COUNTS[r["model"]]
        out[r["hardware"], r["model"]].append((1000 * t / 2 / layers - ops * DISPATCH - views * VIEW - frames * FRAME) / ops)
for hw in sorted({h for h, _ in out}):
    per = {m: round(st.median(v), 1) for (h, m), v in out.items() if h == hw}
    print(hw, {m: (v, len(out[hw, m])) for m, v in per.items()}, "mean of the models:", round(st.mean(per.values()), 1))
