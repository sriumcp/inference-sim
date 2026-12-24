"""Active experts against tokens in a step, over full answers of 1,024 tokens (gen_sampled.py, gen_greedy.py), by position, and the one
spread that fits the curve from 4 to 256 tokens. Paths are the working copies; no speed is read."""
import numpy as np
from math import lgamma
E,K=128,4; rng=np.random.default_rng(0)
act=lambda a,n: E*(1-np.exp(lgamma(a*(E-K)/K+n)-lgamma(a*(E-K)/K)+lgamma(a+a*(E-K)/K)-lgamma(a+a*(E-K)/K+n)))
G=np.exp(np.linspace(np.log(.02),np.log(50),600)); fit=lambda y,n:G[np.argmin([abs(np.log(act(a,n)/y)) for a in G])]
P=np.load('/tmp/w/oss3/picks.npy'); L=int((P.reshape(36,-1).max(1)>0).sum()); P=P[:L]; bs=[4,8,16,32,64,128,256]; print('layers',L)
def fitc(F):
    r=[np.mean([len(np.unique(F[l,rng.choice(F.shape[1],b,replace=False)])) for l in range(L) for _ in range(40)]) for b in bs]
    e=[sum(abs(np.log(act(a,b)/y)) for a_ in [0] for b,y in zip(bs,r)) for a in G]; return G[int(np.argmin(e))],r
for nm,s in(('sampled',slice(0,8)),('greedy',slice(8,16))):
    for a,b in((256,448),(448,768),(768,1280),(256,1280)):
        q=P[:,s,a:b].reshape(L,-1,4); al,r=fitc(q); print(nm,a-256,b-256,'spread %.2f'%al,'active',np.round(r,1))
