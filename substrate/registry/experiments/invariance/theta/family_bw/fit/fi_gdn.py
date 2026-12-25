"""The clocks of FlashInfer's gated-delta-rule kernels at compute capability 10 (motif/gdn CuteChunk and CuteDecode),
fitted on one server type.

Data: AISimulate at commit 8ae6b658, src/aisimulate_core/systems/data/<gpu>/linear_attention/<engine>/<version>/gdn_perf.parquet:
the chunked prefill from vllm/0.30.0 (kernel_source chunk_gated_delta_rule_flashinfer) and the one-token decode on a bf16
state from sglang/0.5.17 (flashinfer_gated_delta_rule_decode). The B200 rows are fitted; every other file is scored only.
Launch, bandwidth and the p-norm that joins compute and memory are theta's (coefficients/layered/b200-family.yaml).
usage: fi_gdn.py <directory of systems/data>"""
import math, sys
import numpy as np, pandas as pd
from scipy.optimize import least_squares

ROOT, CHUNK, D = sys.argv[1].rstrip('/') + '/', 64, 128
GPU = {'b200_sxm': (148, 75e12, 7.7e12), 'b300_sxm': (148, 75e12, 7.7e12), 'gb200': (152, 80e12, 8e12), 'gb300': (152, 80e12, 8e12)}  # SMs, fp32 rate, HBM
LAUNCH, WAVE, ETA, P = 1.9637e-6, 0.7568e-6, 0.98019, 1.65374


def load(gpu, table, source):
    d = pd.read_parquet(ROOT + gpu + '/linear_attention/' + table + '/gdn_perf.parquet')
    d = d[(d.kernel_source == source) & (d.latency > 0)]
    return d.batch_size.values, d.seq_len.values, d.num_k_heads.values, d.num_v_heads.values, d.latency.values / 1e3


def join(clocks, bytes_, gpu):
    sms, fp32, hbm = GPU[gpu]
    a, b = clocks / (fp32 / sms / 256), bytes_ / (hbm * ETA)
    m = np.maximum(a, b)
    return m * ((a / m) ** P + (b / m) ** P) ** (1 / P) + LAUNCH + WAVE


def piece(l, b, hv, sms):
    """choose_cp_chunk_len_host for equal prompts (flashinfer 0.6.18, delta_rule_dsl/varlen_helper.py:106-175)."""
    t = b * l
    if -(-t // 512) * hv * 2 < sms:
        s = l * CHUNK
        return max(CHUNK, -(-(math.isqrt(s - 1) + 1) // CHUNK) * CHUNK)
    k = 1
    while -(-l // (k * 512)) + (min(b - 1, t - l) + (t - l - min(b - 1, t - l)) // (k * 512)) > max(1, sms // hv) and k * 512 < l:
        k += 1
    return k * 512


def chunk(logp, d, gpu):
    start, step, cpstart, cpstep, fix, share = np.exp(logp)
    b, l, hk, hv, _ = d
    sms = GPU[gpu][0]
    n, units, t = np.ceil(l / CHUNK), b * hv, b * l
    io = t * (2 * hk + 2 * hv) * D * 2 + t * hv * 8 + units * D * D * 2 * 2
    fused = (start + n * step) * np.maximum(1, units / sms)
    c = np.array([piece(int(x), int(y), int(z), sms) for x, y, z in zip(l, b, hv)])
    cp = cpstart + np.minimum(n, c / CHUNK) * cpstep + np.ceil(l / c) * fix + units * n / sms * share
    return join(np.where(units * 4 < sms, cp, fused), io, gpu)


def decode(logp, d, gpu):
    head, read = np.exp(logp)
    b, _, hk, hv, _ = d
    io = b * hv * D * D * 2 * 2 * read + b * (2 * hk + hv) * D * 2 + b * hv * D * 2
    return join(b * hv / GPU[gpu][0] * head, io, gpu)


for name, form, start, table, source in [
        ('CuteChunk Start Step CPStart CPStep Fix Share', chunk, [3e4, 3e3, 6e4, 3e3, 1e3, 5e3], 'vllm/0.30.0', 'chunk_gated_delta_rule_flashinfer'),
        ('CuteDecode Head Read', decode, [1e3, 1.0], 'sglang/0.5.17', 'flashinfer_gated_delta_rule_decode')]:
    d = load('b200_sxm', table, source)
    r = least_squares(lambda p: np.log(form(p, d, 'b200_sxm') / d[-1]), np.log(start), loss='soft_l1', f_scale=.05)
    print(name, ' '.join('%.4g' % x for x in np.exp(r.x)))
    for gpu in GPU:
        s = load(gpu, table, source)
        e = np.abs(np.log(form(r.x, s, gpu) / s[-1]))
        print(gpu, len(e), 'rows, median error %.1f%%, 90th percentile %.1f%%' % (100 * np.median(e), 100 * np.quantile(e, .9)))
