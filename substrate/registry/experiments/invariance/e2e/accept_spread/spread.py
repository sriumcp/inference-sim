#!/usr/bin/env python3
"""The spread of acceptance between requests, from the accept statistics that servers log (README.md)."""
import collections
import gzip
import json
import re
import statistics
import sys

VLLM = re.compile(r"length: ([\d.]+).*?Accepted: (\d+) tokens, Drafted: (\d+)")
SGLANG = re.compile(r"TP0.*Decode batch, #running-req: (\d+),.*accept len: ([\d.]+)")
QUANTIZATION = re.compile(r"-(nvfp4|mxfp8|fp8|fp4)(-v2)?$")
MOST_AT_ONCE = 8


def share(p):
    """The mean sum of squared request shares of a slot's window of p request lengths."""
    return 1 - p / 3 if p <= 1 else (p - 1 / 3) / p**2


def windows(run, text, tokens):
    """(verifies, output tokens) of each window of the log, and how many requests ran at once."""
    if run["engine"] == "vllm":
        out = []
        for line in text.split("\n"):
            m = VLLM.search(line)
            if m and int(m[3]) > 0 and float(m[1]) > 1:
                verifies = int(m[2]) / (float(m[1]) - 1)
                out.append((verifies, verifies + int(m[2])))
        return out, run["concurrency"]
    rows = [(int(m[1]), float(m[2])) for m in map(SGLANG.search, text.split("\n")) if m]
    rows = [(n, a) for n, a in rows if n > 0 and a >= 1]
    if not rows:
        return [], 0
    at_once = statistics.median(n for n, _ in rows)
    # A line covers 40 passes, or one where the server logs each pass: the run's tokens tell which.
    passes = 1 if 10 * run["concurrency"] * tokens / sum(n * a for n, a in rows) < 8 else 40
    rows = [(n, a) for n, a in rows if n >= 0.75 * at_once]
    k = max(1, round(tokens / (run["accept_length"] or 2.5) / passes))
    return [
        (sum(passes * n for n, _ in rows[j : j + k]), sum(passes * n * a for n, a in rows[j : j + k]))
        for j in range(0, len(rows) - k + 1, k)
    ], at_once


def main(index, logs):
    total = collections.defaultdict(lambda: [0.0, 0, 0])
    for run in json.load(open(index)):
        if run["concurrency"] > MOST_AT_ONCE:
            continue
        with gzip.open(f"{logs}/{run['record']}.json.gz", "rt") as f:
            text = json.load(f)
        text = (text if isinstance(text, str) else json.dumps(text)).replace("\\n", "\n")
        tokens = run["output_tokens"] * (1 + (run["range_ratio"] or 1)) / 2
        w, at_once = windows(run, text, tokens)
        w = w[1:-1]  # the first and the last window hold a start or an end
        if len(w) < 3:
            continue
        typical = statistics.median(t for _, t in w)
        w = [(v, t) for v, t in w if t > 0.6 * typical]
        if len(w) < 4:
            continue
        mean = sum(v for v, _ in w) / sum(t for _, t in w)
        square = sum((v / t / mean - 1) ** 2 * at_once / share(t / tokens / at_once) for v, t in w)
        s = total[QUANTIZATION.sub("", run["model"])]
        s[0] += square * len(w) / (len(w) - 1)
        s[1] += len(w)
        s[2] += 1
    for model, (square, n, runs) in sorted(total.items()):
        print(f"{model:24s} {runs:4d} runs {n:6d} windows  spread {(square / n) ** 0.5:.3f}")


if __name__ == "__main__":
    main(*sys.argv[1:3])
