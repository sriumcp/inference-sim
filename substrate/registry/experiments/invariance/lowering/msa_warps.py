"""The clocks of MiniMax's block-sparse attention on compute capability 10.0 (motif/csa/counted.go), read from its compiled code.

The kernels are vLLM's MSA library (vllm/third_party/fmha_sm100, MIT) at commits fee78315 and f355c37e. No GPU is used:
  C++   nvcc 13.0.88 -O3 -gencode=arch=compute_100a,code=sm_100a -cubin -Xptxas -O1 -use_fast_math, against CUTLASS 4.4.1:
        a file that instantiates the block scores, and one the block top-k
  CuTe  CUTE_DSL_ARCH=sm_100a CUTE_DSL_KEEP=cubin python <the forward and the combine kernel, cute.compile with bf16>, CuTe DSL 4.5.2
  each  nvdisasm -c -hex <cubin> > <name>.sass

A block is a range of instructions of the listing, found by its loop labels; another compiler moves the ranges, so check the
counts printed first. Usage: python msa_warps.py <forward.sass> <combine.sass> <score.sass> <topk.sass>
"""
import sys

from warp_clocks import chain, listing, together

LENGTH = {'forward': 2074, 'combine': 1256, 'score': 2086, 'topk': 6085}  # the last instruction the ranges below use


def main(paths):
    code = {}
    for name, path in zip(LENGTH, paths):
        for f in range(4):
            code[name], _ = listing(path, f)
            if len(code[name]) >= LENGTH[name]:
                break
        else:
            raise SystemExit(f'{path}: no function of {LENGTH[name]} instructions')
        print(name, len(code[name]), 'instructions')
    a, c, s, t = code.values()
    attend = a[1089:2029] + a[1842:2029] + a[2029:2074]  # a pass of a softmax warp: its scores in three parts, the last twice
    print('attention, a pass: two warps a scheduler', round(2 * together(attend, 2, 12)))
    split, rest = c[694:900], c[:694] + c[900:1256]
    for m in (1, 8, 16):
        whole = c[:694] + split * m + c[900:1256]
        print(f'merge of {m} partial outputs: a scheduler', round(together(whole, 4)), 'alone', round(chain(whole)))
    print('merge beside the partial outputs alone', round(chain(rest)))
    print('scores, a tile alone', round(chain(s[1333:2086])))
    head, body = t[:30] + t[54:113] + t[685:720], t[720:794]
    scan, tail = t[852:979], t[979:1005] + t[1005:1254] + t[1254:1410] + t[3675:3766] + t[3766:3848] + t[5888:6085]
    for name, row in (('a row no longer than it may read', t[:30] + t[60:114] + t[210:392]), ('a row, one radix round', head + body + t[794:852] + scan + tail),
                      ('a row, two radix rounds', head + body + t[794:852] + scan * 2 + tail)):
        print('top-k,', name, 'a scheduler of 16', round(together(row, 16)), 'alone', round(chain(row)))


if __name__ == '__main__':
    main(sys.argv[1:5])
