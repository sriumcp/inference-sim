"""How far a run of consecutive tokens spreads over a model's experts, from the picks measure.py saved.

  runs.py <picks.npy> [<picks.npy> ...] [--answer 160]

A server that verifies drafted tokens runs several consecutive tokens of one answer in a step, and neighbours pick alike. For runs of g
tokens this counts the distinct experts a run reaches and finds how many tokens taken at random reach as many. The answer is g to one power:
the kernel's routing (motif/moe/routing.go, runExponent) holds it. It reads picks alone, never a serving run."""
import argparse
import math

import numpy as np

RUNS = (2, 4, 6, 8)


def distinct(rows):
    return len(np.unique(rows))


def equivalent_tokens(picks, runs=RUNS, draws=80, seed=0):
    """picks: layers x texts x tokens x k. {g: how many random tokens reach the experts of g consecutive ones}"""
    rng = np.random.default_rng(seed)
    layers, texts, tokens, _ = picks.shape
    sizes = np.arange(1, 2 * max(runs) + 1)
    apart = [np.mean([distinct(picks[layer][rng.integers(0, texts, n), rng.integers(0, tokens, n)])
                      for layer in range(layers) for _ in range(draws)]) for n in sizes]
    return {g: float(np.interp(np.mean([distinct(picks[layer, text, s:s + g]) for layer in range(layers) for text in range(texts)
                                        for s in rng.integers(0, tokens - g + 1, 6)]), apart, sizes)) for g in runs}


def exponent(equivalent):
    """The power of g closest to the counts, over the runs of 4 and more that a verify has."""
    return float(np.mean([math.log(n) / math.log(g) for g, n in equivalent.items() if g >= 4]))


def main():
    a = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    a.add_argument('picks', nargs='+')
    a.add_argument('--answer', type=int, default=160, help='tokens at the end of each text that are the model\'s own')
    a = a.parse_args()
    for path in a.picks:
        picks = np.load(path)
        picks = picks[(picks >= 0).all(axis=(1, 2, 3))][:, :, -a.answer:]
        found = equivalent_tokens(picks)
        print(path, {g: round(n, 2) for g, n in found.items()}, 'exponent', round(exponent(found), 3))


if __name__ == '__main__':
    main()
