"""Form of triton_kernels matmul_ogs (gpt-oss MXFP4 experts, vLLM) from public kernel rows, balanced loads. SMs run waves of CTAs;
a CTA walks K in chunks of 128 and spends Step + Row*block_m clocks per chunk. Fit on H200, tested on H100 and on skewed loads."""
# usage: triton_ogs.py DATADIR. Prints the constants of trtform.TritonExperts and their errors; third-party rows are not stored.
import sys

import numpy as np
import pandas as pd
from scipy.optimize import least_squares
D=sys.argv[1] # AISimulate's aisimulate_core/systems/data at commit 8ae6b658
def rows(dev,v):
    d=pd.read_parquet(f'{D}/{dev}/moe/vllm/{v}/moe_perf.parquet'); d=d[(d.moe_dtype=='w4a16_mxfp4')&(d.hidden_size==2880)&(d.moe_ep_size==1)]; return d.assign(dev=dev,v=v)
CLK=1.98e3 # clocks/us
np2=lambda x:1<<max(0,int(np.ceil(np.log2(max(1,x)))))
def geo(T,E,tp,act=None):
    P=4*T; bm=max(16,min(np2(max(1,P//E)),128)); ip=int(np.ceil(2880/tp/64)*64)
    nb=P if P<=E else -(-(P-E+1)//bm)+E-1            # grid blocks
    real=min(P,E)*max(1,int(np.ceil(P/E/bm))) if act is None else act # blocks that do work
    out=[]
    for n,k in((2*ip,2880),(2880,ip)): out.append((real*-(-n//256),-(-k//128),n))
    return bm,out,nb
def pred(p,T,E,tp,wave=True):
    base,s,r,perrow=p; bm,g,_=geo(T,E,tp); t=base+perrow*T/1e3
    for c,k,n in g:
        w=np.ceil(c/132) if c<132*8 else c/132+.5
        t+=w*k*(s+r*bm)/CLK
    return t
if __name__=='__main__':
    H=pd.concat([rows('h200_sxm',v) for v in('0.24.0','0.25.0','0.30.0')]); B=H[(H.distribution=='balanced')&(H.moe_tp_size<=8)]
    f=lambda p,d:np.array([pred(p,a,b,c) for a,b,c in zip(d.num_tokens,d.num_experts,d.moe_tp_size)])
    fit=least_squares(lambda p:np.log(f(p,B)/(B.latency*1e3)),[22,1700,5,5],loss='soft_l1',f_scale=.1); print('base %.1f us, step %.0f clk, per row of block %.2f clk, per token %.2f ns'%tuple(fit.x))
    for n,d in(('H200',B),('H100',(lambda z:z[(z.distribution=='balanced')&(z.moe_tp_size<=8)])(rows('h100_sxm','0.24.0')))):
        e=f(fit.x,d)/(d.latency*1e3)-1; print(n,len(d),'median |e| %.1f%% signed %.1f%%'%(100*e.abs().median(),100*e.median()))
        print((100*e).groupby([d.moe_tp_size,pd.cut(d.num_tokens,[0,2,8,32,128,512,2048,8192,1e6])]).median().unstack().round(0).to_string())
    # triton_kernels v3.6.0 (vLLM v0.18 to v0.21): the same form with one factor on Step and Row and a fixed cost per launch (two launches)
    O=rows('h200_sxm','0.19.0'); O=O[(O.distribution=='balanced')&(O.moe_tp_size<=8)]; o=O.latency*1e3; q=fit.x*[1,1,1,1]
    g=lambda a:f([q[0]+a[0],q[1]*a[1],q[2]*a[1],q[3]],O); a=least_squares(lambda a:np.log(g(a)/o),[0,1.1],loss='soft_l1',f_scale=.1).x
    print('v3.6.0, H200',len(O),'extra %.2f us, factor %.3f, median |e| %.1f%% (v3.5.1 form %.1f%%)'%(a[0],a[1],100*(g(a)/o-1).abs().median(),100*(g([0,1])/o-1).abs().median()))
    # skewed loads: expected blocks of a power-law routing (weights i^-a over experts, top-4 without replacement ~ independent draws capped at T)
    rng=np.random.default_rng(0)
    def tiles(T,E,a,bm):
        w=np.arange(1,E+1.)**-a; w/=w.sum(); n=[]
        for _ in range(3 if T>256 else 20):
            g=-np.log(-np.log(rng.random((min(T,4096),E))))+np.log(w); c=np.bincount(np.argpartition(-g,4,1)[:,:4].ravel(),minlength=E)*(T/min(T,4096)); n.append(np.ceil(c/bm).sum())
        return np.mean(n)
    S=H[(H.distribution!='balanced')&(H.moe_tp_size<=8)&(H.v=='0.24.0')]; e=[]
    for r in S.itertuples():
        bm,_,_=geo(r.num_tokens,r.num_experts,r.moe_tp_size); a=tiles(r.num_tokens,r.num_experts,float(r.distribution.split('_')[-1]),bm); b,g,_=geo(r.num_tokens,r.num_experts,r.moe_tp_size,a)
        t=fit.x[0]+fit.x[3]*r.num_tokens/1e3
        for c,k,n in g: t+=(c/132+.5)*k*(fit.x[1]+fit.x[2]*bm)/CLK if c>132 else k*(fit.x[1]+fit.x[2]*bm)/CLK
        e.append(t/(r.latency*1e3)-1)
    e=pd.Series(e,index=S.index); print('skewed',len(S),'median |e| %.1f%% signed %.1f%%'%(100*e.abs().median(),100*e.median())); print((100*e).groupby([S.moe_tp_size,pd.cut(S.num_tokens,[0,2,8,32,128,512,2048,8192,1e6])]).median().unstack().round(0).to_string())
