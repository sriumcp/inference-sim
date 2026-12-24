"""Active experts against tokens in a step, for the two texts gpt-oss-120b was measured on (picks from routing_spread.py), and the one
spread that fits the curve from 4 to 256 tokens. Paths are the working copies; no speed is read."""
import numpy as np
from math import lgamma
E,K=128,4; rng=np.random.default_rng(0)
act=lambda a,n: E*(1-np.exp(lgamma(a*(E-K)/K+n)-lgamma(a*(E-K)/K)+lgamma(a+a*(E-K)/K)-lgamma(a+a*(E-K)/K+n)))
G=np.exp(np.linspace(np.log(.02),np.log(50),600)); fit=lambda y,n:G[np.argmin([abs(np.log(act(a,n)/y)) for a in G])]
for nm,f in(('greedy random-token','/tmp/w/oss/c/picks.npy'),('sampled words','/tmp/w/oss2/picks.npy')):
    P=np.load(f)[:,:,256:447]; L,N,T,_=P.shape; print(nm,P.shape)
    F=P.reshape(L,N*T,4); B=[1,4,8,16,32,64,128,256,512]; r=[]
    for b in B: r.append(np.mean([len(np.unique(F[l,rng.choice(N*T,b,replace=False)])) for l in range(L) for _ in range(60)]))
    # leave-one-request-out: distinct experts among b tokens each from another request only possible to 16
    print('  B      ',B); print('  active ',np.round(r,1)); print('  uniform',[round(E*(1-(1-K/E)**b),1) for b in B]); print('  spread ',[round(fit(y,b),2) if b>1 else None for y,b in zip(r,B)])
    # alternatives: per-layer spreads; two-group mixture
    al=np.array([fit(np.mean([len(np.unique(F[l,rng.choice(N*T,16,replace=False)])) for _ in range(300)]),16) for l in range(L)])
    al64=np.array([fit(np.mean([len(np.unique(F[l,rng.choice(N*T,64,replace=False)])) for _ in range(100)]),64) for l in range(L)])
    print('  per-layer@16',[round(np.mean([act(a,b) for a in al]),1) for b in B],'@64',[round(np.mean([act(a,b) for a in al64]),1) for b in B]); print('  layer spreads',np.round(np.sort(al64),2)[::4])
    bs=[4,8,16,32,64,128,256]; tr=dict(zip(B,r)); e=[sum(abs(np.log(act(a,b)/tr[b])) for b in bs) for a in G]; a=G[int(np.argmin(e))]; print('  one scalar over the curve %.2f'%a,[round(act(a,b)/tr[b]-1,2) for b in bs])
