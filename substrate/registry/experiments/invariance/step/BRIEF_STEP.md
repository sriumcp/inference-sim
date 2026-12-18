# Brief: step-level (FPM) composition, development set only

Read first: ../GATES.md amendments 5 and 6 (the FPM split: ONLY MiniMax-M2.7 vLLM 0.25.1 rows may
be opened; every other FPM cell is SEALED, do not open, list or summarise them), ../breadth/SCHEMA.md,
../breadth/launch.py, ../breadth/BRIEF.md (rules, paths), ../AUDIT.md (lower from the code that
produced the data).
Data: ~/.cache/blis-invariance/datasets/fpm/data/MiniMaxAI--MiniMax-M2.7/h200-sxm/vllm/0.25.1/<mode>/
  (fpm/fpm_forward_perf.parquet, manifest.json, measurements/ provenance) and
  ~/.cache/blis-invariance/datasets/fpm/data/history/MiniMaxAI--MiniMax-M2.7/ (re-measurements).
Python: ~/.cache/blis-invariance/venv/bin/python. AISimulate source (the FPM collector, its model
templates, and aisimulate's own forward-pass composition): ~/.cache/blis-invariance/aisim-src/repo.
vLLM source: ~/.cache/blis-invariance/src-vllm (git show v0.25.1:<path>). BLIS's own lowering of
this model: substrate/catalog/models/minimax-m2.7/graph.yaml and engines/vllm (plan.PoolPlan),
engines/vllm/kerneltests/cmd/bandprobe (prices FPM-style grids with today's registry).

Goal: predict every development FPM row's latency_ms from the per-op launch lowerings already in
../breadth/lower_*.py and the shared evaluator, with coefficients FROZEN from a kernel-level fit.
1. What one FPM row times (from the FPM collector code @ the commit in the row's provenance): the
   timed region (whole forward incl. sampler? CUDA graph or eager? batch composition semantics,
   partition_policy, kv_seed_regime), and which parallel mode means what (pure-tp, tep, dep).
2. The op sequence of one MiniMax-M2.7 forward step on vLLM 0.25.1 for each mode: per layer and
   per op (GEMMs with exact shapes after TP/EP sharding, attention kind and backend, MoE backend
   and EP routing, norms, rope, quant, all-reduce/all-gather/all-to-all with sizes, embedding,
   lm_head/sampler), what is fused, what runs on side streams, what overlaps. Cite vLLM 0.25.1
   source and the row columns (attention_backend, moe_backend, quant modes). Cross-check against
   BLIS's plan for this model and against aisimulate's composition; report disagreements.
3. Write step/compose.py: rows -> one launch frame for the whole step, built by calling the
   breadth lowering functions on synthetic per-op rows (same columns those tables use), plus any
   step-only launches; a row's per-layer ops are repeated per layer (or priced once and scaled,
   if launch.row_time allows; prefer exactness). Mark guessed structure (guessed=1).
4. Write step/run_step.py: load dev rows, compose, price with a theta JSON
   (default ../breadth/results/breadth-h200_sxm-r1-nocomm.json waves theta), report per
   (mode, workload_kind): n, median and p90 |rel err|, signed bias; the step floor from history
   re-measurements per GATES amendment 6. Do not fit anything yet.
Rules: cite source for every structural choice; do not tune to data; never open sealed cells.
Final reply under 300 words: what one row times, the op inventory per mode, the first error table,
and the biggest structural unknowns.
