# Lowering-source audit (requirement, recorded 2026-12-18; to run after round 1)

A lowering is only as good as the code it reads. Round 1 found lowerings that read the wrong
source for the data they price:
- vLLM 0.19 "marlin" MoE rows were timed by an older aiconfigurator collector that calls
  fused_experts directly (moe_wna16 CUDA / Triton dequant), not FusedMoE -> Marlin.
- wideep MLA rows: the collector was missing from the AISimulate tree; recovered upstream
  (ai-dynamo/aiconfigurator@ced205af09) -> eager prefill, graph decode, KV really bf16.
- FA4 v0.30 decode: produced by collector commit ee219cc6, not in our clone; unverified.
- dsv41 rows: dev collection, unaudited runner.
- several collections (SGLang 0.5.21, TRT-LLM rc29, KDA preview builds) lowered from serving
  code because their collector version is absent.

Audit to run on every lowered (table, kernel_source, collection) before results are trusted:
1. Data provenance: the collector file@commit that produced the rows (AISimulate history,
   parquet metadata, upstream repos), and what its timed region contains.
2. Runtime identity: the engine / library versions actually installed when measured (wheel pins,
   container tags, torch/Triton/CUDA/cuBLAS), not the engine tag alone.
3. Path identity: the dispatch the timed call takes at those versions (config defaults, env vars,
   compile mode, autotune on/off), traced from the collector's call to the kernels launched.
4. Citation match: every cite in the lowering points at the same commits as 1-3; mismatches are
   failures, not warnings.
5. Unverifiable rows are labelled (guessed=1 plus a reason) and scored separately.
Output: a per-family provenance table (collector@commit, versions, path, lowering cite commit,
verdict). A family that fails is excluded from fitting until fixed.
