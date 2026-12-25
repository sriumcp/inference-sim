# Held-out set W: every other public fixed-length InferenceX run on NVIDIA GPUs that no version of this work has scored (metadata only)

Listed 2026-12-25 from setup fields alone; the measured speeds were dropped in memory and none was stored or shown. 2,211 setups on H100, H200, B200, B300 and RTX PRO 6000: 606 on SGLang and 1,605 on vLLM, 526 of them
with a draft model. Models: gpt-oss-120b (486), MiniMax-M3 (791), DeepSeek-V4-Pro (244), Llama 3.3 70B (225), DeepSeek-R1 (179), Qwen3.5 (154), GLM-5 (132).

These are the runs earlier sets left out because their image is a commit, a private or a special build, or their record states no server arguments. What the record lacks is taken from public sources only:
- the server arguments from InferenceX's launch script at the run's commit;
- the engine release: an image without a release number is simulated as the nearest release, so its predictions carry that approximation.

**Left out, from settings alone.** 180 speculative runs whose log states no acceptance length, and 12 split over several servers behind llm-d.

**Rules.** Those of SEAL_R5_P.md. Settings may be corrected and missing kernels lowered from source until the freeze; no constant may be fitted to these runs. The predictions' hashes, the claims and the expected
errors (PREREG4.md, amendment WW) are pushed before the speeds are read, and the speeds are read once.
