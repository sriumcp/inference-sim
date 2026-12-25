# BLIS bugs found while building round 5

Each is fixed on this branch unless it says open. Text is ready to file as issues. Base: `exp/r5-int`.

| # | Where | What was wrong | Effect | Status |
|---|---|---|---|---|
| 1 | SGLang prefix cache | A tree with recurrent state does not use EAGLE bigram keys; BLIS used them, so states were lost between turns | first token of hybrid models (Qwen3.5, GLM-5.3-Flash) far off in agentic runs | fixed, 425c64bc |
| 2 | SGLang host model | Tokenizer passes differ by release: two serial passes up to v0.5.21, one in v0.5.22, cached per message from v0.5.23; BLIS had one rule | agentic first token | fixed, 425c64bc |
| 3 | SGLang hybrid cache | Before v1.0.0 state is checkpointed at every chunk; v1.0.0 changed the default level to 2 | prefix hits of hybrid models | fixed, 425c64bc |
| 4 | SGLang scheduler | Under `extra_buffer_lazy` a request releases its state lock before evicting for a slot; BLIS panicked | crash | fixed, acf7ba5e |
| 5 | Kernel, expert parallelism | A step must end with its busiest rank | steps too fast under expert parallelism | fixed, 425c64bc |
| 6 | Catalog, MoE models | Expert use was uniform; measured use is very uneven and depends on the text (gpt-oss-120b: 0.18 greedy, 0.44 sampled) | decode steps up to 40% off | fixed for gpt-oss-120b and MiniMax-M2.5; others uniform |
| 7 | vLLM MiniMax-M2 | The layer differs by release (up to 0.22.1, 0.23 to 0.25, 0.26 on) and BLIS ran one form | ITL, TPOT | fixed, 26f2521a |
| 8 | gpt-oss on Hopper without `VLLM_MXFP4_USE_MARLIN` | The `triton_kernels` expert kernel had a guessed price, about 2x too fast | ITL 20 to 40% low | fixed in the source-derived core, 02d9b939 |
| 9 | `blis score` | No timed client: GuideLLM's stop time, ramp-up and finished-requests-only counting could not be stated | ConfigIQ rows not like for like | fixed, 02d9b939 |
| 10 | Fitted core, gemma-4 | Batched decode 50 to 90% too slow on published nightly rows | ITL, throughput | open |
| 11 | Source-derived core | Synchronous scheduler (vLLM up to v0.13) was refused, and one request's scheduling was counted in framework actions, not Python frames | ITL 34% high once lowered | fixed; the asynchronous scheduler keeps the old unit (it shows only when the host is the slower side) |
| 12 | SGLang lowering | An FP8 checkpoint node with no weight type took the wrong type | wrong price; now refused | fixed, c243a644 |
| 13 | gpt-oss on Hopper, vLLM v0.18 to v0.21 | Those releases build triton_kernels v3.6.0, and v0.20 and v0.21 build the routing data twice; BLIS ran the pin's form | ITL 11 to 27% low | fixed by release, 095a7a8c; about 14% left on v0.20 |
| 14 | Fitted core, stated routing imbalance | With entry 5's fix, stating a 1.8x busiest-rank token load was faster than stating nothing: only the default counted the busiest rank's distinct experts | a stated imbalance could speed a step up | fixed: an uneven stated load without its own expert ratio gets the same estimate |
| 15 | `e2e/routing_spread.py`, gpt-oss-120b on a CPU | The experts' activation left out its factor 1.702 and attention left out its sink term, so every measured spread of gpt-oss-120b (0.18, 0.20, 0.37, 0.44) is wrong. The loss it printed (6 to 12 nats) showed it and was not acted on. MiniMax-M2.5's script is separate and its loss is normal | every gpt-oss result that uses the spread | fixed: measured again with transformers' own modules, 0.33 and 0.57 (Amendment LL) |
| 16 | `dispatch/cublas`, Blackwell | The split rule for small matrix products was recorded on Hopper and applied to Blackwell, up to 50% too slow | step times at small batch on Blackwell | fixed: Blackwell takes the general rule |
| 17 | `motif/motifs/trtattn.go` | Decode attention added its compute and its memory read, which overlap | decode on Blackwell, 20 to 30% too slow near the point where both cost the same | fixed, refitted on kernel rows |

## Tests that fail on this branch and are left failing

Both lists may only shrink, so the new entries are not added to them.

- `TestEveryCoefficientFamilyChangesSomePriceOrIsListed`: `host_issue_eager_per_kernel` is read only for prefills with no graph, which the probe does not run; `host_tokenize_per_token` moves first tokens, not step prices; `attention_prefill_rate_mla` and `attention_prefill_per_token_head_mla` are covered by the multi-head form that replaced them.
- `TestMovedEvaluatorIsBitwise`: fails at the base commit too on x86; the price bits were recorded on another processor architecture.

## Passing again

- `TestContract_AHostCostIsKeyedByCodeIdentityAndHostCPUNotByName`: Qwen3.5's 69.5 ms admission on SGLang (standard core only) is keyed by its tokenizer file, a guess, and no longer by the model's name. The reason given here before, a multimodal processor that runs on every request, was wrong: SGLang calls it only for requests with media. The cause of the 29.5 ms above the 40 ms of every request is unknown.
