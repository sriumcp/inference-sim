# How much acceptance differs between requests

`spread.py` reads the accept statistics that a server logs while it runs and returns, for each model, the
coefficient of variation over requests of the verifies that one output token takes. `cmd/score_accept_spread.go`
holds the results. No measured speed is read.

    python3 -I spread.py index.json logs/

`index.json` lists `{"record", "engine", "model", "concurrency", "output_tokens", "range_ratio", "accept_length"}` for
each run and `logs/<record>.json.gz` is its public InferenceX server log. The logs are third-party data and are not kept
here.

A log line covers a window of the run. vLLM states the window's accepted and drafted tokens; SGLang states the accept
length of 40 passes (of one pass in some runs), and lines are joined up to about one request's worth of tokens. If a
window covers `n` requests' worth of independent text, the variance of the window means times `n` is the variance over
requests. With `p` request lengths of text in each of `c` slots, `n = c / g(p)`, with `g(p) = 1 - p/3` up to one length and
`(p - 1/3)/p^2` past it, the mean of the sum of squared shares when the windows fall anywhere on the requests. Runs of at
most 8 requests at once are used: with more, a window holds a small part of each request.

| Model | Runs | Windows | Spread |
|---|---|---|---|
| DeepSeek-R1-0528 (SGLang) | 6 | 54 | 0.186 |
| DeepSeek-V4-Pro (vLLM and SGLang) | 141 | 1,374 | 0.179 |
| GLM-5 (SGLang) | 4 | 36 | 0.104 |
| MiniMax-M3 (vLLM) | 19 | 125 | 0.236 |
| Qwen3.5-397B (SGLang) | 26 | 240 | 0.087 |

DeepSeek-V4-Pro on vLLM and on SGLang agree (0.17 to 0.19 and 0.20). A check that took no part: the ratio of the 99th
percentile to the median time per token in the public records orders the models the same way.
