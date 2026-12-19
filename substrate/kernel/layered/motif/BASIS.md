# Layer 3 basis: kernel cost

Growth rule: DESIGN_R4 §2.2. A new work-vector term is a θ change (amendment 8).

- Work vector `motif.Work`: round 3's launch schema (breadth/SCHEMA.md): grid, occupancy,
  units; tensor ops by dtype (bf16, fp8, tf32), CUDA-core and SFU ops; skew, HBM and L2 bytes,
  dependent round trips, graph flag; link, NVLS, network and PCIe bytes and steps; comm SMs,
  MMAv2 flag, ILP; host ops; chain lengths (unit, global, memory); shared-memory bytes.
- Shape `motif.Shape`: M, N, K, batch, groups, input and output `plan.Dtype`, variant flags,
  and the collective (group, bytes per rank, crosses nodes, NVLS).
- Load `motif.Load`: context total, longest, bounded terms (the decoders' totals).
- Env: chip, fabric, SM budget. NVLS is the chip's capability (θ `nvls_bw`) plus the L4 choice;
  the plan carries no NVLS field.
- Interfaces: `Coster` (instance, shape, load, facts, env -> work), `Pricer` (work, env, θ view
  -> priced terms; the view records the θ terms read, which Trust is taken over).
- Surfaces (optional, off by default, §2.7.2): a multiplicative correction keyed by the L2 row
  and the hardware, applied only inside its hull; Trust is the worse of θ's and the surface's
  when it applied.
- Motifs: none yet. W4 adds the first (tiled GEMM, flash-attention tile loop) with citations.
