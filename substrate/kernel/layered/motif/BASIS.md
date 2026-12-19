# Layer 3 basis: kernel cost

Growth rule: DESIGN_R4 §2.2. A new work-vector term is a θ change (amendment 8).

- Work vector `motif.Work`: round 3's launch schema (breadth/SCHEMA.md): grid, occupancy,
  units; tensor ops by dtype (bf16, fp8, tf32), CUDA-core and SFU ops; skew, HBM and L2 bytes,
  dependent round trips, graph flag; link, NVLS, network and PCIe bytes and steps; comm SMs,
  MMAv2 flag, ILP; host ops; chain lengths (unit, global, memory); shared-memory bytes.
- Shape `motif.Shape`: M, N, K, batch, groups, input and output `plan.Dtype`.
- Interfaces: `Coster` (instance, shape, facts, chip -> work), `Pricer` (work, chip, θ ->
  device and host seconds, resource, class).
- Motifs: none yet. W4 adds the first (tiled GEMM, flash-attention tile loop) with citations.
