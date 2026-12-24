"""The clocks of the Triton chunk_gated_delta_rule (motif/gdn TritonChunk), fitted on one server type.

Data: AISimulate at commit 8ae6b658, src/aisimulate_core/systems/data/<gpu>/linear_attention/sglang/<version>/gdn_perf.parquet,
rows with kernel_source chunk_gated_delta_rule. The B200 rows of SGLang 0.5.14 are fitted; every other file is scored only.
usage: triton_gdn.py <directory of systems/data>"""
import glob, sys
import numpy as np, pandas as pd
from scipy.optimize import least_squares

ROOT, CHUNK = sys.argv[1].rstrip('/') + '/', 64
GPU = {'b200_sxm': (148, 1.965e9), 'b300_sxm': (148, 1.92e9), 'gb200': (152, 1.965e9), 'gb300': (152, 1.92e9)}  # SMs, clock


def load(path):
    d = pd.read_parquet(path, columns=['kernel_source', 'batch_size', 'seq_len', 'num_v_heads', 'latency'])
    return d[(d.kernel_source == 'chunk_gated_delta_rule') & (d.latency > 0)]


def seconds(logp, d, gpu):
    """Launch, a walk over the chunks, and one program per (request, value head, chunk) shared out over the SMs."""
    launch, walk, chunk = np.exp(logp)
    sms, clock = GPU[gpu]
    n, heads = np.ceil(d.seq_len.values / CHUNK), (d.batch_size * d.num_v_heads).values
    return (launch + n * walk + heads * n / sms * chunk) / clock


fit = load(ROOT + 'b200_sxm/linear_attention/sglang/0.5.14/gdn_perf.parquet')
r = least_squares(lambda p: np.log(seconds(p, fit, 'b200_sxm') / (fit.latency.values / 1e3)), np.log([4e4, 3e3, 3e4]), loss='soft_l1', f_scale=.05)
print('Launch %.0f Walk %.0f Chunk %.0f clocks' % tuple(np.exp(r.x)))
for path in sorted(glob.glob(ROOT + '*/linear_attention/sglang/*/gdn_perf.parquet')):
    gpu, version = path[len(ROOT):].split('/')[0], path.split('/')[-2]
    if gpu in GPU and len(d := load(path)):
        e = np.abs(np.log(seconds(r.x, d, gpu) / (d.latency.values / 1e3)))
        print(gpu, version, len(d), 'rows, median error %.1f%%, 90th percentile %.1f%%' % (100 * np.median(e), 100 * np.quantile(e, .9)))
