"""Expert use of gpt-oss-120b from route5.py's picks: the spread that fits active experts against tokens in a step, per text, and the
loss of each text, which must be near zero where the model wrote the text itself. usage: fit5.py <workdir>"""
import sys,numpy as np
from math import lgamma
W=sys.argv[1]; E,K=128,4; rng=np.random.default_rng(0); P=np.load(W+'/picks5.npz'); X=np.load(W+'/loss5.npz')
act=lambda a,n: E*(1-np.exp(lgamma(a*(E-K)/K+n)-lgamma(a*(E-K)/K)+lgamma(a+a*(E-K)/K)-lgamma(a+a*(E-K)/K+n)))
G=np.exp(np.linspace(np.log(.02),np.log(50),600)); BS=[4,8,16,32,64,128,256]; UN=[E*(1-(1-K/E)**b) for b in BS]
def curve(F):  # F: layers x tokens x K
    r=[np.mean([len(np.unique(F[l,rng.choice(F.shape[1],b,replace=False)])) for l in range(len(F)) for _ in range(40)]) for b in BS]
    return G[int(np.argmin([sum(abs(np.log(act(a,b)/y)) for b,y in zip(BS,r)) for a in G]))],r
def one16(P,a,b,w=300):  # 16 tokens of 16 different requests, as a decode step has
    n=P.shape[1]; return np.mean([len(np.unique(P[l,rng.permutation(n)[:16],rng.integers(a,b,min(n,16))])) for l in range(len(P)) for _ in range(w)])
print('uniform',np.round(UN,1))
for nm,t,s,a,b in(('InferenceX greedy','ix',slice(None),256,447),('sampled, first 192','long',slice(0,8),256,448),('sampled, full','long',slice(0,8),256,1279),
                  ('greedy, first 192','long',slice(8,16),256,448),('greedy, full','long',slice(8,16),256,1279),('random prompt','ix',slice(None),8,256)):
    q=P[t][:,s]; al,r=curve(q[:,:,a:b].reshape(len(q),-1,K)); l=X[t][s][:,a-1:b-1]
    print('%-20s spread %.2f active %s loss median %.2f mean %.2f'%(nm,al,np.round(r,1),np.median(l),l.mean()))
    if q.shape[1]==16:
        y=one16(q,a,b); print('   16 requests %.1f spread %.2f'%(y,G[np.argmin([abs(np.log(act(g,16)/y)) for g in G])]))
