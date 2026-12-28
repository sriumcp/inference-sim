# Layer 1 basis: hardware and θ

Growth rule: DESIGN_R4 §2.2. A new θ term is a θ change (amendment 8); a new chip field needs a
citation, `FieldProvenance`, a validator test and the R10 byte-gate check.

## Chip facts (`hardware.Chip`, catalog `hardware/*.yaml`)

Read as they are; no Layer-1 hardware type.

| Field | Unit | Source (h200) |
|---|---|---|
| `SMCount`, `TFlopsPeak`, `TFlopsFP8`, `BwPeakTBs`, `IntraNodeBwGBps`, `ComputeCapability`, `HostCPU` | existing | existing citations |
| `SMClockMHz` (added) | MHz | the part's published boost clock; absent, the one its FP32 peak implies |
| `TFlopsTF32` (added) | TFLOP/s dense | H200 datasheet, 989 sparse / 2 = 494.5 (round 3's chip used 494.7) |
| `TFlopsFP32` (added) | TFLOP/s | H200 datasheet, 67 |
| `L2CacheMiB` (added) | MiB | Hopper tuning guide, 50 MB |
| `SharedMemoryKiBPerSM` (added) | KiB | CUDA programming guide, cc 9.0: 228 |
| `RegistersPerSM` (added) | 32-bit registers | CUDA programming guide, cc 9.0: 64K |
| `SharedMemoryBytesPerClockPerSM` (added) | B/clock | CUDA programming guide: 32 banks x 4 B |

## θ (`registry/coefficients/layered/*.yaml`, `theta.Term`)

Resolved with the registry's own scope rules (`coefficient.Scope.Admits`, `coefficient.Select`)
at the point (hardware, host CPU, fabric). Prices read θ through a `theta.View`, which records
the terms read; a step's Trust is the worst over those terms only (`TrustOf`). The one file on
the pricing path that may hold a numeric constant is `units.go` (unit conversions, the
seconds-to-Duration rounding); the architecture test checks this by type.

The round-3 waves form's 24 terms (breadth/launch.py THETA), seeded from
`breadth-h200_sxm-r11a-physical-safe.json`.

| Scope | Terms | Units |
|---|---|---|
| hardware | eps_bf16, eps_fp8, eps_tf32, eps_cc, eps_mma2, eta_hbm, p | dimensionless |
| hardware | sfu_rate | ops_per_us |
| hardware | bw_sm, l2bw, comm_bw_sm, link_bw, nvls_bw, pcie_bw | bytes_per_us |
| hardware | lat, t_chain | us_per_dependency |
| hardware | c_cta | us_per_wave |
| hardware | t_launch | us_per_launch |
| hardware | link_alpha, pcie_alpha | us_per_hop |
| hardware, optional | t_fork, t_local, t_fetch | us_per_dependency |
| hardware, optional | t_fence, t_remote, t_barrier | us_per_hop |
| hardware, optional | tensor_rate (Blackwell: 16-bit tensor operations within the board's power limit) | ops_per_us |
| fabric | net_bw (bytes_per_us), net_alpha (us_per_hop) | |
| host_cpu | t_host (us_per_launch), t_pyop (us_per_host_op) | |
| host_cpu, optional | t_frame, t_view, t_unrecorded, t_pyelem | us_per_host_op |
| host_cpu, optional | t_tok (us_per_token), t_admit and t_eager_multimodal (us_per_request), t_issue (us_per_launch), t_settle (us_per_step) | |

An optional term lets a set of an earlier round resolve. The core prices the work of a missing term at nothing, so each embedded GPU
holds every term or `complete_test.go` states why it does not.

`t_tok` and `t_pyelem` (exp/r4-hostlow) price a request's admission in the layered core: the plan's
counts (`plan.HostActions.Admission`: tokenizer encodes and interpreter-held passes per prompt
token, vLLM's L6 `hostAdmission`) times these terms, the encode on a render worker and the passes
under the API-server process's one interpreter lock. Neither is in the embedded θ and neither is
fitted: without them the layered core keeps today's `host_admission_per_token` (R10). Their bands
and band-midpoint prior are the overlay `experiments/invariance/theta/tok-prior` (sources cited
there); the fit belongs to the host fit (PREREG3 amendment 6). The scope is the host CPU in us, not
cycles: the 1/clock law holds within a microarchitecture (HOST_SURVEY_R4 §3b), but the serving hosts'
clocks are unrecorded (RESIDUAL_TRIAGE_R4 §6), so cycles enter only the band's reasoning.

Not yet in the basis: round 3's derived `t_drv` (t_host - t_pyop, floored at 5% of t_host) and
the clock (round 3 derives it from TFlopsFP32 / (SMs x 256)); W4 decides each with a citation.
