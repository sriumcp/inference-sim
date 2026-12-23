# Held-out hardware seal: InferenceX H100, end to end (metadata only)

Sealed 2026-12-23, before the end-to-end score of any layered change of 2026-12-23 was seen. **No measured value of
any of these records was opened.** The identities below were read from the public history files with the metrics
field dropped in memory. No cells file, fit, score or freeze of any round names an H100 end-to-end record; H100
appears before this only as kernel rows (AISimulate), which no fit used.

**What it tests.** The same engine releases, models and client as the H200 development cells, on a GPU for which no
constant is fitted: the H200 layered set is applied to H100 unchanged, and only the published chip facts differ
(memory bandwidth and capacity). 100 records, 88 cells.

**Rules.**
1. Opened once, at the paper's freeze, by a script committed before opening. Settings may be read before that from
   the run's launch arguments and recipe; metric values, status lines and request rows may not.
2. Three simulators are scored on the same cells: the current core, the layered core at its default, and the
   layered candidate named in the freeze commit. All three are reported whatever the outcome.
3. Primary number: the median |relative error| of ITL, TTFT, TPOT and output throughput, per core, over cells that pass the
   same like-for-like rules as the H200 cells; a cell excluded for one core is excluded for all.
4. The candidate becomes the default only if it is no worse than the layered default on every one of the four and
   better on ITL by a 95% interval of paired bootstrap over (model, release, TP) groups that excludes zero.
5. The host CPU of these machines is not stated by the source, so host-price differences are a named limit.

| Model | vLLM | Run date | TP | EP | Input tokens | concurrency:record id |
|---|---|---|---|---|---|---|
| gptoss120b | v0.20.2 | 2026-05-13 | 2 | 1 | 1024 | 4:407519, 8:407516, 16:407541, 32:407536, 64:407515 |
| gptoss120b | v0.20.2 | 2026-05-13 | 2 | 1 | 8192 | 4:407527, 8:407542, 16:407533, 32:407535, 64:407540 |
| gptoss120b | v0.20.2 | 2026-05-13 | 4 | 1 | 1024 | 4:407526, 8:407538, 16:407522, 32:407539, 64:407523 |
| gptoss120b | v0.20.2 | 2026-05-13 | 4 | 1 | 8192 | 4:407524, 8:407537, 16:407528, 32:407518, 64:407525 |
| gptoss120b | v0.20.2 | 2026-05-13 | 8 | 1 | 1024 | 4:407530, 8:407531, 16:407521, 32:407534, 64:407529 |
| gptoss120b | v0.20.2 | 2026-05-13 | 8 | 1 | 8192 | 4:407517, 8:407520, 16:407532 |
| gptoss120b | v0.21.0 | 2026-05-17 | 2 | 1 | 1024 | 4:409792, 8:409816, 16:409794, 32:409805, 64:409803 |
| gptoss120b | v0.21.0 | 2026-05-17 | 2 | 1 | 8192 | 4:409813, 8:409814, 16:409802, 32:409801, 64:409793 |
| gptoss120b | v0.21.0 | 2026-05-17 | 4 | 1 | 1024 | 4:409799, 8:409790, 16:409800, 32:409808, 64:409791 |
| gptoss120b | v0.21.0 | 2026-05-17 | 4 | 1 | 8192 | 4:409810, 8:409809, 16:409815, 32:409795, 64:409798 |
| gptoss120b | v0.21.0 | 2026-05-17 | 8 | 1 | 1024 | 4:409806, 8:409804, 16:409797, 32:409789, 64:409812 |
| gptoss120b | v0.21.0 | 2026-05-17 | 8 | 1 | 8192 | 4:409807, 8:409811, 16:409796 |
| minimaxm2.5 | v0.20.2 | 2026-05-13 | 4 | 4 | 1024 | 4:407794, 8:407792, 16:407799, 32:407796, 64:407795 |
| minimaxm2.5 | v0.20.2 | 2026-05-13 | 4 | 4 | 8192 | 4:407793, 8:407800, 16:407798, 32:407797, 64:407791 |
| minimaxm2.5 | v0.21.0 | 2026-05-17 | 4 | 4 | 1024 | 4:409907, 8:409903, 16:409908, 32:409911, 64:409909 |
| minimaxm2.5 | v0.21.0 | 2026-05-17 | 4 | 4 | 8192 | 4:409906, 8:409910, 16:409905, 32:409912, 64:409904 |
| minimaxm2.5 | v0.22.0 | 2026-05-30 | 8 | 8 | 1024 | 4:416996, 8:416998, 16:417005, 32:417001, 64:417000, 128:417006 |
| minimaxm2.5 | v0.22.0 | 2026-05-30 | 8 | 8 | 8192 | 4:416995, 8:417002, 16:417003, 32:416997, 64:416999, 128:417004 |
| minimaxm2.5 | v0.22.0 | 2026-06-04 | 8 | 8 | 1024 | 4:419559, 8:419602, 16:419573, 32:419599, 64:419545, 128:419522 |
| minimaxm2.5 | v0.22.0 | 2026-06-04 | 8 | 8 | 8192 | 4:419540, 8:419589, 16:419590, 32:419571, 64:419621, 128:419516 |

Identity list sha256: e8e1bf6ff2acba5f04ca8eb31891469fcb27fb877a44d094c83ba5f3533333fb.

## Freeze (2026-12-23), written before opening

Predictions for all 88 cells were computed and hashed (`FREEZE_R5_H100.json`) before any measured value was read;
`open_sealed.py` refuses files with another hash. Labels: *uniform* (expert use as before) and *spread*
(`catalog_ix`, 0.2, Amendment V); *default* is r12m, *candidate* is r13.

- Primary: candidate, layered core, spread. The current core is primary with uniform expert use, the form its
  constants were fitted under; its spread form is reported too.
- Expected from the 62 gpt-oss H200 development cells (median |error| TTFT, ITL, TPOT, throughput per GPU):
  candidate spread .110 .044 .027 .031; current core uniform .079 .125 .081 .082. The spread's value came from weights,
  not from these cells, but the lowering was corrected while these cells were visible.
- Second registered test, change prediction (`h100-anchored.jsonl`, 31 cells with an H200 twin): measured H200 x
  predicted H100/H200 ratio, against reusing the H200 value unchanged. Claim: the change prediction beats reuse and is
  within 5% median on ITL, TPOT and throughput.
- Rule 4 compares candidate with layered default, both with spread.

## Correction (2026-12-23, after opening)

The freeze commit a583d412 says it holds the hashes, but `.gitignore` excludes `*.json`, so `FREEZE_R5_H100.json` was not in
it. It is added in the commit that adds this note. What shows the order is weaker than a commit: the hash file and the
copies of the predictions in the project's paper archive carry file times before the metrics were downloaded, and the
scoring script checked the predictions against the hash file. The rules, labels and expected values above were in
a583d412. The same slip applies to the settings-check part of SEAL_R5_BW.md. The final sealed part is committed with its
hashes and checked with `git show` before opening.
