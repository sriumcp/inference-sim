Catalog overlay for the InferenceX random-token workload (`--catalog-overlay`): gpt-oss-120b's graph with
`routing_spread: 0.2` on both experts nodes, measured by `e2e/routing_spread.py` and `routing_spread_fit.py` (Amendment V).
Weights: huggingface.co/openai/gpt-oss-120b. 16 sequences, 256 prompt tokens, 192 continuation tokens, 36 layers:
a step of 16 continuation tokens touches 29.9 experts of 128 on average (uniform: 51.0). Implementation check: the median
loss on repetitive continuations is 0.1 nats per token.
