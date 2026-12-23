# Held-out hardware seal: InferenceX B200, B300 and SGLang on H200, end to end (metadata only)

Sealed 2026-12-23. **No measured value of any of these records was opened.** Identities were read from the public
history files with the metrics field dropped in memory; settings come from each record's launch arguments
(`/api/v1/reproduce?id=`). `cells_bw.yaml` holds all of them: 950 records, 744 cells (repeats of one configuration are
one cell), on vLLM v0.21 to v0.25 and SGLang v0.5.12 to v0.5.16.

**What it tests.** Whether one simulator, with no constant fitted to any end-to-end result of these records, predicts
other hardware, a second engine and models the H200 development cells do not contain.

**Rules.**
1. Settings may be read before opening; metric values, status lines and request rows may not.
2. vLLM v0.21.0 and SGLang v0.5.12 cells may be opened first, as a *settings check* only: a defect found there may be
   fixed only if it is a wrong launch setting or a wrong count traceable to the engine's source, never a constant. They
   are reported separately, before and after. Every later release stays sealed until the paper's freeze commit.
3. The current core is scored on all of them. The layered core is scored where its structure covers the chip (Hopper).
4. Primary number: median |relative error| of ITL, TTFT, TPOT and output throughput per GPU, by GPU, engine and model.
   A cell the simulator refuses is counted and listed, never dropped silently.
5. The host CPU of these machines is not stated by the source; host-price differences are a named limit.
