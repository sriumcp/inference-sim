# Layer 3 basis: kernel cost (package motif)

Growth rule (DESIGN_R4 §2.2): an entry is added only with (1) a source or compiled-code citation showing the existing basis cannot represent the behaviour, (2) a test at this layer, (3) a row here. A residual alone is never a reason.
A new Work term is a θ change: amendment 8 applies.

| Basis element | Kind | Citation | Test |
|---|---|---|---|
| Work: the 28 launch fields of breadth/SCHEMA.md (grid, occ, units, tc_bf16/fp8/tf32, cc, sfu, skew, hbm, l2, dep, graph, link/nvls/net/pcie bytes and steps, comm_sms, mma_v2, ilp, host_ops, u_chain, u_gdep, u_mchain, smem) | work vector | breadth/launch.py COLS | engines/vllm/vllmengine/expstep TestMovedEvaluatorIsBitwise, TestEvaluatorFixture |
| Shape: M, N, K, Batch, Groups, In/Out dtype | problem extents | DESIGN_R4 §2.1 | — |
| Price(Work, θ): the waves form (package price) | θ application | breadth/launch.py launch_time(form="waves") | the same |

Motifs (tiled-GEMM, streaming, split+combine, flash-attention tile loop, collective, scan): none yet; W4 adds each with its citation.
