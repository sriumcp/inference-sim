# Held-out set P: every remaining public single-server InferenceX run the simulator can express (metadata only)

Sealed 2026-12-24. **No measured speed of any of these records was read before the predictions were frozen.** The run list came from the
history endpoint with its metrics field dropped in memory. From each record only the settings of `/api/v1/reproduce?id=` were stored, and
from the server logs of speculative runs only the acceptance lengths and the lines that name a kernel backend. `cells_p.yaml`, written by
`make_cells_bw.py`: 2,107 setups, 2,238 records, 8 model families in 16 checkpoints, H100, H200, B200 and B300, vLLM v0.15.1 to v0.25.1 and
three nightlies, SGLang v0.5.9 to v0.5.22, 1 to 8,192 concurrent requests, 564 of them with speculative decoding.

**Left out, from settings alone.** 606 records of gpt-oss-120b on vLLM v0.11.2 and v0.13.0 (the record does not state the engine's
arguments), 41 whose checkpoint is not stated, 8 labelled speculative but launched without it, 8 named by a coefficient file, 19
speculative ones whose log states no acceptance length, and runs of private engine builds (`vllm-openai:minimax-m3*`).

**Set aside.** 16 setups (DeepSeek-R1 4-bit v2 on B200, SGLang v0.5.12) repeat setups of cells_bw.yaml that were opened before. Their
records are new, but the claims count only the other 2,091.

**Rules.** Those of SEAL_R5_BW.md 1, 4 and 5. Every setup is run first; a refusal counts as a refusal and is listed. The code version, the
predictions' hashes, the claims and the expected errors (PREREG4.md, amendment RR) are pushed before the speeds are read, and the speeds
are read once. A change made afterwards is reported as "after opening", with whether anything was refitted.
