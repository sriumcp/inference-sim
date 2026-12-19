Independent review of the layered core, commits d4f499ee3..f25b25d13 (2026-12-19)

Speed: BenchmarkSteadyDecode runs at 24-28 µs/step with stand-in layers. Today's core prices a full MiniMax-M2.5 EP8 step in 1.0 µs (1 request) and 3.7 µs (256 listed decodes).
Profile shares:
- per-step map building in compose.Estimate: ~17%
- string-keyed memo map lookups: ~14%
- runtime.madvise heap churn: ~16%
- closures in price
There are only 192 terms per step, so the cost is per-term overhead. A defect, not inherent.

1 blocker layered.go:233-261 — Core forwards only kernel.Kernel. The vLLM engine type-asserts optional interfaces (kernelmodel/capacity.go:150,156; kernelmodel.go:1219), and the core must forward all of them to today's core:
  - admissionReserver
  - WindowRings
  - stageMemorist
  - verifiedDrafter
  - DecodeTotaler
  - flopper
  - evidencer
  - RecordSelected
  Without that, KV budgeting refuses, and adaptive spec decode silently gets nil.
2 major layered.go:124 — no DecodeBounds(), so totals.go:18 hands every decoder in Reqs. O(1) holds only in the benchmark.
3 blocker op/op.go:37-40 — Padded = max(Tokens, PadTokens) is wrong. PadTokens is an extra count; Batch.PaddedTokens() = Tokens()+PadTokens.
4 major op/op.go:21-32 — Shape drops fields: GroupTokens (DP-attention MoE), DraftPaddedTokens, SkipDrafts, TailFrom, TailPadTokens, SMBudget, DecodeThreshold. The memo key must include the ones each layer reads.
5 major layered.go:160 — only Plan.Layers is walked; DraftLayers, Microbatch, Plan.Stages and Launches are ignored. Spec decode is silently underpriced. Price them, or refuse naming the layer.
6 blocker op/op.go:49-53 — Problem carries no KernelImpl, so every launch inherits its layer's row. Rotary, KV write and norm can't resolve to their own kernel_impls row (§2.5.2).
7 major dispatch/dispatch.go:11,81 — Choose has no facts, Coster, Pricer or θ, so the §2.4 argmin over candidates can't be implemented.
8 major dispatch/dispatch.go:46-53, layered.go:70,112 — GraphMode duplicates plan.Launch/GraphPolicy. Ctx is fixed per core rather than per step: with FULL_AND_PIECEWISE, mixed steps get decode's choices. choiceKey must include the mode.
9 major layered.go:177-181 — each LoweredLayer is its own segment, and the host term overlaps only its own primitive, giving Σ max(dev_l, host_l). Round 3 used step-wide max(G, H+chain). Async launch-ahead is overpriced, and TBO, DeepEP and shared-expert overlap across primitives can't be expressed. Segments must come from plan structure (stages, overlap groups).
10 major motif/motif.go:59-61 — Coster gets only the chip: no fabric, no plan.Collective (group size, CrossesNodes), no NVLS.
11 major — MoE draws: StepTime has no named stream. A draw inside it depends on call count (the engine prices each batch twice), which breaks INV-6 and memo transparency. Draws must come from inputs (Batch), not from pricing.
12 major facts/facts.go:24-30 — the key omits Library and Variant (BLIS's VAL-8 key uses them). An empty CodeHash is allowed (plan.go:430), so unidentified rows collide. Arch is "9.0" where rows use "sm_90a"/"sm_100a".
13 major layered.go:129-147 — only per-pricer memo.Cache is used. Clone empties it, and Table/Frozen are unused, contrary to §6 (shared across clones and DP ranks).
14 minor layered.go:197-199 — non-token problems redo dispatch and a facts lookup over three strings every step.
15 minor compose/compose.go:165-196 — maps allocated and keyed by string per step; no StepTimeInto equivalent.
16 major theta/theta.go:318-338 — reimplements coefficient.Scope.Admits/Select with exact-case contains, so a hardware: [H200] entry is missed.
17 minor theta/theta.go:344 — theta.Load is a second loader beside dataset.Registry.Layered, bypassing --registry-overlay and the data in use.
18 major theta/theta.go:283-286 — Trust is the worst rank over all terms rather than over the terms used. Every H200 step reports rank 7 because l2bw, pcie_bw and pcie_alpha are assumed.
19 minor coefficients/layered/h200-r11a.yaml:5-6 — stale header about the embedded registry.
20 major architecture_test.go:203,226-248 — P1 checks only ValueSpec names and six literals, so `x := 8e-6` or `Term{Price: 5e-6}` pass. The L6 plan fields aren't covered, and unit conversions need an explicit, allowed, named-units mechanism.
21 major layered_test.go:211-222 — memo transparency compares a build with itself, never on vs off. Stand-in problems depend only on Padded, so an incomplete key can't fail. The §2.5.3 perturbation test is missing.
22 minor layered_test.go:248-257 — the two DecodeTotals are identical. Reqs vs totals is untested.
23 minor composer_parity_test.go:47-50 — the parity test is tautological (lanes then max). Replace it with a real one.
24 minor memo/memo.go:75-78 — Frozen panics outside its domain only with memos on.
25 minor layered.go:230 — append(Base.Provenance(), …) aliases today's k.origins (kernel.go:2144), a race across clones.
Also: TestMissingLayersAreRefused never drops Costs (L3).
R10: OK. grouping.go returns nil instead of k on error, and all callers discard it. The embedded layered θ is kept out of Sets.
