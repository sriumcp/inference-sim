# Held-out set U: public single-server InferenceX runs that no version of this work has used (metadata only)

Sealed 2026-12-25, before any of these speeds was read. The run list came from the history endpoint with its metrics dropped in memory. From
each record only the settings and engine arguments of `/api/v1/reproduce?id=` were stored, and from the server logs of speculative runs only the
acceptance lengths. `cells_u.yaml`, written by `make_cells_bw.py`: 679 setups, 679 records (the newest record of each setup), on H200, B200 and B300.

- 562 speculative runs with a draft layer built into the model: DeepSeek-R1 and GLM-5 on SGLang v0.5.8 to v0.5.19, DeepSeek-V4-Pro on vLLM v0.20.0 to v0.25.1.
  The source-derived path does not lower these drafters yet. They are to be lowered from source, before the speeds are read. (6 Qwen3.5 runs of the kind already lowered are counted here too.)
- 117 others: DeepSeek-V4-Pro and Kimi-K2.5 on three vLLM nightlies, MiniMax-M2.5 on vLLM v0.22.0.

**Left out, from settings alone.** 191 SGLang runs whose image is a commit and not a release; 145 DeepSeek-R1 runs on SGLang v0.5.5 to v0.5.7 whose
records state no engine arguments; 106 speculative runs whose log states no acceptance length. Before these counts: images that are private or special builds,
gpt-oss-120b on vLLM v0.11.2 (no arguments stated), and DeepSeek-V4.1-Flash, which stays sealed.

**Rules.** Those of SEAL_R5_P.md. Settings may be corrected and missing kernels lowered from source until the freeze; no constant may be fitted to these runs. The code
version, the predictions' hashes, the claims and the expected errors (PREREG4.md, amendment UU) are pushed before the speeds are read, and the speeds are read once.
