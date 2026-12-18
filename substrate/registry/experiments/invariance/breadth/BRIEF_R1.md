# Refinement round 1 brief (read BRIEF.md and SCHEMA.md first; same rules and paths)

Goal: get each family closer to its measurement floor by adding structure the code shows and the
breadth lowerings missed. Results so far: ITERATIONS.md "Breadth b1-light". Rules that bind
this round (GATES.md amendment 5):
- Every change must be justified by source (repo@ref:file:line). A residual only tells you
  where to look. If the code does not explain a gap, leave it and say so: do NOT tune to data.
- FPM data is sealed: do not open it.
- Log each structural change (what, why, citation) in your LOWER_<group>.md under "Round 1".

New schema fields (SCHEMA.md): mma_v2 (fraction of tensor FLOPs on warp-level mma.sync),
host_ops (framework ops on the host critical path of an eager-timed region), u_chain (serial
on-chip dependent steps per unit), stream (side-stream launches run concurrently with stream 0).
Triton's MMAv3-vs-MMAv2 rule is implemented and cited in lowering/triton_mma.py: use it for
every Triton tl.dot (check it holds at your collection's Triton version).
Host cost: for eager-timed regions (read the collector: CUDA graph or not), count framework
ops from the timed Python code path, not launches alone.

Self-check as in BRIEF.md, plus: print, per (table, kernel_source), the median measured/predicted
before and after your change at the PRIOR coefficients (launch.PRIOR_MU, form "waves").
Final reply under 250 words: changes with citations, before/after medians, what remains unexplained.
Data and clones: ~/.cache/blis-invariance (venv/bin/python, aisim-src/repo, src-*).
Experiment dir: substrate/registry/experiments/invariance in the worktree
/Users/sri/Library/CloudStorage/OneDrive-IBM/Documents/Projects/inference-sim-invariance
