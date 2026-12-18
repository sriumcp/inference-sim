import sys, subprocess, numpy as np
sys.path.insert(0, sys.argv[1]); import occupancy as O
rng = np.random.default_rng(0); N = 200000
bs = rng.integers(1, 1100, N); regs = rng.integers(0, 260, N)
st = rng.integers(0, 64*1024, N) * (rng.random(N) < 0.5)
dyn = rng.integers(0, 240*1024, N) * (rng.random(N) < 0.8)
carve = rng.choice([-1, 0, 1, 10, 25, 33, 50, 60, 75, 90, 100], N)
optin = rng.integers(0, 2, N)
maxdyn = np.where(rng.random(N) < 0.7, dyn, rng.integers(0, 240*1024, N))
nbar = rng.integers(0, 5, N)
inp = "\n".join(" ".join(map(str, t)) for t in zip(bs, regs, st, dyn, carve, optin, maxdyn, nbar))
out = subprocess.run([sys.argv[2]], input=inp, capture_output=True, text=True).stdout.split()
ref = np.array(out, dtype=np.int64).reshape(-1, 2)
r = O.max_active_blocks_per_sm(bs, regs, st, dyn, carve, 0, optin, maxdyn, nbar)
err = ref[:, 0] != 0
print("header errors:", err.sum())
mism = (~err) & (ref[:, 1] != r["blocks"])
print("compared:", (~err).sum(), "mismatches:", mism.sum(), "nonzero-ref cases:", ((ref[:,1]>0)&~err).sum())
for i in np.where(mism)[0][:5]: print(bs[i], regs[i], st[i], dyn[i], carve[i], optin[i], maxdyn[i], nbar[i], ref[i], r["blocks"][i])
