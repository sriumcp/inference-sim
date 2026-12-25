# Held-out set V: public runs published after most of this work, and the runs still to be published (metadata only)

Listed 2026-12-25 from setup fields alone. The survey's scripts dropped every measured speed in memory; none was shown, stored or summarized.

- **V1.** 164 rows of vLLM's nightly benchmark (ci.vllm.ai), 11 to 24 December 2026, random prompts of 8,192 tokens and 1,024 output tokens: 111 cells of seven setups. H200: gpt-oss-120b TP4,
  MiniMax-M2.5 TP4, Kimi-K2.5 TP8, Qwen3.5-397B FP8 TP8, gemma-4-31B FP8 TP1. B200: gpt-oss-120b TP1, MiniMax-M3 NVFP4 TP2. All seven were opened in round 4 on builds up to a7969e71. They are new runs of known setups.
  The H200 recipes state three repetitions and 128 warm-up requests; the B200 recipes state neither, so a row there is one run on a server that has just started.
- **V2.** 56 agentic InferenceX records of GLM-5.3-Flash on SGLang v0.5.22, 5 and 6 November 2026 (ids 447271 to 447532), without KV offload. 24 repeat a scenario of set D, 25 differ from one only in
  recurrent-cache flags left at their defaults, and 7 (B300, fp8, TP8) have no set D scenario. The scenarios state the release v0.5.22 and checkpoint level 3, as that release's source requires.
- **V3.** Every run that the same search finds later. Each day's batch is listed, predicted and pushed before its speeds are read, and read once. Runs made before the frozen commit and runs made after it are reported apart.

**Left out, from settings alone.** 180 nightly rows whose setup Tripod refuses, and InferenceX agentic records whose launch command, client command, forced acceptance length or draft model is not published, or
that use several hosts. DeepSeek-V4.1-Flash on vLLM v0.35.0 stays sealed.

**Rules.** Those of SEAL_R5_P.md. The code version, the predictions' hashes, the claims and the expected errors (PREREG4.md, amendment UU) are pushed before the speeds are read.
