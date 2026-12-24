"""Expert use from stream.py's picks: the spread that fits active experts against tokens in a step, at the continuation positions.
usage: fit.py <workdir> <experts> <picks per token>"""
import sys,numpy as np
from math import lgamma
W=sys.argv[1]; E,K=map(int,sys.argv[2:4]); rng=np.random.default_rng(0); P=np.load(W+'/picks.npy'); S=np.load(W+'/starts.npy')
P=P[[l for l in range(len(P)) if P[l].min()>=0]]; NL,B,L,_=P.shape
act=lambda a,n: E*(1-np.exp(lgamma(a*(E-K)/K+n)-lgamma(a*(E-K)/K)+lgamma(a+a*(E-K)/K)-lgamma(a+a*(E-K)/K+n)))
G=np.exp(np.linspace(np.log(.02),np.log(50),600)); BS=[4,8,16,32,64,128,256]
F=np.concatenate([P[:,b,S[b]:] for b in range(B)],1)
r=np.array([[np.mean([len(np.unique(F[l,rng.choice(F.shape[1],b,replace=False)])) for _ in range(40)]) for b in BS] for l in range(NL)])
fit=lambda y: G[int(np.argmin([sum(abs(np.log(act(a,b)/v)) for b,v in zip(BS,y)) for a in G]))]
one=np.mean([len(np.unique(P[l,np.arange(B),[rng.integers(S[b],L) for b in range(B)]])) for l in range(NL) for _ in range(300)])
a=fit(r.mean(0)); print('layers',NL,'tokens',F.shape[1],'spread %.3f'%a); print('tokens  ',BS); print('measured',np.round(r.mean(0),1)); print('fitted  ',np.round([act(a,b) for b in BS],1)); print('uniform ',np.round([E*(1-(1-K/E)**b) for b in BS],1))
print('%d different requests, one token each: %.1f'%(B,one)); print('by layer',[round(fit(y),2) for y in r])
