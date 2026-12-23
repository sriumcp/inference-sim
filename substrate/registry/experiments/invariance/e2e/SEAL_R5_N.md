# Held-out set N: public InferenceX runs no earlier set used (metadata only)

Sealed 2026-12-23. **No measured value of any of these records was opened.** The history endpoint returns metrics with identities; the
metrics field was dropped in memory, and only the configuration and engine arguments of `/api/v1/reproduce?id=` were stored.
`cells_n.yaml`: 432 records, 383 cells, written by `make_cells_bw.py` (settings only).

**Which runs.** Single server, no speculation, single turn, not in any earlier set, on an official release or nightly image:
MiniMax-M3 on B200 and B300 (vLLM nightlies of 2026-06 and 2026-07; 8-bit and 4-bit), GLM-5 4-bit, Qwen3.5-397B in BF16 and 4-bit on
B200 and B300, and Qwen3.5 8-bit on H100 (SGLang v0.5.12 to v0.5.19). MiniMax-M3 on H200 is development data.
**Left out, from settings alone:** 379 records on the image `vllm-openai:minimax-m3`. It is an engine build that is not in vLLM's
repository (derived_settings.yaml), so BLIS cannot run the same engine; also one-off images, forced Marlin backends, older SGLang.

**Rules.** Those of SEAL_R5_BW.md 1, 4 and 5. Opened once, after the predictions' hashes are committed. Claims are in amendment BB.
