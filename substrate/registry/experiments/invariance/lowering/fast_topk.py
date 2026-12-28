"""The clocks of GLM-5's top-k (sgl_kernel csrc/.../topk.cu, SGLang v0.5.14, Apache 2.0; motif/csa/dsa.go), read from its compiled code.

Compile it with nvcc 13.0.88 for compute capability 10.0 (as msa_warps.py says) and list it with nvdisasm -c -hex. A program is a
row of L scores on 1,024 threads: 32 warps, 8 a scheduler, 2 programs an SM. A warp counts the scores in 256 bins 8,192 at a time,
sums the bins (work only the first eight warps have), reads the scores again 4,096 at a time and appends the ones it keeps; a
row whose last bin holds more than k goes on to refine it ("served"). The shared-memory atomics are priced apart (trtform.AtomicClocks).
Usage: python fast_topk.py <topk.sass>
"""
import re
import sys

from warp_clocks import chain, kind, listing

BRANCH = re.compile(r'@!?P\d+ BRA `\(\.(L_x_\d+)\)')


def main(path):
    code, labels = listing(path)
    print(len(code), 'instructions')
    span = lambda a, b: list(range(a, b))

    def without_atomics(a, b):
        """a to b, taking every branch that jumps over an atomic"""
        out, i = [], a
        while i <= b:
            out.append(i)
            m = BRANCH.match(code[i][0])
            over = m and i < labels[m[1]] <= b + 1 and any('ATOMS' in kind(code[j][0]) for j in range(i, labels[m[1]]))
            i = labels[m[1]] if over else i + 1
        return out

    def idle(ix):
        """the path of a warp that holds none of the 256 bins: it jumps over the sums' short bodies"""
        out, k = [], 0
        while k < len(ix):
            i = ix[k]
            out.append(i)
            m = BRANCH.match(code[i][0])
            to = labels[m[1]] if m else -1
            if 0 < to - i < 12 and to in ix[k:k + 14] and not any(re.search('ATOMS|LDG', code[j][0]) for j in range(i, to)):
                k = ix.index(to, k)
            else:
                k += 1
        return out

    start = span(0, 46) + span(56, 88) + span(112, 118) + span(216, 224) + span(246, 273)
    count, sums, end = span(273, 371), span(472, 570), span(764, 786) + span(1858, 1882)
    rows = {
        'exact': lambda n: start + count * (n // 8192) + sums + span(625, 764) + without_atomics(625, 763) * (n // 4096 - 1) + end,
        'served': lambda n: start + count * (n // 8192) + sums + span(786, 800) + span(862, 1123)
        + without_atomics(862, 1122) * (n // 4096 - 1) + span(1123, 1642) + span(1823, 1859) + end}
    for name, row in rows.items():
        cost = {}
        for n in (16384, 65536):
            ix = row(n)
            cost[n] = (8 * len(ix) + 24 * len(idle(ix))) / 4, chain([code[i] for i in ix])
        for k, what in enumerate(('a scheduler issues', 'one warp takes')):
            slope = (cost[65536][k] - cost[16384][k]) / (65536 - 16384)
            print(f'{name}: {what} {cost[16384][k] - slope * 16384:.0f} + {slope:.4f} a score')


if __name__ == '__main__':
    main(sys.argv[1])
