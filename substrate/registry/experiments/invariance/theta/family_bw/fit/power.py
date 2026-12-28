"""The 16-bit tensor operations a second a Blackwell GPU keeps up on long products (theta's tensor_rate): fitted on B200 and
GB300, whose published board powers (1,000 W and 1,400 W) give the exponent that B300 (1,100 W) and GB200 (1,200 W) are
checked with. AIS_DATA names AISimulate's systems/data directory."""
import glob, os
import numpy as np, pandas as pd

WATTS = {'b200_sxm': 1000, 'b300_sxm': 1100, 'gb200': 1200, 'gb300': 1400}
TABLES = ('sglang/0.5.14', 'sglang/0.5.21', 'vllm/0.25.0', 'vllm/0.30.0')


def rate(gpu):
    """Operations a second of the 16-bit products of at least 8,192 rows and 2^24 weights, the median of all tables."""
    out = []
    for table in TABLES:
        for path in glob.glob(os.path.join(os.environ['AIS_DATA'], gpu, 'gemm', table, '*.parquet')):
            d = pd.read_parquet(path).astype({'m': float, 'n': float, 'k': float})
            d = d[(d.gemm_dtype == 'bfloat16') & (d.m >= 8192) & (d.n * d.k >= 2**24)]
            out.append(2 * d.m * d.n * d.k / (d.latency * 1e-3))
    return pd.concat(out)


R = {g: rate(g) for g in WATTS}
fit = {g: R[g].median() for g in ('b200_sxm', 'gb300')}
exponent = np.log(fit['gb300'] / fit['b200_sxm']) / np.log(WATTS['gb300'] / WATTS['b200_sxm'])
for g, w in WATTS.items():
    said = fit['b200_sxm'] * (w / 1000) ** exponent
    print(f'{g}: {len(R[g])} products, measured {R[g].median():.3g}, from the power {said:.3g} ({100 * (said / R[g].median() - 1):+.1f}%)')
print(f'exponent {exponent:.2f}')
