Catalog overlay for the InferenceX random-token workload (`--catalog-overlay`): gpt-oss-120b's graph with
`routing_spread: 0.33` on both experts nodes, measured by `e2e/routing_spread.py` and `e2e/routing_spread_fit.py` (Amendment LL,
which replaces Amendment V's 0.2: that measurement ran a wrong forward pass). Weights: huggingface.co/openai/gpt-oss-120b.
16 sequences, 256 prompt tokens, 192 continuation tokens written by gpt-oss-20b, 36 layers: a step of 16 continuation tokens
touches 34.5 experts of 128 on average (uniform: 51.0). On ConfigIQ's sampled answers the value is 0.57.
Checks: the script on gpt-oss-20b picks llama.cpp's greedy token at 98.3% of 3,072 positions, and on gpt-oss-120b it gives
transformers' published reference output (tests/fixtures/gpt_oss/integration_tests.json) at every position after the prompt.
