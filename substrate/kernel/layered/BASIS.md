# Layered core basis: Layers 6 and 7, and what the core reads

Growth rule: DESIGN_R4 §2.2. A plan field the core reads is added to `plan.PoolPlan`
additively, under the experimental-contract rule, with the R10 byte-gate check.

- L6 (engine lowering, existing): `plan.PoolPlan.Layers[]`: `Layer`, `Stage` (pipeline stage),
  `Primitive`, `KernelImpl`, `Shape`. Not yet read: draft layers, collectives, host-action
  counts and segment structure (W4 adds the last two to `PoolPlan`).
- Step inputs (existing): `kernel.Batch` (`Reqs`, `PadTokens`, `Decodes` totals and bounds).
- L7 (model, existing): `catalog/models/*/graph.yaml`, through L6 only.
- Selection: `deployment.Pricing` (`pricing: {core: standard | layered}`, default standard).
- Not step time (DESIGN_R4 §5): today's core's methods, called unchanged.
