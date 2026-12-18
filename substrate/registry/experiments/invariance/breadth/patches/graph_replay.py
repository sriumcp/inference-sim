"""Patch (not yet integrated): price the MEASUREMENT HARNESS of each row, not only its kernels.

launch.py today adds `t_launch` to every launch and `t_host` to every eager launch, independently of how
the collector timed the row. That conflates three different things:
  - the GPU-side dispatch of one kernel node (graph node or stream launch): paid by every kernel;
  - the host/driver cost of one cudaGraphLaunch (t_drv, ThetaMap P3): paid once per GRAPH REPLAY, which
    holds k identical op calls (collect_all_reduce.py: 5 ARs per graph; collect_computescale.py: 5 calls;
    helper.benchmark_with_power: repeat_n calls), and hidden when the GPU work of the replay is longer;
  - the host cost of an eager call (t_pyop per framework op + t_drv per launch): overlapped with GPU work
    when calls are issued back to back (events around a loop, or per-call events without a sync), serial
    when each call is synchronised.
and kernel-only timings (torch.profiler / bench_kineto) pay none of them.

No new coefficient (GATES amendment 8): t_node := t_launch (GPU-side per-node dispatch), t_drv := t_host -
t_pyop (P3: an eager launch = one framework op + one driver launch), t_pyop as is.

New launch fields (row-level ones are repeated on every launch of the row; defaults keep today's meaning
for rows that do not set them -- see SCHEMA note patches/graph_replay_SCHEMA.md):
  tm      timing mode of the row: 0 graph replays back to back (events around the replay loop);
          1 eager, back-to-back issue (events around a loop, or per-call events with no sync between calls):
            the event span of one call is max(GPU work, host issue); 2 eager, synchronised per call: GPU work +
            host issue; 3 kernel time only (profiler / kineto): kernel bodies, no dispatch, no host.
          -1 = not set: today's evaluator (graph flag + t_host).
  rep_k   identical op calls per graph replay (tm 0), i.e. how many rows share one cudaGraphLaunch.
  pdl     fraction of this launch's instances that are launched with programmatic stream serialisation
          AND whose stream predecessor is a kernel inside the same graph/stream sequence; such an instance
          waits in griddepcontrol.wait / cudaGridDependencySynchronize, so its dispatch overlaps the
          predecessor: hidden = pdl * min(t_node + pre_wait, predecessor's time after its trigger).
          For a single-launch op repeated k times in one graph: (k-1)/k (no programmatic edge across
          replays). pre_wait = 0 for every kernel lowered so far (each waits at entry).
  pdl_tail fraction (0..1) of the PREDECESSOR's body that runs after its launch_dependents trigger
          (griddepcontrol.launch_dependents / cudaTriggerProgrammaticLaunchCompletion / PDLTriggerSecondary),
          read from where the trigger sits: 1 = at entry (TRT oneshot with TriggerCompletionAtEnd=false),
          0 = at exit (TRT scaleMatrix, TRT twoshot_sync), SGLang V2 push: before the poll phase.
          hidden = pdl * min(t_node, pdl_tail * body_prev). A trigger at exit hides nothing here: any
          remaining gain from dispatching before grid teardown is not separable from t_node without a new
          coefficient, and is left out (amendment 8).
  eager_ops host framework / ATen ops on the host path of one eager call beyond the launch itself (e.g. the
          Python wrapper and torch::empty calls in DeepEP's runtime, or one NCCL enqueue per collective),
          priced at t_pyop. Kept apart from host_ops so that filling it does not change today's evaluator.
Host side of an eager launch: t_drv + (host_ops + eager_ops) * t_pyop.
"""
from __future__ import annotations

import os
import sys

import numpy as np
import torch

sys.path.insert(0, os.path.dirname(os.path.dirname(os.path.abspath(__file__))))
import launch  # noqa: E402

EXTRA = dict(tm=-1.0, rep_k=1.0, pdl=0.0, pdl_tail=0.0, eager_ops=0.0)


def add_defaults(L):
    for c, v in EXTRA.items():
        if c not in L:
            L[c] = v
    return L


def _coef(th):
    e = {n: torch.exp(th[i]) for i, n in enumerate(launch.NAMES)}
    t_node = e["t_launch"]
    t_drv = torch.clamp(e["t_host"] - e["t_pyop"], min=0.05 * e["t_host"])      # P3
    return e, t_node, t_drv


def row_time(th, T, chip, nrows, form="waves", order=None):
    """Like launch.row_time, harness-aware. T: launch.tensors(L) plus EXTRA columns (float tensors).
    Launches of a (row, alt) are in L order (= the stream order the lowering emitted). Streams other than 0
    are not handled here (none of the harness-aware rows uses a side stream); rows with tm == -1 are priced
    exactly as launch.row_time."""
    e, t_node, t_drv = _coef(th)
    T0 = dict(T)
    T0["graph"] = torch.ones_like(T["graph"]); T0["host_ops"] = torch.zeros_like(T["host_ops"])
    body = launch.launch_time(th, T0, chip, form) - t_node          # kernel + comm, no dispatch, no host
    old = launch.launch_time(th, T, chip, form)
    tm = T["tm"]
    nalt = int(T["alt"].max()) + 1 if len(T["alt"]) else 1
    key = T["row"] * nalt + T["alt"]
    n = len(key)
    # predecessor of each launch inside its (row, alt): previous launch; the first one's predecessor is the
    # last launch of the same (row, alt) (the previous op instance in the graph / loop)
    idx = torch.arange(n)
    first = torch.ones(n, dtype=torch.bool); first[1:] = key[1:] != key[:-1]
    last = torch.ones(n, dtype=torch.bool); last[:-1] = key[1:] != key[:-1]
    prev = idx - 1
    start = torch.cummax(torch.where(first, idx, torch.zeros_like(idx)), 0).values
    end_of = torch.zeros(nrows * nalt, dtype=torch.long).index_put_((key[last],), idx[last])
    prev = torch.where(first, end_of[key], prev)
    body_prev = body[prev]
    hide = T["pdl"] * torch.minimum(t_node + 0 * body, T["pdl_tail"] * body_prev)
    node = torch.where(tm == 3, torch.zeros_like(body), t_node - hide)
    gpu_l = torch.clamp(body + node, min=0.0)
    host_l = torch.where(tm == 0, torch.zeros_like(body), t_drv + (T["host_ops"] + T["eager_ops"]) * e["t_pyop"])
    G = nrows * nalt
    gpu = torch.zeros(G).index_add(0, key, gpu_l)
    host = torch.zeros(G).index_add(0, key, host_l)
    oldr = torch.zeros(G).index_add(0, key, old)
    tmr = torch.full((G,), -1.0).index_put_((key,), tm)
    kr = torch.ones(G).index_put_((key,), torch.clamp(T["rep_k"], min=1.0))
    host = torch.where(tmr == 0, t_drv / kr, host)
    p = e["p"]
    if form == "cycle":
        over = torch.maximum(gpu, host)
    else:
        over = launch.smax(gpu, host, p)
    r = torch.where(tmr == 2, gpu + host, over)
    r = torch.where(tmr == 3, gpu, r)
    r = torch.where(tmr < 0, oldr, r)
    present = torch.zeros(G).index_add(0, key, torch.ones_like(old)) > 0
    r = torch.where(present, r, torch.full_like(r, float("inf"))).view(nrows, nalt)
    return r.min(dim=1).values


def _selftest():
    import pandas as pd
    L = launch.frame(np.array([0, 1, 1, 2, 3]), name="k", hbm_bytes=1e6)
    L = add_defaults(L)
    L["tm"] = [-1, 0, 0, 3, 1]; L["rep_k"] = [1, 5, 5, 1, 1]; L["pdl"] = [0, 0, 0.8, 0, 0]; L["pdl_tail"] = [0, 0, 1.0, 0, 0]
    T = launch.tensors(L) | {c: torch.as_tensor(L[c].to_numpy(float)) for c in EXTRA}
    th = torch.as_tensor(launch.PRIOR_MU)
    a = row_time(th, T, launch.Chip(), 4)
    b = launch.row_time(th, launch.tensors(L), launch.Chip(), 4)
    assert torch.isclose(a[0], b[0]), (a, b)            # tm -1 == today's evaluator
    assert a[2] < b[2] and a[1] < b[1]                   # kineto row has no dispatch; PDL hides one
    print("ok", a.numpy(), b.numpy())


if __name__ == "__main__":
    _selftest()
