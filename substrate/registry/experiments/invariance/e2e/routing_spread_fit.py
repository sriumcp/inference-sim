"""Spread of expert use on the benchmark's continuations, by layer. usage: alpha2.py picks.npy layers prompt_len"""
import numpy as np,sys; from math import lgamma
E,K=128,4; P=np.load(sys.argv[1]); nl=int(sys.argv[2]); PL=int(sys.argv[3]); N=P.shape[1]; rng=np.random.default_rng(0)
act=lambda a,n: (lambda b: E*(1-np.exp(lgamma(b+n)-lgamma(b)+lgamma(a+b)-lgamma(a+b+n))))(a*(E-K)/K)
G=np.exp(np.linspace(np.log(.02),np.log(50),600))
def meas(a,b,B,w=300): return [np.mean([len(np.unique(P[l,rng.permutation(N)[:B],rng.integers(a,b,B)])) for _ in range(w)]) for l in range(nl)]
def fit(ys,n): return G[np.argmin([abs(np.log(act(a,n)/ys)) for a in G])]
for nm,a,b in(('prompt',8,PL),('continuation',PL,P.shape[2]-1)):
    for B in(4,8,16):
        y=meas(a,b,B); print(nm,'B',B,'uniform %.1f measured %.1f spread %.2f'%(E*(1-(1-K/E)**B),np.mean(y),fit(np.mean(y),B)),'layers',np.round(y[::4],0))
