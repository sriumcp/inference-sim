# How much acceptance differs between requests

`spread.py` reads the accept statistics that a server logs while it runs and returns, for each model, the
coefficient of variation over requests of the verifies that one output token takes. `cmd/score_accept_spread.go`
holds the results. It reads no measured speed.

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

DeepSeek-V4-Pro on vLLM and on SGLang agree (0.17 to 0.19 and 0.20).

## The check, and DeepSeek-R1

The public records give the median and the 99th percentile of the time per token over a run's requests. In a log-normal
spread `s` their ratio is about `exp(2.3 s)`, plus what queueing adds. The ratios are 1.6 to 1.8 for MiniMax-M3, 1.78 for
DeepSeek-V4-Pro, 1.25 for GLM-5 and 1.20 for Qwen3.5, near what the spreads above imply (1.7, 1.5, 1.27, 1.22). For
DeepSeek-R1 the logs imply 1.53, but the ratio is 1.16 on its runs of 3 to 8 clients. Its windows do not vary less with
8 clients than with 4 (6.0 and 6.6%), as independent requests would: there are only 6 runs, all of the same prompts in the
same order. DeepSeek-R1 therefore takes 0.07, the spread that its percentiles imply. This value reads a ratio of
percentiles within a run and no level of any speed. With 0.186 in its place, first tokens of 26 of its runs came out 17%
too short, and 7% with 0.07; we had seen the former when we made the check.
