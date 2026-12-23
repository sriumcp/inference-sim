"""routing_rank_profile.py <picks.npy> <starts.npy> <layers> <model> <spread> <out.yaml>: per-rank expert load under
expert parallelism, from expert picks computed on CPU from the published weights (routing_spread.py's method).
picks [layer, sequence, position, top-k]; starts = where each sequence's continuation begins. Benchmark sequences 0-15.
decode: B tokens from random (sequence, continuation position) pairs; prefill: runs of consecutive prompt tokens.
expert_imbalance is the busiest rank's distinct experts over the count BLIS itself predicts with routing_spread."""
import sys,yaml,numpy as np
from math import lgamma
P=np.load(sys.argv[1]); st=np.load(sys.argv[2]); nl=int(sys.argv[3]); model=sys.argv[4]; a=float(sys.argv[5]); r=np.random.default_rng(0)
E,K=256,P.shape[-1]; b=a*(E-K)/K; dist=lambda n:E*(1-np.exp(lgamma(b+n)-lgamma(b)+lgamma(a+b)-lgamma(a+b+n)))
P=P[:nl,:16]; out=[]
def step(l,B,ph):
    if ph=='decode': s=r.integers(0,16,B); return P[l,s,[r.integers(st[i],P.shape[2]-1) for i in s]]
    q=[]; n=0
    for i in r.permutation(16):
        w=st[i]-8; m=min(w,B-n); o=r.integers(8,8+w-m+1); q.append(P[l,i,o:o+m]); n+=m
        if n>=B: break
    return np.concatenate(q)
cap=int((st[:16]-8).sum())
for ph in('decode','prefill'):
    for ep in(2,4,8):
        pts=[]
        for B in(1,4,16,64,256,1024,4096):
            if ph=='prefill' and B>cap: continue
            T,X=[],[]
            for l in range(nl):
                for _ in range(24 if B<=64 else 8):
                    q=step(l,B,ph).ravel(); c=np.bincount(q//(E//ep),minlength=ep); T.append(c.max()/c.mean())
                    u=np.unique(q); X.append(np.bincount(u//(E//ep),minlength=ep).max()/(dist(B)/ep))
            pts.append(dict(batch_tokens=B,token_imbalance=round(float(np.mean(T)),4),expert_imbalance=round(float(np.mean(X)),4)))
        out.append(dict(model=model,category='text',phase=ph,placement='linear',expert_parallel=ep,method='measured',points=pts,
            provenance=dict(source='https://huggingface.co/MiniMaxAI/MiniMax-M2.5',derivation='experiments/invariance/e2e/routing_rank_profile.py',engine='CPU forward pass of the published weights',tier=1)))
yaml.safe_dump(dict(kind='RoutingProfileSet',name=model+'-ranks',role='sensitivity',caveats=['Mean over layers of the busiest rank, linear placement, EPLB off.','expert_imbalance is relative to the distinct-expert count with routing_spread, not to uniform routing.'],profiles=out),open(sys.argv[6],'w'),sort_keys=False)
for p in out: print(p['phase'],p['expert_parallel'],[(q['batch_tokens'],q['token_imbalance'],q['expert_imbalance']) for q in p['points']])
