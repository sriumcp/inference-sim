"""Fitting stack (plan points 2-6): exact gradients, robust noise-weighted likelihood, physics
priors (MAP), multi-start global search + L-BFGS, hierarchical per-family offsets as the
invariance diagnostic, and Laplace uncertainty on theta.

A model supplies: names, prior_mu, prior_sd (both in the fitted parameterisation, normally log
of a physical quantity), lo/hi bounds, phi(df) -> dict of numpy arrays, and
predict(theta: Tensor, X: dict of Tensors) -> Tensor of seconds (torch ops only).
"""
from __future__ import annotations

import math

import numpy as np
import torch

torch.set_default_dtype(torch.float64)
NU = 4.0  # Student-t degrees of freedom: robust to the odd mismeasured shape


def to_t(X):
    return {k: (torch.as_tensor(v) if isinstance(v, np.ndarray) and v.dtype != object else v) for k, v in X.items()}


def take(X, idx):
    n = X["_n"]
    return {k: (v[idx] if isinstance(v, (np.ndarray, torch.Tensor)) and v.ndim >= 1 and v.shape[0] == n else v)
            for k, v in X.items()} | {"_n": len(idx)}


def nll(r):
    """Student-t negative log-likelihood of standardised residuals (up to a constant)."""
    return 0.5 * (NU + 1) * torch.log1p(r * r / NU)


class Fitter:
    def __init__(self, model, hierarchical=False, prior_weight=1.0):
        self.m, self.hier, self.pw = model, hierarchical, prior_weight

    def _unpack(self, z, nfam):
        p = len(self.m.names)
        th = z[:p]
        if not self.hier:
            return th, None, None
        return th, z[p:p + nfam], z[p + nfam]  # offsets, log tau

    def loss(self, z, Xt, logt, sig, w, fam_idx, nfam):
        th, off, ltau = self._unpack(z, nfam)
        lo, hi = torch.as_tensor(self.m.lo), torch.as_tensor(self.m.hi)
        thc = torch.minimum(torch.maximum(th, lo), hi)
        lp = torch.log(torch.clamp(self.m.predict(thc, Xt), min=1e-12))
        if off is not None:
            lp = lp + off[fam_idx]
        r = (lp - logt) / sig
        L = (w * nll(r)).sum()
        mu, sd = torch.as_tensor(self.m.prior_mu), torch.as_tensor(self.m.prior_sd)
        L = L + self.pw * 0.5 * (((th - mu) / sd) ** 2).sum()
        L = L + 1e3 * ((th - thc) ** 2).sum()  # soft wall at the bounds
        if off is not None:
            tau = torch.exp(ltau)
            L = L + 0.5 * (off ** 2).sum() / tau ** 2 + nfam * ltau + 0.5 * ((ltau - math.log(0.05)) / 1.0) ** 2
        return L

    def fit(self, X, t, sig, w, fam_codes, starts=6, seed=0, adam_steps=250, lbfgs_iter=200, inits=(), log=None):
        """Starts: the prior mean, then every warm start in inits (log-theta vectors, clipped to the
        bounds), then random draws from the prior until `starts` random/prior starts are used.
        A start with a non-finite entry is skipped: its loss is NaN at every step, so it can never
        be the best start (the result is the same as running it). log(str) reports progress."""
        import time
        Xt = to_t(X)
        logt = torch.as_tensor(np.log(t)); sig = torch.as_tensor(sig); w = torch.as_tensor(w)
        fam_idx = torch.as_tensor(fam_codes, dtype=torch.long); nfam = int(fam_codes.max()) + 1
        rng = np.random.default_rng(seed)
        mu, sd = np.asarray(self.m.prior_mu), np.asarray(self.m.prior_sd)
        lo, hi = np.asarray(self.m.lo), np.asarray(self.m.hi)
        best = None
        plan = [mu] + [np.clip(np.asarray(v, float), lo, hi) for v in inits]
        plan += [np.clip(mu + rng.normal(0, 1, len(mu)) * sd, lo, hi) for _ in range(max(starts - 1, 0))]
        for si, th0 in enumerate(plan):
            t0 = time.time()
            if not np.isfinite(th0).all():
                if log:
                    log(f"start {si}/{len(plan)}: skipped (non-finite entries {int((~np.isfinite(th0)).sum())})")
                continue
            extra = [np.zeros(nfam), [math.log(0.05)]] if self.hier else []
            z = torch.tensor(np.concatenate([th0, *extra]), requires_grad=True)
            opt = torch.optim.Adam([z], lr=0.05)
            for _ in range(adam_steps):
                opt.zero_grad(); L = self.loss(z, Xt, logt, sig, w, fam_idx, nfam); L.backward(); opt.step()
            opt = torch.optim.LBFGS([z], max_iter=lbfgs_iter, line_search_fn="strong_wolfe")

            def closure():
                opt.zero_grad(); L = self.loss(z, Xt, logt, sig, w, fam_idx, nfam); L.backward(); return L
            z_adam = z.detach().clone()
            try:
                opt.step(closure)
            except RuntimeError:
                pass
            L = float(self.loss(z, Xt, logt, sig, w, fam_idx, nfam).detach())
            if not math.isfinite(L) or not torch.isfinite(z).all():  # L-BFGS diverged: keep the Adam point
                with torch.no_grad():
                    z.copy_(z_adam)
                L = float(self.loss(z, Xt, logt, sig, w, fam_idx, nfam).detach())
            if log:
                log(f"start {si}/{len(plan)}: loss {L:.6f} ({time.time() - t0:.0f}s)")
            if math.isfinite(L) and (best is None or L < best[0]):
                best = (L, z.detach().clone())
        if best is None:
            raise RuntimeError("every start gave a non-finite loss")
        self.z = best[1]; self.nfam = nfam; self._ctx = (Xt, logt, sig, w, fam_idx)
        return self

    @property
    def theta(self):
        return self._unpack(self.z, self.nfam)[0].numpy()

    def offsets(self):
        th, off, ltau = self._unpack(self.z, self.nfam)
        return None if off is None else (off.numpy(), float(torch.exp(ltau)))

    def laplace_sd(self):
        """Posterior sd of theta from the Hessian of the loss at the optimum (offsets fixed)."""
        Xt, logt, sig, w, fam_idx = self._ctx
        p = len(self.m.names)
        rest = self.z[p:]

        def f(th):
            return self.loss(torch.cat([th, rest]), Xt, logt, sig, w, fam_idx, self.nfam)
        H = torch.autograd.functional.hessian(f, self.z[:p].clone())
        try:
            return np.sqrt(np.clip(np.diag(np.linalg.inv(H.numpy())), 0, None))
        except np.linalg.LinAlgError:
            return np.full(p, np.nan)

    def predict(self, X, with_offsets=False, fam_codes=None):
        Xt = to_t(X)
        with torch.no_grad():
            lp = torch.log(self.m.predict(torch.as_tensor(self.theta), Xt))
            if with_offsets and self.hier:
                lp = lp + torch.as_tensor(self.offsets()[0])[torch.as_tensor(fam_codes)]
        return np.exp(lp.numpy())
