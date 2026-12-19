# Layered core basis: Layers 6 and 7, and what the core reads

Growth rule: DESIGN_R4 §2.2. A plan field the core reads is added to `plan.PoolPlan`
additively, under the experimental-contract rule, with the R10 byte-gate check. The
architecture test (rule c) checks by type that no plan field the core reads holds a time.

- L6 (engine lowering, existing), read: `Layers[]` and `DraftLayers[]` (`Layer`, `Stage`,
  `Primitive`, `KernelImpl` with a non-empty `CodeHash`, `Shape`, `Collective`), `Stages`
  (stage spans, checked against the layers), `Graphs` (decode and other launch, capture
  ceiling: the launch of each step), `Drafts.Chain`/adaptive verification, `Microbatch`,
  `Launches` (per-token-count launch changes). A plan feature whose operators (L5) do not
  declare it in `Features` is refused naming layer 5. Not yet read: `InFlight` host actions
  (the update channel has no producer until W4 adds them, additively).
- Step inputs: every `kernel.Batch` field (`Reqs`, `DecodeThreshold`, `SMBudget`, `PadTokens`,
  `GroupTokens`, `ExpertRankTokens`, `DraftPaddedTokens`, `SkipDrafts`, `TailFrom`,
  `TailPadTokens`, `Decodes`), each into exactly the memo keys that read it (reflection test).
  `ExpertRankTokens` (added) is the MoE draw: drawn upstream from a named stream; the core
  never draws.
- L7 (model, existing): `catalog/models/*/graph.yaml`, through L6 only.
- Selection: `deployment.Pricing` (`pricing: {core: standard | layered}`, default standard).
  θ comes from `dataset.Registry.Layered` (`load.Data.LayeredSets`), only for a layered pool.
- Wrapper `latencykernel.Layered`: today's `*Kernel` embedded, so every optional interface an
  engine asserts is answered verbatim (checked against `engines/*` by go/types); `StepTime`
  and `StepTimeInto` are the layered core's; `DecodeBounds` is today's then the core's.
- Not step time (DESIGN_R4 §5): today's core's methods, called unchanged.
