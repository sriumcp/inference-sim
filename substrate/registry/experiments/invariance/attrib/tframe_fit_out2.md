fit objective (mean |log ITL ratio| on the fit set): {2.9565130727421596: 0.5836, 2.0: 0.3802, 1.5: 0.2547, 1.25: 0.1856, 1.0: 0.1112, 0.75: 0.0309, 0.5: 0.0564, 0.25: 0.152, 0.1: 0.2141}
best t_frame on the grid: 0.75 us

| group | n | metric | today | layered before | layered after (t_frame = 0.75) | delta pp | pass |
|---|---|---|---|---|---|---|---|
| FIT | 3 | median_ttft_ms | 32.4% | 29.0% (-29.0) | 32.0% (-32.0) | +3.0 | yes |
| FIT | 3 | median_itl_ms | 6.9% | 79.3% (+79.3) | 3.2% (+3.2) | -76.1 | yes |
| FIT | 3 | median_tpot_ms | 5.7% | 76.3% (+76.3) | 2.1% (+2.1) | -74.2 | yes |
| FIT | 3 | output_tput_per_gpu | 3.5% | 42.0% (-42.0) | 1.6% (-0.4) | -40.4 | yes |
| H1 MiniMax v0.21.0 | 4 | median_ttft_ms | 27.7% | 28.0% (-28.0) | 29.3% (-29.3) | +1.4 | NO |
| H1 MiniMax v0.21.0 | 4 | median_itl_ms | 10.5% | 35.0% (+35.0) | 6.4% (-2.8) | -28.6 | yes |
| H1 MiniMax v0.21.0 | 4 | median_tpot_ms | 10.8% | 34.7% (+27.9) | 12.2% (-6.1) | -22.5 | yes |
| H1 MiniMax v0.21.0 | 4 | output_tput_per_gpu | 8.8% | 23.7% (-15.9) | 12.2% (+10.2) | -11.6 | yes |
| H2 MiniMax v0.22.0 rest | 5 | median_ttft_ms | 27.6% | 29.0% (-29.0) | 25.6% (-25.6) | -3.4 | yes |
| H2 MiniMax v0.22.0 rest | 5 | median_itl_ms | 18.7% | 12.1% (+9.6) | 15.4% (-0.3) | +3.3 | NO |
| H2 MiniMax v0.22.0 rest | 5 | median_tpot_ms | 19.9% | 10.8% (-6.4) | 16.8% (-12.4) | +6.0 | NO |
| H2 MiniMax v0.22.0 rest | 5 | output_tput_per_gpu | 18.1% | 12.7% (+1.2) | 14.1% (+11.2) | +1.4 | NO |
| H3 gpt-oss | 43 | median_ttft_ms | 16.7% | 15.3% (-8.6) | 15.3% (-8.6) | +0.0 | yes |
| H3 gpt-oss | 43 | median_itl_ms | 12.1% | 21.1% (+19.3) | 21.1% (+19.3) | +0.0 | yes |
| H3 gpt-oss | 43 | median_tpot_ms | 10.1% | 16.2% (+14.7) | 16.2% (+14.7) | -0.0 | yes |
| H3 gpt-oss | 43 | output_tput_per_gpu | 15.9% | 15.4% (-6.7) | 15.4% (-6.7) | -0.0 | yes |

held-out pass: False; plausibility [0.05, 2.0] us and < t_pyop: True
