## Scored medians (before)
- IX TTFT: 34.1% (n=102)
- IX ITL: 9.6% (n=102)
- IX TPOT: 13.6% (n=102)
- IX tput: 16.0% (n=102)
- CI TTFT: 50.5% (n=17)
- CI ITL: 15.3% (n=17)
- CI TPOT: 9.9% (n=17)
- CI tput: 40.5% (n=17)

## Step-kind signatures by family (before)
| family | n | TTFT hook/meas (c<=4) | ITL err (c<=4) | TPOT-ITL err | TTFT err hook | TTFT err BLIS |
|---|---|---|---|---|---|---|
| deepseek-v4-pro 0.21.0 tp8 | 9 | 1.04 | -0.01 | -0.02 | +0.05 | -0.09 |
| deepseek-v4-pro 0.25.1 tp8 | 3 | 0.40 | +0.07 | -0.08 | -0.60 | -0.08 |
| gemma-4-31b-it-fp8-dynamic 0.35.0 tp1 | 5 | - | - | +0.02 | -0.51 | -0.46 |
| gpt-oss-120b 0.20.2 tp1 | 5 | 0.58 | -0.13 | -0.12 | -0.43 | -0.06 |
| gpt-oss-120b 0.20.2 tp2 | 5 | 0.66 | -0.14 | -0.04 | -0.35 | -0.03 |
| gpt-oss-120b 0.20.2 tp4 | 1 | - | - | +0.00 | -0.74 | -0.62 |
| gpt-oss-120b 0.20.2 tp8 | 3 | - | - | -0.02 | +0.02 | +0.03 |
| gpt-oss-120b 0.21.0 tp1 | 5 | 0.70 | -0.13 | -0.15 | -0.45 | -0.02 |
| gpt-oss-120b 0.21.0 tp2 | 2 | 0.54 | -0.13 | -0.06 | -0.46 | -0.09 |
| gpt-oss-120b 0.21.0 tp4 | 6 | 0.74 | -0.12 | -0.03 | -0.33 | -0.06 |
| gpt-oss-120b 0.22.0 tp1 | 2 | 0.67 | -0.14 | -0.13 | -0.34 | +0.13 |
| gpt-oss-120b 0.22.0 tp2 | 4 | - | - | -0.06 | -0.33 | -0.03 |
| gpt-oss-120b 0.22.0 tp4 | 7 | 0.75 | -0.13 | -0.05 | -0.39 | -0.10 |
| gpt-oss-120b 0.22.0 tp8 | 3 | 0.78 | -0.13 | -0.01 | -0.34 | -0.15 |
| gpt-oss-120b 0.35.0 tp4 | 4 | - | - | -0.01 | -0.50 | -0.33 |
| kimi-k2.5 0.20.2 tp8 | 2 | - | - | -0.08 | -0.12 | -0.01 |
| kimi-k2.5 0.21.0 tp8 | 3 | - | - | -0.06 | -0.23 | -0.17 |
| kimi-k2.5 0.22.0 tp8 | 2 | 0.85 | +0.15 | -0.06 | -0.14 | -0.05 |
| kimi-k2.5 0.35.0 tp8 | 4 | - | - | +0.07 | -0.23 | -0.15 |
| minimax-m2.5 0.20.2 tp8 | 4 | - | - | -0.05 | -0.22 | -0.27 |
| minimax-m2.5 0.21.0 tp4 | 4 | 0.77 | +0.70 | -0.08 | -0.23 | -0.33 |
| minimax-m2.5 0.21.0 tp8 | 2 | - | - | -0.05 | -0.17 | -0.19 |
| minimax-m2.5 0.22.0 tp4 | 8 | 0.75 | +0.78 | -0.10 | -0.25 | -0.31 |
| minimax-m3-mxfp8 minima tp4 | 7 | 0.56 | -0.02 | -0.09 | -0.34 | -0.02 |
| minimax-m3-mxfp8 minima tp8 | 15 | 0.51 | -0.10 | -0.09 | -0.48 | -0.29 |
| qwen3.5-397b-a17b-fp8 0.35.0 tp8 | 4 | - | - | -0.16 | -0.98 | -0.98 |

## Mechanisms: counterfactual gains
| mechanism | layer | owner | cells | share of sum |err| (ideal: all of it removed) | rerun (median |err| %, before->after) |
|---|---|---|---|---|---|
| A1 config not forwarded (MoE backend: gpt-oss Marlin MXFP4, M3 Marlin MxFp8) | L6 config (harness) | W6a | 65 (IX) | IX TTFT 76%, IX ITL 43%, IX TPOT 57%, IX tput 72% | IX TTFT 34.1->16.8; IX ITL 9.6->15.0; IX tput 16.0->12.0 |
| A2 PIECEWISE decode host over-counted (MiniMax-M2.5 TP4) | L6 host counts (recipe) | layered core | 12 (IX) | IX ITL 31%, IX TPOT 25%, IX tput 13% | - |
| A3 eager (compile-off) prefill host not counted (DSV4 v0.25.1) | L6 host counts (recipe) | layered core | 3 (IX) | IX TTFT 5%, IX ITL 7%, IX TPOT 5%, IX tput 7% | - |
| A4 M3 prefill kernels (guessed MoE/MSA lowerings), after A1 | L3/L4 kernel | layered core | 22 (IX) | IX TTFT 29% | - |
| A5 TP8 MLA/EP decode over-priced (Kimi-K2.5, DSV4 v0.21 c>=4) | L3/L4 kernel (or comm) | layered core | 14 (IX) | IX ITL 15%, IX TPOT 11%, IX tput 7% | - |
| A6 run artifacts: both pricers miss TTFT by >70% (queue in the run, not in either model) | client/run (d) | data (PREREG) | 8 (CI/IX) | IX TTFT 11%, IX tput 13%, CI TTFT 42%, CI tput 51% | - |
| A7 Gemma-4 long-context decode at B=128 under-priced (vLLM CI) | L3/L4 kernel (attention) | layered core | 5 (CI) | CI ITL 62%, CI TPOT 62%, CI tput 45%, CI TTFT 27% | - |
| A8 MiniMax-M2.5 TTFT low in both pricers (fixed prefill-side gap) | L6 host / scheduling (open) | open | 18 (IX) | IX TTFT 12% | - |

## Step-kind signatures by family (after)
| family | n | TTFT hook/meas (c<=4) | ITL err (c<=4) | TPOT-ITL err | TTFT err hook | TTFT err BLIS |
|---|---|---|---|---|---|---|
| deepseek-v4-pro 0.21.0 tp8 | 9 | 1.04 | -0.01 | -0.02 | +0.05 | -0.09 |
| deepseek-v4-pro 0.25.1 tp8 | 3 | 0.40 | +0.07 | -0.08 | -0.60 | -0.08 |
| gemma-4-31b-it-fp8-dynamic 0.35.0 tp1 | 5 | - | - | +0.02 | -0.51 | -0.46 |
| gpt-oss-120b 0.20.2 tp1 | 5 | 1.01 | +0.17 | -0.05 | +0.01 | -0.06 |
| gpt-oss-120b 0.20.2 tp2 | 5 | 1.04 | +0.15 | -0.01 | +0.00 | -0.03 |
| gpt-oss-120b 0.20.2 tp4 | 1 | - | - | +0.05 | -0.62 | -0.62 |
| gpt-oss-120b 0.20.2 tp8 | 3 | - | - | -0.02 | +0.16 | +0.03 |
| gpt-oss-120b 0.21.0 tp1 | 5 | 1.10 | +0.17 | -0.10 | +0.06 | -0.02 |
| gpt-oss-120b 0.21.0 tp2 | 2 | 0.93 | +0.15 | -0.02 | -0.06 | -0.09 |
| gpt-oss-120b 0.21.0 tp4 | 6 | 0.99 | +0.06 | -0.02 | -0.00 | -0.06 |
| gpt-oss-120b 0.22.0 tp1 | 2 | 1.04 | +0.17 | -0.09 | +0.06 | +0.13 |
| gpt-oss-120b 0.22.0 tp2 | 4 | - | - | -0.05 | +0.01 | -0.03 |
| gpt-oss-120b 0.22.0 tp4 | 7 | 1.00 | +0.05 | -0.03 | -0.09 | -0.10 |
| gpt-oss-120b 0.22.0 tp8 | 3 | 0.95 | +0.02 | -0.00 | -0.14 | -0.15 |
| gpt-oss-120b 0.35.0 tp4 | 4 | - | - | -0.01 | -0.50 | -0.33 |
| kimi-k2.5 0.20.2 tp8 | 2 | - | - | -0.08 | -0.12 | -0.01 |
| kimi-k2.5 0.21.0 tp8 | 3 | - | - | -0.06 | -0.23 | -0.17 |
| kimi-k2.5 0.22.0 tp8 | 2 | 0.85 | +0.15 | -0.06 | -0.14 | -0.05 |
| kimi-k2.5 0.35.0 tp8 | 4 | - | - | +0.07 | -0.23 | -0.15 |
| minimax-m2.5 0.20.2 tp8 | 4 | - | - | -0.04 | -0.22 | -0.27 |
| minimax-m2.5 0.21.0 tp4 | 4 | 0.85 | +0.69 | -0.06 | -0.15 | -0.33 |
| minimax-m2.5 0.21.0 tp8 | 2 | - | - | -0.05 | -0.16 | -0.19 |
| minimax-m2.5 0.22.0 tp4 | 8 | 0.74 | +0.78 | -0.07 | -0.24 | -0.31 |
| minimax-m3-mxfp8 minima tp4 | 7 | 0.65 | +0.08 | -0.08 | -0.33 | -0.02 |
| minimax-m3-mxfp8 minima tp8 | 15 | 0.55 | -0.05 | -0.07 | -0.42 | -0.29 |
| qwen3.5-397b-a17b-fp8 0.35.0 tp8 | 4 | - | - | -0.16 | -0.98 | -0.98 |
